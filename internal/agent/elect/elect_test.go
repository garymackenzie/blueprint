package elect

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
)

// memLeases is an in-memory LeaseClient with resource versions; down makes
// one replica's calls fail (a partitioned or hung replica).
type memLeases struct {
	mu    sync.Mutex
	lease *Lease
	rv    int
}

type replicaClient struct {
	m    *memLeases
	down atomic.Bool
}

var errDown = errors.New("api server unreachable")

func (c *replicaClient) Get(context.Context) (Lease, error) {
	if c.down.Load() {
		return Lease{}, errDown
	}
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	if c.m.lease == nil {
		return Lease{}, ErrNotFound
	}
	return *c.m.lease, nil
}

func (c *replicaClient) Create(_ context.Context, l Lease) (Lease, error) {
	if c.down.Load() {
		return Lease{}, errDown
	}
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	if c.m.lease != nil {
		return Lease{}, ErrConflict
	}
	c.m.rv++
	l.ResourceVersion = strconv.Itoa(c.m.rv)
	c.m.lease = &l
	return l, nil
}

func (c *replicaClient) Update(_ context.Context, l Lease) (Lease, error) {
	if c.down.Load() {
		return Lease{}, errDown
	}
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	if c.m.lease == nil || c.m.lease.ResourceVersion != l.ResourceVersion {
		return Lease{}, ErrConflict
	}
	c.m.rv++
	l.ResourceVersion = strconv.Itoa(c.m.rv)
	c.m.lease = &l
	return l, nil
}

func (m *memLeases) holder() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lease == nil {
		return ""
	}
	return m.lease.Holder
}

// replica runs an elector whose lead function records leadership.
type replica struct {
	client  *replicaClient
	leading atomic.Bool
	terms   atomic.Int32
	cancel  context.CancelFunc
	done    chan struct{}
}

func startReplica(t *testing.T, m *memLeases, name string) *replica {
	t.Helper()
	r := &replica{client: &replicaClient{m: m}, done: make(chan struct{})}
	e := &Elector{Client: r.client, Identity: name, Duration: 300 * time.Millisecond, Renew: 150 * time.Millisecond, Retry: 30 * time.Millisecond}
	ctx, cancel := context.WithCancel(t.Context())
	r.cancel = cancel
	go func() {
		defer close(r.done)
		if err := e.Run(ctx, func(lctx context.Context) error {
			r.leading.Store(true)
			r.terms.Add(1)
			<-lctx.Done()
			r.leading.Store(false)
			return nil
		}); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-r.done })
	return r
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOneLeaderAndFailover(t *testing.T) {
	t.Parallel()
	m := &memLeases{}
	a := startReplica(t, m, "agent-a")
	waitFor(t, "a leads", a.leading.Load)
	b := startReplica(t, m, "agent-b")
	time.Sleep(500 * time.Millisecond) // longer than the lease: b must still wait
	if b.leading.Load() || m.holder() != "agent-a" {
		t.Fatal("two leaders, or the leader lost a renewed lease")
	}

	// a's API access breaks: it steps down before its lease could be taken,
	// and b takes over once the lease has expired.
	a.client.down.Store(true)
	waitFor(t, "a steps down", func() bool { return !a.leading.Load() })
	waitFor(t, "b leads", b.leading.Load)
	if a.leading.Load() {
		t.Fatal("two leaders at once")
	}
	if m.holder() != "agent-b" {
		t.Fatalf("holder %q", m.holder())
	}

	// b stops cleanly: it releases the lease, so a (back) takes over at once.
	a.client.down.Store(false)
	b.cancel()
	<-b.done
	waitFor(t, "a leads again", a.leading.Load)
	if a.terms.Load() != 2 {
		t.Fatalf("a led %d terms, want 2", a.terms.Load())
	}
}

func TestReleaseOnStop(t *testing.T) {
	t.Parallel()
	m := &memLeases{}
	a := startReplica(t, m, "agent-a")
	waitFor(t, "a leads", a.leading.Load)
	a.cancel()
	<-a.done
	if h := m.holder(); h != "" {
		t.Fatalf("holder after stop = %q", h)
	}
}

func TestLeadReturningEndsTheTerm(t *testing.T) {
	t.Parallel()
	m := &memLeases{}
	e := &Elector{Client: &replicaClient{m: m}, Identity: "a", Duration: 300 * time.Millisecond, Retry: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var terms atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- e.Run(ctx, func(context.Context) error {
			if terms.Add(1) == 2 {
				cancel()
			}
			return errors.New("lead failed")
		})
	}()
	if err := <-done; err != nil || terms.Load() != 2 {
		t.Fatalf("run: %v after %d terms", err, terms.Load())
	}
}

func TestTryAcquireOrRenew(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	m := &memLeases{}
	c := &replicaClient{m: m}
	other := &Elector{Client: c, Identity: "b", Now: clock}
	other.defaults()
	if ok, err := other.tryAcquireOrRenew(t.Context()); !ok || err != nil {
		t.Fatalf("create: %v %v", ok, err)
	}
	me := &Elector{Client: c, Identity: "a", Now: clock}
	me.defaults()
	if ok, _ := me.tryAcquireOrRenew(t.Context()); ok {
		t.Fatal("took a live lease")
	}
	now = now.Add(10 * time.Second) // b renews in time
	if ok, _ := other.tryAcquireOrRenew(t.Context()); !ok {
		t.Fatal("holder could not renew")
	}
	now = now.Add(10 * time.Second)
	if ok, _ := me.tryAcquireOrRenew(t.Context()); ok {
		t.Fatal("took a lease renewed 10s ago")
	}
	now = now.Add(16 * time.Second) // no renewal seen for longer than the lease
	if ok, err := me.tryAcquireOrRenew(t.Context()); !ok || err != nil {
		t.Fatalf("expired lease not taken: %v", err)
	}
	if l, _ := c.Get(t.Context()); l.Holder != "a" || l.Transitions != 1 || !l.AcquireTime.Equal(now) {
		t.Fatalf("lease after takeover %+v", l)
	}
	c.down.Store(true)
	if ok, err := me.tryAcquireOrRenew(t.Context()); ok || !errors.Is(err, errDown) {
		t.Fatalf("with the API down: %v %v", ok, err)
	}
}

func TestDynamicLeases(t *testing.T) {
	t.Parallel()
	d := DynamicLeases{Client: dynfake.NewSimpleDynamicClient(runtime.NewScheme()), Namespace: "blueprint-system", Name: "bp-agent-relay"}
	if _, err := d.Get(t.Context()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	in := Lease{Holder: "pod-a", Duration: 15 * time.Second, AcquireTime: at, RenewTime: at, Transitions: 2}
	if _, err := d.Create(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(t.Context(), in); !errors.Is(err, ErrConflict) {
		t.Fatalf("second create: %v", err)
	}
	got, err := d.Get(t.Context())
	if err != nil || got.Holder != "pod-a" || got.Duration != 15*time.Second || got.Transitions != 2 || !got.RenewTime.Equal(at) {
		t.Fatalf("round trip %+v %v", got, err)
	}
	got.Holder = "pod-b"
	if _, err = d.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.Get(t.Context()); got.Holder != "pod-b" {
		t.Fatalf("after update %+v", got)
	}
}
