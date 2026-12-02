package sim

import (
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"sort"
	"strings"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
)

// Simulated agents answer MCP tools (ADR-0016) with the real agent's tool
// server, so the demo shows logs, events and the Tools tab. Cluster info,
// resources and node inventory come from the simulated state; logs and
// events are made up, believably, per pod. Each app's logs include a line
// with a database password, so the agent-side redaction is visible.

// Resources implements tools.Source over the simulated state.
func (a *Agent) Resources(match func(*agentv1.ResourceKey) bool) []*agentv1.Resource {
	a.mu.Lock()
	out := make([]*agentv1.Resource, 0, len(a.resources)+a.base.Len())
	a.each(func(_ string, r *agentv1.Resource) {
		if match == nil || match(r.GetKey()) {
			out = append(out, r)
		}
	})
	a.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return observe.KeyLess(out[i].GetKey(), out[j].GetKey()) })
	return out
}

// toolsFor is the tool set of a simulated agent.
func toolsFor(a *Agent, now func() time.Time) []tools.Tool {
	if a.Mode() == agentv1.AgentMode_AGENT_MODE_NODE {
		return []tools.Tool{tools.NodeInventoryTool(a)}
	}
	return []tools.Tool{
		tools.ClusterInfoTool(a, "bp-sim"), tools.ResourcesTool(a),
		tools.EventsTool(simEvents{a: a, now: now}), tools.LogsTool(simLogs{a: a, now: now}),
	}
}

// seed is a stable per-name number, so the same pod tells the same story.
func seed(parts ...string) uint64 {
	h := fnv.New64a()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

// simLogs makes up a pod's recent log (tools.LogReader).
type simLogs struct {
	a   *Agent
	now func() time.Time
}

// appLines are what each demo app logs, in a loop. Arguments by index:
// 1 an ID, 2 a small count, 3 milliseconds, 4 a percentage or cents, 5 a retry.
var appLines = map[string][]string{
	"pos": {
		"INFO  checkout completed basket=%[1]d items=%[2]d total=%[2]d.%02[4]d EUR",
		"INFO  card payment approved terminal=T%02[2]d latency=%[3]dms",
		"DEBUG price cache hit sku=%[1]d",
		"INFO  receipt printed basket=%[1]d",
	},
	"inventory": {
		"INFO  stock sync: %[1]d SKUs updated from warehouse in %[3]dms",
		"INFO  reserved sku=%[1]d qty=%[2]d",
		"WARN  low stock sku=%[1]d remaining=%[5]d",
		"DEBUG replication lag %[3]dms",
	},
	"telemetry": {
		"INFO  shipped %[1]d metrics to central in %[3]dms",
		"INFO  scrape ok targets=%[2]d",
		"WARN  upload retry %[5]d/5: connection reset by peer",
		"DEBUG buffer %[4]d%% full",
	},
}

// PodLogs implements tools.LogReader.
func (l simLogs) PodLogs(_ context.Context, namespace, pod string, opts tools.LogOptions) (io.ReadCloser, error) {
	app, _, _ := strings.Cut(pod, "-")
	tmpl, ok := appLines[app]
	if !ok || !l.a.hasPod(namespace, pod) {
		return nil, fmt.Errorf("404 Not Found: pods %q not found", pod)
	}
	n := int(opts.TailLines)
	if n <= 0 || n > 2000 {
		n = 200
	}
	s := seed(l.a.Identity().GetSite(), pod)
	if opts.Previous {
		if !crashLoops(l.a.Identity().GetSite(), pod) {
			return nil, fmt.Errorf("400 Bad Request: previous terminated container %q in pod %q not found", app, pod)
		}
		s++
	}
	now := l.now().UTC()
	var b strings.Builder
	for i := range n {
		at := now.Add(-time.Duration(n-i) * 7 * time.Second)
		v := s + uint64(i)*2654435761
		var line string
		switch {
		case i == 2:
			// Logged by the app, blanked out by the agent before it leaves the site.
			line = fmt.Sprintf("INFO  connecting to postgres://%s:Retail-%04d-pw@db.retail.svc:5432/%s", app, v%10000, app)
		case opts.Previous && i == n-1:
			line = "FATAL out of memory: buffer exceeded 256Mi, exiting"
		default:
			t := tmpl[v%uint64(len(tmpl))]
			line = fmt.Sprintf(t, v%9000, 1+(v>>8)%40, 5+(v>>16)%300, (v>>24)%100, 1+(v>>32)%5)
		}
		fmt.Fprintf(&b, "%s %s\n", at.Format(time.RFC3339), line)
	}
	return io.NopCloser(strings.NewReader(b.String())), nil
}

// crashLoops says whether a pod crash-loops at a site: telemetry-1 at about
// a third of them. Its events show it and it has a previous container.
func crashLoops(site, pod string) bool {
	return pod == "telemetry-1" && seed(site, pod)%3 == 0
}

func (a *Agent) hasPod(namespace, pod string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.resources[keyString(&agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: namespace, Name: pod})]
	return ok
}

// simEvents makes up recent Kubernetes events (tools.EventLister).
type simEvents struct {
	a   *Agent
	now func() time.Time
}

// ListEvents implements tools.EventLister: pods were scheduled and started
// a while ago; telemetry-1 crash-loops at some sites and a readiness probe
// flaps at others, so the demo has warnings to show.
func (e simEvents) ListEvents(_ context.Context, namespace, selector string, maxEvents int, visit func(map[string]any)) (bool, error) {
	want := map[string]string{}
	for _, part := range strings.Split(selector, ",") {
		if k, v, ok := strings.Cut(part, "="); ok {
			want[k] = v
		}
	}
	now := e.now().UTC()
	site := e.a.Identity().GetSite()
	var all []map[string]any
	add := func(typ, reason, msg, kind, ns, name string, ago time.Duration, count int) {
		all = append(all, map[string]any{
			"type": typ, "reason": reason, "message": msg, "count": int64(count),
			"involvedObject": map[string]any{"kind": kind, "namespace": ns, "name": name},
			"firstTimestamp": now.Add(-ago - time.Duration(count)*time.Minute).Format(time.RFC3339),
			"lastTimestamp":  now.Add(-ago).Format(time.RFC3339),
			"source":         map[string]any{"component": "kubelet"},
		})
	}
	for _, r := range e.a.Resources(func(k *agentv1.ResourceKey) bool { return k.GetKind() == "Pod" }) {
		ns, pod := r.GetKey().GetNamespace(), r.GetKey().GetName()
		app, _, _ := strings.Cut(pod, "-")
		s := seed(site, pod)
		age := time.Duration(30+s%200) * time.Minute
		add("Normal", "Scheduled", fmt.Sprintf("Successfully assigned %s/%s to a node", ns, pod), "Pod", ns, pod, age, 1)
		add("Normal", "Pulled", fmt.Sprintf("Container image registry.example.com/retail/%s already present on machine", app), "Pod", ns, pod, age-time.Minute, 1)
		add("Normal", "Started", "Started container "+app, "Pod", ns, pod, age-2*time.Minute, 1)
		if pod == "telemetry-1" && s%3 == 0 {
			add("Warning", "BackOff", "Back-off restarting failed container telemetry in pod telemetry-1", "Pod", ns, pod, 2*time.Minute, int(5+s%20))
			add("Warning", "OOMKilled", "Container telemetry exceeded its memory limit (256Mi)", "Pod", ns, pod, 9*time.Minute, int(2+s%5))
		}
		if pod == "inventory-0" && s%4 == 1 {
			add("Warning", "Unhealthy", "Readiness probe failed: HTTP probe failed with statuscode: 503", "Pod", ns, pod, 4*time.Minute, int(3+s%9))
		}
	}
	seen := 0
	for _, ev := range all {
		obj := ev["involvedObject"].(map[string]any) //nolint:forcetypeassert // built above
		if (namespace != "" && obj["namespace"] != namespace) ||
			(want["involvedObject.kind"] != "" && obj["kind"] != want["involvedObject.kind"]) ||
			(want["involvedObject.name"] != "" && obj["name"] != want["involvedObject.name"]) ||
			(want["type"] != "" && ev["type"] != want["type"]) {
			continue
		}
		if seen == maxEvents {
			return false, nil
		}
		visit(ev)
		seen++
	}
	return true, nil
}
