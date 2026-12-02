package scale

import (
	"context"
	"fmt"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// Sender is what Router needs from a sink: a sim.TunnelSink.
type Sender interface {
	sim.Sink
	// Dropped counts frames not sent because the agent's tunnel was down.
	Dropped() uint64
}

// Sent is one state delta that went down an agent's tunnel.
type Sent struct {
	Agent      string // the hub's agent ID
	Site       string
	Generation uint64
	At         time.Time // when the simulator sent it
}

// Router is the simulation's sink: it sends each frame through the sink for
// the frame's site (Sinks, else Default), and, while recording, notes when
// each delta was sent, so lag can be measured against when the hub stored it.
// Sends are serialised, which makes the dropped count exact per frame.
type Router struct {
	Sinks   map[string]Sender // by site
	Default Sender
	// Agent maps a simulated identity to the hub's agent ID.
	Agent func(*agentv1.Identity) string
	// Timeout bounds one send, so a dead tunnel can't stall the simulation.
	// Default 5s.
	Timeout time.Duration
	Now     func() time.Time

	mu        sync.Mutex
	recording bool
	sent      []Sent
}

// Record turns recording of sent deltas on or off.
func (r *Router) Record(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recording = on
}

// Sent returns the deltas recorded so far, oldest first.
func (r *Router) Sent() []Sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Sent(nil), r.sent...)
}

// Send implements sim.Sink.
func (r *Router) Send(ctx context.Context, f *agentv1.Frame) error {
	site := f.GetOrigin().GetSite()
	s := r.Sinks[site]
	if s == nil {
		s = r.Default
	}
	if s == nil {
		return fmt.Errorf("no sink for site %q", site)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	before, at := s.Dropped(), now()
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.Send(sctx, f); err != nil {
		return err
	}
	if d := f.GetDelta(); d != nil && r.recording && s.Dropped() == before {
		r.sent = append(r.sent, Sent{Agent: r.Agent(f.GetOrigin()), Site: site, Generation: d.GetGeneration(), At: at})
	}
	return nil
}
