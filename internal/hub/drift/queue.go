package drift

import (
	"context"
	"sync"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// Queue is the in-process work queue for a hub without NATS. It holds at
// most one request per target: triggers for a target already queued or
// waiting collapse into it, and a trigger while the target is being
// checked queues it again once the check is done, so none is lost.
type Queue struct {
	// Metrics, if set, gets the pending count.
	Metrics *Metrics

	mu    sync.Mutex
	state map[render.TargetID]queued
	fifo  []render.TargetID
	out   int // handed out, not yet settled
	wake  chan struct{}
}

type queued int

const (
	waiting queued = iota + 1 // in fifo
	running                   // handed out
	rerun                     // handed out, and triggered again since
	delayed                   // handed back with Later; a timer requeues it
)

// NewQueue returns an empty queue.
func NewQueue() *Queue {
	return &Queue{state: map[render.TargetID]queued{}, wake: make(chan struct{}, 1)}
}

// Enqueue asks for id to be checked. It never blocks.
func (q *Queue) Enqueue(id render.TargetID) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch q.state[id] {
	case 0:
		q.push(id)
	case running:
		q.state[id] = rerun
	default: // already coming
	}
}

// push queues id; q.mu is held.
func (q *Queue) push(id render.TargetID) {
	q.state[id] = waiting
	q.fifo = append(q.fifo, id)
	q.update()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// update publishes the pending count, targets waiting or delayed; q.mu
// is held.
func (q *Queue) update() {
	q.Metrics.pending(len(q.state) - q.out)
}

// Next implements Source.
func (q *Queue) Next(ctx context.Context) (Work, error) {
	for {
		q.mu.Lock()
		if len(q.fifo) > 0 {
			id := q.fifo[0]
			q.fifo = q.fifo[1:]
			q.state[id] = running
			q.out++
			more := len(q.fifo) > 0
			q.update()
			q.mu.Unlock()
			if more { // pass the wake-up on to another worker
				select {
				case q.wake <- struct{}{}:
				default:
				}
			}
			return &queueWork{q: q, id: id}, nil
		}
		q.mu.Unlock()
		select {
		case <-q.wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

type queueWork struct {
	q    *Queue
	id   render.TargetID
	once sync.Once
}

func (w *queueWork) Target() render.TargetID { return w.id }

func (w *queueWork) Done() {
	w.once.Do(func() {
		q := w.q
		q.mu.Lock()
		defer q.mu.Unlock()
		q.out--
		if q.state[w.id] == rerun {
			q.push(w.id)
			return
		}
		delete(q.state, w.id)
		q.update()
	})
}

func (w *queueWork) Later(after time.Duration) {
	w.once.Do(func() {
		q := w.q
		q.mu.Lock()
		q.out--
		q.state[w.id] = delayed
		q.update()
		q.mu.Unlock()
		time.AfterFunc(after, func() {
			q.mu.Lock()
			defer q.mu.Unlock()
			q.push(w.id)
		})
	})
}
