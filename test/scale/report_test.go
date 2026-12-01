package scale

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

func TestSummarize(t *testing.T) {
	t.Parallel()
	if got := Summarize(nil); got != (Stats{}) {
		t.Fatalf("empty: %+v", got)
	}
	ds := make([]time.Duration, 0, 100)
	for i := 100; i >= 1; i-- {
		ds = append(ds, time.Duration(i)*time.Millisecond)
	}
	want := Stats{
		Count: 100, P50: Duration(50 * time.Millisecond), P95: Duration(95 * time.Millisecond),
		P99: Duration(99 * time.Millisecond), Max: Duration(100 * time.Millisecond),
	}
	if diff := cmp.Diff(want, Summarize(ds)); diff != "" {
		t.Fatal(diff)
	}
	if got := Summarize([]time.Duration{time.Second}); got.P50 != Duration(time.Second) || got.Max != Duration(time.Second) {
		t.Fatalf("one sample: %+v", got)
	}
}

func TestMatchLag(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1000, 0)
	sent := []Sent{
		{Agent: "f/a/c/", Site: "a", Generation: 1, At: t0},
		{Agent: "f/a/c/", Site: "a", Generation: 2, At: t0},
		{Agent: "f/b//n1", Site: "b", Generation: 5, At: t0},
		{Agent: "f/b//n1", Site: "b", Generation: 6, At: t0}, // never stored
		{Agent: "f/c//n1", Site: "c", Generation: 1, At: t0},
	}
	stored := map[AgentGen]time.Time{
		{"f/a/c/", 1}:  t0.Add(100 * time.Millisecond),
		{"f/a/c/", 2}:  t0.Add(3 * time.Second),
		{"f/b//n1", 5}: t0.Add(200 * time.Millisecond),
		{"f/c//n1", 1}: t0.Add(-time.Millisecond), // clock skew: zero
	}
	res := MatchLag(sent, stored)
	if res.Overall.Count != 4 || res.Overall.Max != Duration(3*time.Second) {
		t.Fatalf("overall %+v", res.Overall)
	}
	if len(res.Missing) != 1 || res.Missing[0].Generation != 6 {
		t.Fatalf("missing %+v", res.Missing)
	}
	var order []string
	for _, s := range res.Sites {
		order = append(order, s.Site)
	}
	if diff := cmp.Diff([]string{"a", "b", "c"}, order); diff != "" {
		t.Fatalf("sites worst first: %s", diff)
	}
	if res.Sites[2].Stats.Max != 0 {
		t.Fatalf("skewed lag %v, want 0", res.Sites[2].Stats.Max)
	}
}

func TestReportChecks(t *testing.T) {
	t.Parallel()
	good := Stats{Count: 500, P50: Duration(50 * time.Millisecond), P95: Duration(time.Second), Max: Duration(5 * time.Second)}
	tests := []struct {
		name string
		lag  LagResult
		cut  Disconnect
		want []string // substrings of the failures, in order
	}{
		{
			name: "pass",
			lag:  LagResult{Overall: good, Sites: []SiteLag{{Site: "a", Stats: good}}},
			cut:  Disconnect{Mode: "blackhole", Agents: 10, ForcedChanges: 10, TunnelsDown: 10, Resync: Stats{Count: 10, Max: Duration(time.Minute)}},
		},
		{
			name: "fail",
			lag: LagResult{
				Overall: Stats{Count: 500, P95: Duration(3 * time.Second), Max: Duration(20 * time.Second)},
				Sites:   []SiteLag{{Site: "a", Stats: Stats{Max: Duration(20 * time.Second)}}, {Site: "b", Stats: good}},
				Missing: []Sent{{}},
			},
			cut: Disconnect{
				Mode: "reset", Agents: 10, ForcedChanges: 9, TunnelsDown: 8, NotResynced: 2,
				Resync: Stats{Max: Duration(9 * time.Minute)}, OthersResynced: 1,
			},
			want: []string{
				"p95 3s", "max 20s over 10s (1 sites over)", "1 sent deltas", "only 9 of 10 cut-off agents changed",
				"only 8 of 10 tunnels", "2 of 10 cut-off agents not in sync", "resync took 9m0s", "1 agents that were not cut off",
			},
		},
		{
			name: "too few samples",
			lag:  LagResult{Overall: Stats{Count: 3}},
			cut:  Disconnect{Mode: "reset"},
			want: []string{"only 3 deltas measured"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &Report{Thresholds: DefaultThresholds}
			r.SetLag(time.Minute, tt.lag, 0)
			r.AddDisconnect(tt.cut)
			if len(r.Failures) != len(tt.want) {
				t.Fatalf("failures %q, want %d", r.Failures, len(tt.want))
			}
			for i, w := range tt.want {
				if !strings.Contains(r.Failures[i], w) {
					t.Errorf("failure %d %q, want it to contain %q", i, r.Failures[i], w)
				}
			}
			if r.Passed() != (len(tt.want) == 0) {
				t.Fatalf("passed %v", r.Passed())
			}
		})
	}
}

func TestReportFiles(t *testing.T) {
	t.Parallel()
	r := &Report{Sites: 2, Agents: 6, Seed: 1, Thresholds: DefaultThresholds, Synced: 6, InSync: 6}
	stats := Stats{Count: 200, Max: Duration(time.Second)}
	r.SetLag(time.Minute, LagResult{Overall: stats, Sites: []SiteLag{{Site: "site-0001", Stats: stats}, {Site: "site-0002", Stats: stats}}}, 0)
	r.AddDisconnect(Disconnect{Mode: "blackhole", Agents: 3, ForcedChanges: 3, TunnelsDown: 3})
	dir := filepath.Join(t.TempDir(), "out")
	if err := r.WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "scale-report.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"2 sites, 6 agents: passed", "Cut (blackhole", "Worst sites by lag: site-0001 1s, site-0002 1s"} {
		if !strings.Contains(string(md), w) {
			t.Errorf("markdown lacks %q:\n%s", w, md)
		}
	}
	var back map[string]any
	raw, err := os.ReadFile(filepath.Join(dir, "scale-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back["thresholds"].(map[string]any)["lag_p95"] != "2s" {
		t.Fatalf("durations should be strings: %v", back["thresholds"])
	}
	r.Fail("boom")
	if md := r.Markdown(); !strings.Contains(md, "FAILED") || !strings.Contains(md, "- boom") {
		t.Fatalf("failed report:\n%s", md)
	}
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteFiles(filepath.Join(blocker, "sub")); err == nil {
		t.Fatal("writing under a file succeeded")
	}
}

// fakeSender drops frames while down.
type fakeSender struct {
	down    bool
	err     error
	dropped uint64
	got     int
}

func (f *fakeSender) Send(ctx context.Context, _ *agentv1.Frame) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("no deadline")
	}
	if f.err != nil {
		return f.err
	}
	if f.down {
		f.dropped++
		return nil
	}
	f.got++
	return nil
}

func (f *fakeSender) Dropped() uint64 { return f.dropped }

func delta(site string, gen uint64) *agentv1.Frame {
	return &agentv1.Frame{
		Origin: &agentv1.Identity{Fleet: "f", Site: site, Cluster: "c"},
		Body:   &agentv1.Frame_Delta{Delta: &agentv1.StateDelta{BaseGeneration: gen - 1, Generation: gen}},
	}
}

func TestRouter(t *testing.T) {
	t.Parallel()
	direct, cut := &fakeSender{}, &fakeSender{down: true}
	t0 := time.Unix(50, 0)
	r := &Router{
		Sinks: map[string]Sender{"b": cut}, Default: direct,
		Agent: func(id *agentv1.Identity) string { return id.GetSite() + "/" + id.GetCluster() },
		Now:   func() time.Time { return t0 },
	}
	ctx := context.Background()
	mustSend := func(f *agentv1.Frame) {
		t.Helper()
		if err := r.Send(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	mustSend(delta("a", 1)) // not recording yet
	r.Record(true)
	mustSend(delta("a", 2))
	mustSend(delta("b", 1)) // dropped: tunnel down
	mustSend(&agentv1.Frame{Origin: &agentv1.Identity{Site: "a"}, Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{}}})
	r.Record(false)
	mustSend(delta("a", 3))
	want := []Sent{{Agent: "a/c", Site: "a", Generation: 2, At: t0}}
	if diff := cmp.Diff(want, r.Sent()); diff != "" {
		t.Fatal(diff)
	}
	if direct.got != 4 || cut.dropped != 1 {
		t.Fatalf("direct got %d, cut dropped %d", direct.got, cut.dropped)
	}
	direct.err = errors.New("no tunnel")
	if err := r.Send(ctx, delta("a", 4)); err == nil {
		t.Fatal("sink error swallowed")
	}
	if err := (&Router{}).Send(ctx, delta("a", 1)); err == nil {
		t.Fatal("no sink accepted")
	}
}
