package natsbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// Drift detection (#33, ADR-0026). Under a namespace the subjects move to
// bp.ns.<ns>.<rest> and the stream gets -<ns>.
const (
	// DriftStream queues targets to check, one message per target.
	DriftStream = "DRIFT_WORK"
	// DriftWorkPrefix: bp.drift.work.<fleet>.<site>.<cluster|_>.
	DriftWorkPrefix = "bp.drift.work"
	// DriftChangedPrefix: bp.drift.changed.<fleet>.<site>.<cluster|_>, a
	// DriftChangedEvent when a target's report changes (best effort).
	DriftChangedPrefix = "bp.drift.changed"
	// driftConsumer is the drift workers' shared durable consumer.
	driftConsumer = "drift"
	// driftRenderQueue is the queue group relaying render events, so one
	// replica enqueues each although every replica renders.
	driftRenderQueue = "drift-render"
	// driftAckWait bounds one check; a worker that dies mid-check has its
	// target handed out again after it.
	driftAckWait = 2 * time.Minute
	// driftFetchWait is how long one pull waits, so workers notice shutdown.
	driftFetchWait = 2 * time.Second
)

// DriftChangedEvent announces a target's new drift report, without its
// entries.
type DriftChangedEvent struct {
	ID     render.TargetID      `json:"id"`
	Digest string               `json:"digest"`
	Layers []drift.LayerSummary `json:"layers"`
}

func (b *Bus) driftStream() string {
	if b.namespace == "" {
		return DriftStream
	}
	return DriftStream + "-" + b.namespace
}

func targetTokens(id render.TargetID) string {
	cluster := id.Cluster
	if cluster == "" {
		cluster = "_"
	}
	return id.Fleet + "." + id.Site + "." + cluster
}

// targetFromSubject parses <prefix>.<fleet>.<site>.<cluster|_>.
func targetFromSubject(prefix, subject string) (render.TargetID, bool) {
	rest, ok := strings.CutPrefix(subject, prefix+".")
	parts := strings.Split(rest, ".")
	if !ok || len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return render.TargetID{}, false
	}
	if parts[2] == "_" {
		parts[2] = ""
	}
	return render.TargetID{Fleet: parts[0], Site: parts[1], Cluster: parts[2]}, true
}

// EnsureDrift creates or updates the drift work stream and its consumer.
// The stream keeps one message per target, replacing an older one: any
// number of triggers for a target collapse into one check, across replicas.
func (b *Bus) EnsureDrift(ctx context.Context) (jetstream.Consumer, error) {
	if _, err := b.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: b.driftStream(), Description: "targets waiting for a drift check (ADR-0026)",
		Subjects: []string{b.subject(DriftWorkPrefix) + ".>"}, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, MaxAge: 24 * time.Hour, MaxMsgsPerSubject: 1, Discard: jetstream.DiscardOld,
	}); err != nil {
		return nil, fmt.Errorf("creating %s stream: %w", b.driftStream(), err)
	}
	cons, err := b.js.CreateOrUpdateConsumer(ctx, b.driftStream(), jetstream.ConsumerConfig{
		Durable: driftConsumer, Description: "hub drift workers (every replica)",
		AckPolicy: jetstream.AckExplicitPolicy, AckWait: driftAckWait, MaxAckPending: 4096,
	})
	if err != nil {
		return nil, fmt.Errorf("creating the drift consumer: %w", err)
	}
	return cons, nil
}

// EnqueueDrift asks for id to be checked, replacing a request already
// waiting for it.
func (b *Bus) EnqueueDrift(ctx context.Context, id render.TargetID) error {
	if _, err := b.js.Publish(ctx, b.subject(DriftWorkPrefix)+"."+targetTokens(id), nil); err != nil {
		return fmt.Errorf("queueing a drift check of %v: %w", id, err)
	}
	return nil
}

// DriftSource hands out the stream's work to drift.Service.Run.
func (b *Bus) DriftSource(ctx context.Context) (drift.Source, error) {
	cons, err := b.EnsureDrift(ctx)
	if err != nil {
		return nil, err
	}
	return driftSource{b: b, cons: cons}, nil
}

type driftSource struct {
	b    *Bus
	cons jetstream.Consumer
}

// Next implements drift.Source.
func (s driftSource) Next(ctx context.Context) (drift.Work, error) {
	prefix := s.b.subject(DriftWorkPrefix)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m, err := s.cons.Next(jetstream.FetchMaxWait(driftFetchWait))
		if errors.Is(err, nats.ErrTimeout) {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("taking drift work: %w", err)
		}
		id, ok := targetFromSubject(prefix, m.Subject())
		if !ok {
			s.b.log.WarnContext(ctx, "discarding malformed drift work", "subject", m.Subject())
			_ = m.Term()
			continue
		}
		return driftWork{m: m, id: id}, nil
	}
}

type driftWork struct {
	m  jetstream.Msg
	id render.TargetID
}

func (w driftWork) Target() render.TargetID { return w.id }

// Done acknowledges. If a newer request replaced this one meanwhile, the
// ack does nothing and the newer one is still delivered.
func (w driftWork) Done() { _ = w.m.Ack() }

func (w driftWork) Later(after time.Duration) { _ = w.m.NakWithDelay(after) }

// DriftPending is how many targets wait in the stream.
func (b *Bus) DriftPending(ctx context.Context) (uint64, error) {
	cons, err := b.js.Consumer(ctx, b.driftStream(), driftConsumer)
	if err != nil {
		return 0, fmt.Errorf("reading the drift consumer: %w", err)
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("reading the drift consumer: %w", err)
	}
	return info.NumPending + uint64(info.NumAckPending), nil //nolint:gosec // counts are non-negative
}

// DriftChanged implements drift.Publisher.
func (b *Bus) DriftChanged(_ context.Context, id render.TargetID, digest string, layers []drift.LayerSummary) error {
	data, err := json.Marshal(DriftChangedEvent{ID: id, Digest: digest, Layers: layers})
	if err != nil {
		return fmt.Errorf("encoding a drift event: %w", err)
	}
	if err = b.nc.Publish(b.subject(DriftChangedPrefix)+"."+targetTokens(id), data); err != nil {
		return fmt.Errorf("announcing the drift report of %v: %w", id, err)
	}
	return nil
}

// OnRendered calls fn for each target whose render changed, on one replica
// per event (a queue group), until the bus closes. fn runs on NATS's
// dispatcher: it should return quickly.
func (b *Bus) OnRendered(fn func(ctx context.Context, id render.TargetID)) error {
	subject := b.subject(RenderPrefix) + ".>"
	if _, err := b.nc.QueueSubscribe(subject, driftRenderQueue, func(m *nats.Msg) {
		var ev RenderedEvent
		if json.Unmarshal(m.Data, &ev) != nil || ev.ID.Fleet == "" || ev.ID.Site == "" {
			return
		}
		fn(b.ctx, ev.ID)
	}); err != nil {
		return fmt.Errorf("subscribing to %s: %w", subject, err)
	}
	return nil
}
