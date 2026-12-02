package sim

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
)

func simAgents(t *testing.T) (cluster, node *Agent) {
	t.Helper()
	f := NewFleet("demo", 12, 3)
	for _, s := range f.Sites {
		for _, a := range s.Agents() {
			if a.Mode() == agentv1.AgentMode_AGENT_MODE_CLUSTER && cluster == nil {
				cluster = a
			}
			if a.Mode() == agentv1.AgentMode_AGENT_MODE_NODE && node == nil {
				node = a
			}
		}
	}
	if cluster == nil || node == nil {
		t.Fatal("fleet without both kinds of agent")
	}
	return cluster, node
}

var fixedNow = func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

func TestSimToolSets(t *testing.T) {
	t.Parallel()
	cluster, node := simAgents(t)
	names := func(ts []tools.Tool) []string {
		var out []string
		for _, tl := range ts {
			out = append(out, tl.Name)
		}
		return out
	}
	if got := strings.Join(names(toolsFor(cluster, fixedNow)), ","); got != "get_cluster_info,get_resources,get_events,get_logs" {
		t.Fatalf("cluster tools = %s", got)
	}
	if got := strings.Join(names(toolsFor(node, fixedNow)), ","); got != "get_node_inventory" {
		t.Fatalf("node tools = %s", got)
	}
	pods := cluster.Resources(func(k *agentv1.ResourceKey) bool { return k.GetKind() == "Pod" })
	if len(pods) != 6 || pods[0].GetKey().GetName() != "inventory-0" {
		t.Fatalf("pods = %d, first %v", len(pods), pods[0].GetKey())
	}
	if !strings.Contains(string(pods[0].GetJson()), `"containers":[{"image"`) {
		t.Fatalf("pod body has no containers: %s", pods[0].GetJson())
	}
}

func readAll(t *testing.T, rc io.ReadCloser) string {
	t.Helper()
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSimLogs(t *testing.T) {
	t.Parallel()
	cluster, _ := simAgents(t)
	l := simLogs{a: cluster, now: fixedNow}
	rc, err := l.PodLogs(context.Background(), "retail", "pos-0", tools.LogOptions{TailLines: 50})
	if err != nil {
		t.Fatal(err)
	}
	text := readAll(t, rc)
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 50 || !strings.HasPrefix(lines[49], "2026-12-01T11:59:53Z") {
		t.Fatalf("%d lines, last %q", len(lines), lines[len(lines)-1])
	}
	if strings.Contains(text, "%!") {
		t.Fatalf("formatting error in fake logs:\n%s", text)
	}
	// The app logs a credential; the agent's redactor blanks it out.
	var red observe.LogRedactor
	if got := red.Line(lines[2]); !strings.Contains(lines[2], "-pw@") || strings.Contains(got, "-pw@") || red.Count != 1 {
		t.Fatalf("credential line %q → %q", lines[2], got)
	}
	// Same pod, same story.
	again, _ := l.PodLogs(context.Background(), "retail", "pos-0", tools.LogOptions{TailLines: 50})
	if readAll(t, again) != text {
		t.Fatal("logs are not deterministic")
	}
	// Every app, default tail, and the crash-looping one's previous container.
	for _, pod := range []string{"inventory-1", "telemetry-0"} {
		rc, podErr := l.PodLogs(context.Background(), "retail", pod, tools.LogOptions{})
		if podErr != nil {
			t.Fatalf("%s: %v", pod, podErr)
		}
		if out := readAll(t, rc); strings.Count(out, "\n") != 200 || strings.Contains(out, "%!") {
			t.Fatalf("%s: wrong line count or a formatting error", pod)
		}
	}
	// Only a crash-looping pod has a previous container.
	prev, err := l.PodLogs(context.Background(), "retail", "telemetry-1", tools.LogOptions{TailLines: 10, Previous: true})
	if crashLoops(cluster.Identity().GetSite(), "telemetry-1") {
		if err != nil || !strings.Contains(readAll(t, prev), "FATAL out of memory") {
			t.Fatalf("previous: %v", err)
		}
	} else if err == nil {
		t.Fatal("previous container of a healthy pod")
	}
	for _, bad := range []struct {
		ns, pod string
		prev    bool
	}{{"retail", "nope-0", false}, {"other", "pos-0", false}, {"retail", "pos-0", true}, {"retail", "telemetry-0", true}} {
		if _, err := l.PodLogs(context.Background(), bad.ns, bad.pod, tools.LogOptions{Previous: bad.prev}); err == nil {
			t.Errorf("%+v answered", bad)
		}
	}
}

func TestSimEvents(t *testing.T) {
	t.Parallel()
	cluster, _ := simAgents(t)
	e := simEvents{a: cluster, now: fixedNow}
	collect := func(ns, sel string, maxEvents int) ([]map[string]any, bool) {
		var out []map[string]any
		complete, err := e.ListEvents(context.Background(), ns, sel, maxEvents, func(ev map[string]any) { out = append(out, ev) })
		if err != nil {
			t.Fatal(err)
		}
		return out, complete
	}
	all, complete := collect("", "", 1000)
	if len(all) < 18 || !complete {
		t.Fatalf("%d events, complete %v", len(all), complete)
	}
	pod, _ := collect("retail", "involvedObject.kind=Pod,involvedObject.name=pos-1", 1000)
	if len(pod) != 3 {
		t.Fatalf("pos-1 events = %d", len(pod))
	}
	for _, ev := range pod {
		if ev["involvedObject"].(map[string]any)["name"] != "pos-1" {
			t.Fatalf("other pod's event: %v", ev)
		}
	}
	if none, _ := collect("kube-system", "", 1000); len(none) != 0 {
		t.Fatalf("kube-system events = %d", len(none))
	}
	if _, complete = collect("", "", 2); complete {
		t.Fatal("a capped scan reported complete")
	}
	// Across a fleet, some sites have warnings to show.
	warnings := 0
	for _, s := range NewFleet("demo", 30, 5).Sites {
		for _, a := range s.Agents() {
			if a.Mode() != agentv1.AgentMode_AGENT_MODE_CLUSTER {
				continue
			}
			_, _ = simEvents{a: a, now: fixedNow}.ListEvents(context.Background(), "", "type=Warning", 100, func(map[string]any) { warnings++ })
		}
	}
	if warnings == 0 {
		t.Fatal("no simulated site has warnings")
	}
}

func TestTickRestartsPodInStatus(t *testing.T) {
	t.Parallel()
	cluster, _ := simAgents(t)
	f := cluster.Tick()
	ch := f.GetDelta().GetChanges()
	if len(ch) != 1 {
		t.Fatalf("tick: %v", f)
	}
	var body struct {
		Status struct {
			RestartCount      *float64 `json:"restartCount"`
			ContainerStatuses []struct {
				RestartCount float64 `json:"restartCount"`
			} `json:"containerStatuses"`
		} `json:"status"`
	}
	if err := json.Unmarshal(ch[0].GetResource().GetJson(), &body); err != nil {
		t.Fatal(err)
	}
	// As the cluster agent reports it (observe): per container.
	if cs := body.Status.ContainerStatuses; body.Status.RestartCount != nil || len(cs) != 1 || cs[0].RestartCount != 1 {
		t.Fatalf("restart count: status %v, containers %v", body.Status.RestartCount, cs)
	}
}
