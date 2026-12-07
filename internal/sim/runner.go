package sim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Sink receives the frames simulated agents send: a CountingSink offline, or
// a TunnelSink that sends them to a real hub.
type Sink interface {
	Send(ctx context.Context, f *agentv1.Frame) error
}

// CountingSink counts frames and bytes by message type. Safe for concurrent use.
type CountingSink struct {
	mu     sync.Mutex
	frames map[string]uint64
	bytes  uint64
}

// NewCountingSink returns an empty CountingSink.
func NewCountingSink() *CountingSink { return &CountingSink{frames: map[string]uint64{}} }

// Send records f.
func (c *CountingSink) Send(_ context.Context, f *agentv1.Frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames[bodyType(f)]++
	c.bytes += uint64(proto.Size(f)) //nolint:gosec // proto sizes are non-negative
	return nil
}

// Frames returns the count of frames of one type (e.g. "hello", "delta").
func (c *CountingSink) Frames(kind string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frames[kind]
}

// Bytes returns the total encoded size of all frames.
func (c *CountingSink) Bytes() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

func bodyType(f *agentv1.Frame) string {
	switch f.GetBody().(type) {
	case *agentv1.Frame_Hello:
		return "hello"
	case *agentv1.Frame_Snapshot:
		return "snapshot"
	case *agentv1.Frame_Delta:
		return "delta"
	case *agentv1.Frame_Heartbeat:
		return "heartbeat"
	default:
		return "other"
	}
}

// Options tune the simulation.
type Options struct {
	// Tick is how often the simulation advances. Default 10s.
	Tick time.Duration
	// HeartbeatEvery sends a heartbeat every N ticks per agent. Default 3.
	HeartbeatEvery int
	// ChurnPerTick is the fraction of agents that change state each tick.
	// Zero means the default (0.05); a negative value disables churn.
	ChurnPerTick float64
	// ChunkSize is the number of resources per snapshot chunk. Default 100.
	ChunkSize int
	// Seed makes churn reproducible.
	Seed uint64
}

func (o *Options) defaults() {
	if o.Tick <= 0 {
		o.Tick = 10 * time.Second
	}
	if o.HeartbeatEvery < 1 {
		o.HeartbeatEvery = 3
	}
	switch {
	case o.ChurnPerTick == 0:
		o.ChurnPerTick = 0.05
	case o.ChurnPerTick < 0:
		o.ChurnPerTick = 0 // disabled: rng.Float64() is never < 0
	}
	if o.ChunkSize < 1 {
		o.ChunkSize = 100
	}
}

// Runner drives every agent of a fleet from a single goroutine, so tens of
// thousands of simulated agents cost no goroutine stacks.
type Runner struct {
	fleet  *Fleet
	agents []*Agent
	sink   Sink
	opts   Options
	start  time.Time
	ticks  uint64
	mu     sync.Mutex // guards ticks for metrics
	rng    *rand.Rand
	nAgent map[string]int
	apply  chan applyReq
}

type applyReq struct {
	f    func() ([]*agentv1.Frame, error)
	done chan error
}

// NewRunner builds all agents for fleet.
func NewRunner(fleet *Fleet, sink Sink, opts Options) *Runner {
	opts.defaults()
	r := &Runner{
		fleet: fleet, sink: sink, opts: opts, start: time.Now(), nAgent: map[string]int{}, apply: make(chan applyReq),
		rng: rand.New(rand.NewPCG(opts.Seed, 0x73696d)), //nolint:gosec // deterministic simulation, not security
	}
	for _, s := range fleet.Sites {
		for _, a := range s.Agents() {
			r.agents = append(r.agents, a)
			r.nAgent[strings.ToLower(strings.TrimPrefix(a.Mode().String(), "AGENT_MODE_"))]++
		}
	}
	return r
}

// Agents returns all simulated agents.
func (r *Runner) Agents() []*Agent { return r.agents }

// Connect sends every agent's Hello and full snapshot.
func (r *Runner) Connect(ctx context.Context) error {
	for _, a := range r.agents {
		if err := r.sink.Send(ctx, a.Hello()); err != nil {
			return fmt.Errorf("hello from %s: %w", a.Identity().GetSite(), err)
		}
		for _, f := range a.Snapshot(r.opts.ChunkSize) {
			if err := r.sink.Send(ctx, f); err != nil {
				return fmt.Errorf("snapshot from %s: %w", a.Identity().GetSite(), err)
			}
		}
	}
	return nil
}

// Step advances the simulation by one tick: some agents churn, and agents due a
// heartbeat send one.
func (r *Runner) Step(ctx context.Context) error {
	r.mu.Lock()
	r.ticks++
	tick := r.ticks
	r.mu.Unlock()
	for i, a := range r.agents {
		if r.rng.Float64() < r.opts.ChurnPerTick {
			if f := a.Tick(); f != nil {
				if err := r.sink.Send(ctx, f); err != nil {
					return err
				}
			}
		}
		// Stagger heartbeats so agents don't all beat on the same tick.
		if (tick+uint64(i))%uint64(r.opts.HeartbeatEvery) == 0 { //nolint:gosec // i is non-negative
			if err := r.sink.Send(ctx, a.Heartbeat(time.Since(r.start))); err != nil {
				return err
			}
		}
	}
	return nil
}

// Run connects every agent, then steps every opts.Tick until ctx is cancelled.
func (r *Runner) Run(ctx context.Context) error {
	if err := r.Connect(ctx); err != nil {
		return err
	}
	t := time.NewTicker(r.opts.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case req := <-r.apply:
			req.done <- r.send(ctx, req.f)
		case <-t.C:
			if err := r.Step(ctx); err != nil {
				return err
			}
		}
	}
}

// Apply runs f on Run's goroutine, between steps, sends the frames it
// returns and waits for both. Changes made in f (Agent.Inject, Revert)
// are then serialised with churn, so each agent's deltas leave in
// generation order. It blocks until Run takes it or ctx ends.
func (r *Runner) Apply(ctx context.Context, f func() ([]*agentv1.Frame, error)) error {
	req := applyReq{f: f, done: make(chan error, 1)}
	select {
	case r.apply <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) send(ctx context.Context, f func() ([]*agentv1.Frame, error)) error {
	frames, err := f()
	for _, fr := range frames {
		if serr := r.sink.Send(ctx, fr); serr != nil {
			return errors.Join(err, serr)
		}
	}
	return err
}

// WriteMetrics writes simulator metrics in Prometheus text format. When sink is
// a *CountingSink, frame and byte counters are included.
func (r *Runner) WriteMetrics(w io.Writer) error {
	r.mu.Lock()
	ticks := r.ticks
	r.mu.Unlock()
	b := &strings.Builder{}
	fmt.Fprintf(b, "# TYPE bp_sim_sites gauge\nbp_sim_sites %d\n", len(r.fleet.Sites))
	b.WriteString("# TYPE bp_sim_agents gauge\n")
	modes := make([]string, 0, len(r.nAgent))
	for m := range r.nAgent {
		modes = append(modes, m)
	}
	sort.Strings(modes)
	for _, m := range modes {
		fmt.Fprintf(b, "bp_sim_agents{mode=%q} %d\n", m, r.nAgent[m])
	}
	fmt.Fprintf(b, "# TYPE bp_sim_ticks_total counter\nbp_sim_ticks_total %d\n", ticks)
	if cs, ok := r.sink.(*CountingSink); ok {
		b.WriteString("# TYPE bp_sim_frames_total counter\n")
		for _, k := range []string{"delta", "heartbeat", "hello", "snapshot"} {
			fmt.Fprintf(b, "bp_sim_frames_total{type=%q} %d\n", k, cs.Frames(k))
		}
		fmt.Fprintf(b, "# TYPE bp_sim_frame_bytes_total counter\nbp_sim_frame_bytes_total %d\n", cs.Bytes())
	}
	if ts, ok := r.sink.(*TunnelSink); ok {
		fmt.Fprintf(b, "# TYPE bp_sim_tunnels_connected gauge\nbp_sim_tunnels_connected %d\n", ts.Connected())
		fmt.Fprintf(b, "# TYPE bp_sim_tunnels_relayed gauge\nbp_sim_tunnels_relayed %d\n", ts.Relayed())
		fmt.Fprintf(b, "# TYPE bp_sim_frames_sent_total counter\nbp_sim_frames_sent_total %d\n", ts.Sent())
		fmt.Fprintf(b, "# TYPE bp_sim_frames_dropped_total counter\nbp_sim_frames_dropped_total %d\n", ts.Dropped())
	}
	_, err := io.WriteString(w, b.String())
	return err
}
