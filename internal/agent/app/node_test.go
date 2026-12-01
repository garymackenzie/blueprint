package app

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
	"github.com/garymackenzie/blueprint/internal/agent/priv"
)

// fakeDriver returns the inventories it is given, the last one repeatedly.
type fakeDriver struct {
	mu   sync.Mutex
	invs []*osinv.Inventory
	runs int
}

func (f *fakeDriver) Name() string { return "fake" }

func (f *fakeDriver) Inventory(context.Context) *osinv.Inventory {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs++
	if len(f.invs) > 1 {
		inv := f.invs[0]
		f.invs = f.invs[1:]
		return inv
	}
	return f.invs[0]
}

func (f *fakeDriver) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

func TestNodeInventory(t *testing.T) {
	t.Parallel()
	first := &osinv.Inventory{Driver: "fake", Release: osinv.Release{ID: "sl-micro"}, Packages: []osinv.Package{{Name: "a", Versions: []string{"1"}}, {Name: "b", Versions: []string{"1"}}}}
	second := &osinv.Inventory{
		Driver: "fake", Release: osinv.Release{ID: "sl-micro"}, Packages: []osinv.Package{{Name: "a", Versions: []string{"2"}}},
		Unavailable: map[string]string{"snapshots": "no permissions"},
	}
	d := &fakeDriver{invs: []*osinv.Inventory{first, second}}
	st := observe.NewState()
	n := &nodeInventory{driver: d, state: st, interval: 10 * time.Millisecond, log: slog.New(slog.DiscardHandler)}
	if n.collected() {
		t.Fatal("collected before running")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	waitFor(t, "two collections", func() bool { return d.count() >= 3 })
	if !n.collected() {
		t.Error("not marked collected")
	}
	// OSRelease + Kernel + one package: b was deleted by the second sync.
	if st.Len() != 3 {
		t.Errorf("state holds %d resources, want 3", st.Len())
	}
	if d.count() < 3 {
		t.Fatal("not enough collections")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}

	// A collection interrupted by shutdown changes nothing.
	before := st.Len()
	stopped, stop := context.WithCancel(t.Context())
	stop()
	n.driver = &fakeDriver{invs: []*osinv.Inventory{{Driver: "fake"}}}
	n.collect(stopped)
	if st.Len() != before {
		t.Errorf("a cancelled collection changed the state: %d -> %d", before, st.Len())
	}
	// An inventory that can't be encoded is logged, not applied.
	n.driver = &fakeDriver{invs: []*osinv.Inventory{{Kubernetes: []osinv.Distribution{{Name: "k3s", Config: map[string]any{"bad": make(chan int)}}}}}}
	n.collect(t.Context())
	if st.Len() != before {
		t.Errorf("an unencodable inventory changed the state")
	}
}

func TestNewNodeInventory(t *testing.T) {
	t.Parallel()
	n := newNodeInventory(observe.NewState(), nil, "", 0, slog.New(slog.DiscardHandler))
	if n.driver == nil || n.driver.Name() == "" || n.interval != defaultInventoryInterval {
		t.Errorf("driver %v, interval %v", n.driver, n.interval)
	}
}

func TestTransientFailureRetainsSection(t *testing.T) {
	t.Parallel()
	ok := &osinv.Inventory{
		Driver: "fake", Packages: []osinv.Package{{Name: "a", Versions: []string{"1"}}, {Name: "b", Versions: []string{"1"}}},
		Units: []osinv.Unit{{Name: "sshd.service", State: "enabled"}},
	}
	failed := &osinv.Inventory{Driver: "fake", Unavailable: map[string]string{"packages": "rpm: database locked", "units": "bus unavailable"}}
	st := observe.NewState()
	n := &nodeInventory{state: st, log: slog.New(slog.DiscardHandler)}
	n.driver = &fakeDriver{invs: []*osinv.Inventory{ok}}
	n.collect(t.Context())
	held := st.Len() // OSRelease, Kernel, 2 packages, 1 unit
	n.driver = &fakeDriver{invs: []*osinv.Inventory{failed}}
	n.collect(t.Context())
	if st.Len() != held {
		t.Errorf("a failed read deleted items: %d -> %d", held, st.Len())
	}
	if retainUnavailable(map[string]string{"k3s version": "x"}) != nil {
		t.Error("retained kinds for a section that has none")
	}
}

func TestPrivSource(t *testing.T) {
	t.Parallel()
	if privSource("") != nil {
		t.Error("helper not turned off by an empty socket")
	}
	if c, ok := privSource("/run/x.sock").(priv.Client); !ok || c.Socket != "/run/x.sock" {
		t.Errorf("privSource = %#v", privSource("/run/x.sock"))
	}
}
