package sim

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

func setField(key string, v any) func(map[string]any) error {
	return func(b map[string]any) error { b[key] = v; return nil }
}

// snapshotHash is the hash of the agent's full state as a snapshot
// carries it, recomputed from the resources.
func snapshotHash(a *Agent) string {
	_, _, chunks := a.SnapshotChunks(1 << 20)
	var all []*agentv1.Resource
	for _, c := range chunks {
		all = append(all, c...)
	}
	h := protocol.HashOf(all)
	return string(h.Bytes())
}

// Every kind of change, on own and shared (base set) resources, reverts
// to the exact state hash, and each delta is valid.
func TestInjectRevertRestoresState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		changes []Change
		wantOps []agentv1.Change_Op
	}{
		{"edit own", []Change{{Kind: "Sysctl", Name: "vm.swappiness", Edit: setField("configured", "60")}}, []agentv1.Change_Op{agentv1.Change_OP_UPSERT}},
		{"edit shared", []Change{{Kind: "Package", Name: "openssh", Edit: setField("versions", []string{"9.3p2-1.1.x86_64"})}}, []agentv1.Change_Op{agentv1.Change_OP_UPSERT}},
		{"remove shared", []Change{{Kind: "Package", Name: "chrony", Remove: true}}, []agentv1.Change_Op{agentv1.Change_OP_DELETE}},
		{"remove own", []Change{{Kind: "Sysctl", Name: "vm.swappiness", Remove: true}}, []agentv1.Change_Op{agentv1.Change_OP_DELETE}},
		{"add", []Change{{Kind: "Package", Name: "telnet", Add: &NewResource{Layer: agentv1.Layer_LAYER_OS, APIVersion: "node.blueprint.dev/v1alpha1", Body: map[string]any{"versions": []string{"2.2-1.x86_64"}}}}}, []agentv1.Change_Op{agentv1.Change_OP_UPSERT}},
		{"edit then remove", []Change{
			{Kind: "Package", Name: "openssh", Edit: setField("versions", []string{"1"})},
			{Kind: "Package", Name: "openssh", Remove: true},
		}, []agentv1.Change_Op{agentv1.Change_OP_UPSERT, agentv1.Change_OP_DELETE}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := NewFleet("dev", 1, 1).Sites[0]
			a, other := s.Agents()[1], s.Agents()[1]
			n, before, gen := a.Len(), string(a.StateHash()), a.Generation()
			f, err := a.Inject("x", tt.changes)
			if err != nil {
				t.Fatal(err)
			}
			if err = protocol.ValidateFrame(f); err != nil {
				t.Fatal(err)
			}
			d := f.GetDelta()
			var ops []agentv1.Change_Op
			for _, c := range d.GetChanges() {
				ops = append(ops, c.GetOp())
			}
			if d.GetBaseGeneration() != gen || d.GetGeneration() != gen+1 || len(ops) != len(tt.wantOps) || ops[len(ops)-1] != tt.wantOps[len(ops)-1] {
				t.Fatalf("delta %v, ops %v", d, ops)
			}
			if string(a.StateHash()) == before || string(a.StateHash()) != snapshotHash(a) {
				t.Fatal("the state hash should change, and match the state")
			}
			if string(other.StateHash()) != before {
				t.Fatal("another agent of the same profile changed")
			}
			r, err := a.Revert("x")
			if err != nil {
				t.Fatal(err)
			}
			if err = protocol.ValidateFrame(r); err != nil {
				t.Fatal(err)
			}
			if string(a.StateHash()) != before || snapshotHash(a) != before || a.Len() != n {
				t.Fatalf("revert left the state changed (len %d→%d)", n, a.Len())
			}
			if len(a.Injected()) != 0 {
				t.Fatalf("journal %v", a.Injected())
			}
		})
	}
}

func TestInjectErrors(t *testing.T) {
	t.Parallel()
	a := NewFleet("dev", 1, 1).Sites[0].Agents()[1]
	before, gen := string(a.StateHash()), a.Generation()
	for name, changes := range map[string][]Change{
		"not reported":  {{Kind: "Package", Name: "nope", Remove: true}},
		"already there": {{Kind: "Package", Name: "chrony", Add: &NewResource{Layer: agentv1.Layer_LAYER_OS, Body: map[string]any{}}}},
		"edit fails":    {{Kind: "Sysctl", Name: "vm.swappiness", Edit: func(map[string]any) error { return errors.New("boom") }}},
		"no op":         {{Kind: "Sysctl", Name: "vm.swappiness"}},
		"later change fails": {
			{Kind: "Package", Name: "chrony", Remove: true},
			{Kind: "Package", Name: "nope", Remove: true},
		},
	} {
		if _, err := a.Inject(name, changes); !errors.Is(err, ErrInjection) {
			t.Errorf("%s: %v, want ErrInjection", name, err)
		}
	}
	if string(a.StateHash()) != before || a.Generation() != gen || len(a.Injected()) != 0 {
		t.Fatal("a failed injection changed the agent")
	}
	if _, err := a.Revert("never"); !errors.Is(err, ErrInjection) {
		t.Fatalf("revert of nothing: %v", err)
	}
	edit := []Change{{Kind: "Sysctl", Name: "vm.swappiness", Edit: setField("live", "1")}}
	if _, err := a.Inject("a", edit); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Inject("a", edit); !errors.Is(err, ErrInjection) {
		t.Fatalf("the same id twice: %v", err)
	}
	if _, err := a.Inject("b", edit); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Revert("a"); err == nil || !strings.Contains(err.Error(), "revert b") {
		t.Fatalf("reverting under a later injection: %v", err)
	}
	for _, id := range []string{"b", "a"} {
		if _, err := a.Revert(id); err != nil {
			t.Fatal(err)
		}
	}
	if string(a.StateHash()) != before {
		t.Fatal("reverting both should restore the state")
	}
}

// Apply runs on the runner's goroutine and sends what it returns.
func TestRunnerApply(t *testing.T) {
	t.Parallel()
	sink := NewCountingSink()
	r := NewRunner(NewFleet("dev", 1, 1), sink, Options{Tick: time.Hour, ChurnPerTick: -1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	a := r.Agents()[1]
	err := r.Apply(ctx, func() ([]*agentv1.Frame, error) {
		f, err := a.Inject("x", []Change{{Kind: "Package", Name: "chrony", Remove: true}})
		return []*agentv1.Frame{f}, err
	})
	if err != nil || sink.Frames("delta") != 1 {
		t.Fatalf("apply: %v, %d deltas", err, sink.Frames("delta"))
	}
	boom := errors.New("boom")
	if err := r.Apply(ctx, func() ([]*agentv1.Frame, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Fatalf("apply error: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := r.Apply(ctx, func() ([]*agentv1.Frame, error) { return nil, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("apply after the runner stopped: %v", err)
	}
}
