package sim

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

func TestFleetIsDeterministic(t *testing.T) {
	t.Parallel()
	a, b := NewFleet("dev", 50, 42), NewFleet("dev", 50, 42)
	for i := range a.Sites {
		if a.Sites[i].Profile.Hardware.Model != b.Sites[i].Profile.Hardware.Model ||
			a.Sites[i].Profile.Nodes != b.Sites[i].Profile.Nodes {
			t.Fatalf("site %d differs between runs with the same seed", i)
		}
		aa, ba := a.Sites[i].Agents(), b.Sites[i].Agents()
		for j := range aa {
			if string(aa[j].StateHash()) != string(ba[j].StateHash()) {
				t.Fatalf("site %d agent %d state differs between runs", i, j)
			}
		}
	}
	if c := NewFleet("dev", 50, 43); sameModels(a, c) {
		t.Fatal("a different seed should give a different fleet")
	}
}

func sameModels(a, b *Fleet) bool {
	for i := range a.Sites {
		if a.Sites[i].Profile.Hardware.Model != b.Sites[i].Profile.Hardware.Model {
			return false
		}
	}
	return true
}

func TestFleetCoversEveryProfile(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, s := range NewFleet("dev", 200, 1).Sites {
		p := s.Profile
		seen[p.Hardware.Vendor] = true
		seen[p.OS] = true
		seen[p.K8s] = true
		if p.Hardware.Vendor == "Raspberry Pi" && p.K8s != "k3s" {
			t.Fatalf("%s: Raspberry Pi should run k3s, got %s", s.Name, p.K8s)
		}
		if p.Nodes < 1 || p.Nodes > 3 || len(s.NodeNames) != p.Nodes {
			t.Fatalf("%s: node count %d / %d", s.Name, p.Nodes, len(s.NodeNames))
		}
	}
	for _, want := range []string{"HPE", "Dell", "Raspberry Pi", "sle-micro", "sles", "rke2", "k3s"} {
		if !seen[want] {
			t.Errorf("200 sites never produced %q", want)
		}
	}
}

func TestAgentsProduceValidFrames(t *testing.T) {
	t.Parallel()
	for _, s := range NewFleet("dev", 30, 7).Sites {
		agents := s.Agents()
		if len(agents) != 1+len(s.NodeNames) {
			t.Fatalf("%s: %d agents for %d nodes", s.Name, len(agents), len(s.NodeNames))
		}
		for _, a := range agents {
			frames := append([]*agentv1.Frame{a.Hello()}, a.Snapshot(5)...)
			frames = append(frames, a.Heartbeat(time.Minute))
			for _, f := range frames {
				if err := protocol.ValidateFrame(f); err != nil {
					t.Fatalf("%s/%s: invalid frame: %v", s.Name, a.Identity().GetNode(), err)
				}
				if _, err := proto.Marshal(f); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestFirmwareLayer(t *testing.T) {
	t.Parallel()
	oldBIOS, sbOff := 0, 0
	for _, s := range NewFleet("dev", 200, 3).Sites {
		for _, a := range s.Agents() {
			if a.Mode() != agentv1.AgentMode_AGENT_MODE_NODE {
				continue
			}
			kinds := map[string]int{}
			var status, bios map[string]any
			for _, r := range a.resources {
				k := r.GetKey()
				if k.GetLayer() != agentv1.Layer_LAYER_FIRMWARE {
					continue
				}
				if k.GetApiVersion() != nodeAPIVersion {
					t.Fatalf("%s: %s under %q, want the node agent's apiVersion", s.Name, k.GetKind(), k.GetApiVersion())
				}
				kinds[k.GetKind()]++
				switch k.GetKind() {
				case "FirmwareStatus":
					_ = json.Unmarshal(r.GetJson(), &status)
				case "BIOSSettings":
					_ = json.Unmarshal(r.GetJson(), &bios)
				}
			}
			if kinds["FirmwareStatus"] != 1 {
				t.Fatalf("%s: %d FirmwareStatus", s.Name, kinds["FirmwareStatus"])
			}
			if s.Profile.Hardware.BMC == "" {
				if len(kinds) != 1 || status["state"] != "not-available" || status["reason"] != "no-bmc" {
					t.Fatalf("%s (no BMC): %v %v", s.Name, kinds, status)
				}
				continue
			}
			if status["state"] != "available" || status["vendor"] != s.Labels()["hardware"] || kinds["FirmwareComponent"] != len(s.Profile.Hardware.Firmware) || kinds["BIOSSettings"] != 1 {
				t.Fatalf("%s: %v %v", s.Name, kinds, status)
			}
			if sb, _ := bios["secureBoot"].(map[string]any); sb["enabled"] == false {
				sbOff++
			}
			if bios["biosVersion"] != s.Profile.Hardware.Firmware[0].Version {
				oldBIOS++
			}
		}
	}
	if oldBIOS == 0 || sbOff == 0 {
		t.Errorf("no drift to show: %d nodes on an old BIOS, %d with Secure Boot off", oldBIOS, sbOff)
	}
}

func TestSnapshotChunking(t *testing.T) {
	t.Parallel()
	a := NewFleet("dev", 1, 1).Sites[0].Agents()[0]
	frames := a.Snapshot(4)
	total := 0
	for i, f := range frames {
		s := f.GetSnapshot()
		if int(s.GetChunkIndex()) != i || int(s.GetChunkCount()) != len(frames) {
			t.Fatalf("chunk %d: index %d count %d", i, s.GetChunkIndex(), s.GetChunkCount())
		}
		if (i == len(frames)-1) != (len(s.GetStateHash()) > 0) {
			t.Fatalf("chunk %d: state hash must be set on the last chunk only", i)
		}
		total += len(s.GetResources())
	}
	if total != a.Len() {
		t.Fatalf("chunks carry %d resources, agent has %d", total, a.Len())
	}
	if got := len(a.Snapshot(0)); got != a.Len() {
		t.Fatalf("chunk size < 1 should mean 1 per chunk: %d chunks", got)
	}
}

func TestTickAndDriftChangeStateAndGeneration(t *testing.T) {
	t.Parallel()
	agents := NewFleet("dev", 1, 1).Sites[0].Agents()
	cluster, node := agents[0], agents[1]

	before := string(cluster.StateHash())
	f := cluster.Tick()
	d := f.GetDelta()
	if d == nil || d.GetBaseGeneration() != 1 || d.GetGeneration() != 2 || cluster.Generation() != 2 {
		t.Fatalf("unexpected delta %v (gen %d)", d, cluster.Generation())
	}
	if string(cluster.StateHash()) == before {
		t.Fatal("tick should change the state hash")
	}
	if node.Tick() != nil {
		t.Fatal("node agents have no pods to churn")
	}

	df, err := node.Drift(agentv1.Layer_LAYER_OS, "Sysctl", "", "vm.swappiness", func(m map[string]any) { m["live"] = "60" })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(df.GetDelta().GetChanges()[0].GetResource().GetJson()), `"live":"60"`) {
		t.Fatalf("drift not applied: %s", df.GetDelta().GetChanges()[0].GetResource().GetJson())
	}
	if _, err := node.Drift(agentv1.Layer_LAYER_OS, "Sysctl", "", "missing", func(map[string]any) {}); err == nil {
		t.Fatal("drift on a missing resource should fail")
	}
}

type failSink struct{ after int }

func (f *failSink) Send(context.Context, *agentv1.Frame) error {
	if f.after <= 0 {
		return errors.New("sink closed")
	}
	f.after--
	return nil
}

func TestRunnerConnectStepAndMetrics(t *testing.T) {
	t.Parallel()
	sink := NewCountingSink()
	r := NewRunner(NewFleet("dev", 20, 1), sink, Options{Seed: 1, ChurnPerTick: 0.5, HeartbeatEvery: 1})
	ctx := context.Background()
	if err := r.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sink.Frames("hello"); got != uint64(len(r.Agents())) {
		t.Fatalf("hellos = %d, agents = %d", got, len(r.Agents()))
	}
	for range 3 {
		if err := r.Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if sink.Frames("heartbeat") != uint64(3*len(r.Agents())) || sink.Frames("delta") == 0 || sink.Bytes() == 0 {
		t.Fatalf("heartbeats %d deltas %d bytes %d", sink.Frames("heartbeat"), sink.Frames("delta"), sink.Bytes())
	}

	var b strings.Builder
	if err := r.WriteMetrics(&b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"bp_sim_sites 20", `bp_sim_agents{mode="cluster"} 20`, "bp_sim_ticks_total 3", `bp_sim_frames_total{type="hello"}`, "bp_sim_frame_bytes_total"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("metrics missing %q:\n%s", want, b.String())
		}
	}
}

func TestNegativeChurnDisablesDeltas(t *testing.T) {
	t.Parallel()
	sink := NewCountingSink()
	r := NewRunner(NewFleet("dev", 20, 1), sink, Options{ChurnPerTick: -1})
	for range 5 {
		if err := r.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := sink.Frames("delta"); got != 0 {
		t.Fatalf("churn disabled but %d deltas were sent", got)
	}
}

func TestTickSkipsNonObjectBody(t *testing.T) {
	t.Parallel()
	a := NewFleet("dev", 1, 1).Sites[0].Agents()[0]
	for _, r := range a.resources {
		if r.GetKey().GetKind() == "Pod" {
			r.Json = []byte(`["not","an","object"]`)
		}
	}
	if f := a.Tick(); f != nil {
		t.Fatalf("expected no delta for a malformed pod, got %v", f)
	}
}

func TestRunnerPropagatesSinkErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if err := NewRunner(NewFleet("dev", 2, 1), &failSink{after: 0}, Options{}).Connect(ctx); err == nil {
		t.Fatal("hello error should propagate")
	}
	if err := NewRunner(NewFleet("dev", 2, 1), &failSink{after: 1}, Options{}).Connect(ctx); err == nil {
		t.Fatal("snapshot error should propagate")
	}
	r := NewRunner(NewFleet("dev", 2, 1), &failSink{after: 1000}, Options{HeartbeatEvery: 1})
	if err := r.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	r.sink = &failSink{after: 0}
	if err := r.Step(ctx); err == nil {
		t.Fatal("heartbeat error should propagate")
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	t.Parallel()
	sink := NewCountingSink()
	r := NewRunner(NewFleet("dev", 3, 1), sink, Options{Tick: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	// Wait for a step rather than assume one fits in a fixed window: on a busy
	// CI runner Connect alone can outlast a short deadline.
	deadline := time.Now().Add(10 * time.Second)
	for sink.Frames("heartbeat") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run should have stepped at least once")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run should return once its context is cancelled")
	}
	if err := NewRunner(NewFleet("dev", 1, 1), &failSink{}, Options{}).Run(context.Background()); err == nil {
		t.Fatal("Run should return Connect errors")
	}
}

// TestMemoryPerSite guards the 20k-sites-on-one-machine target (≤ ~50 KB/site).
func TestMemoryPerSite(t *testing.T) {
	if testing.Short() {
		t.Skip("memory measurement")
	}
	const n = 2000
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r := NewRunner(NewFleet("mem", n, 1), NewCountingSink(), Options{})
	runtime.GC()
	runtime.ReadMemStats(&after)
	perSite := float64(after.HeapAlloc-before.HeapAlloc) / n
	t.Logf("heap per simulated site: %.1f KB (%d agents)", perSite/1024, len(r.Agents()))
	if perSite > 50*1024 {
		t.Fatalf("%.1f KB per site exceeds the 50 KB budget", perSite/1024)
	}
	runtime.KeepAlive(r)
}
