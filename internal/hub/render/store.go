package render

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound means no render is stored for a target or digest.
var ErrNotFound = errors.New("not rendered")

// Stored is a target's current render as the store holds it.
type Stored struct {
	Result
	// Revision is the desired-state revision it was rendered from (#30).
	Revision   int64     `json:"revision"`
	RenderedAt time.Time `json:"renderedAt"`
	// ChangedAt is when its status or digest last changed.
	ChangedAt time.Time `json:"changedAt"`
	// InvalidSince is when it became invalid; zero when valid.
	InvalidSince time.Time `json:"invalidSince,omitzero"`
}

// Store keeps each target's current render, with bodies stored once per
// digest (ADR-0024). internal/hub/store implements it on Postgres.
type Store interface {
	// Put stores results rendered from revision, all of fleet. With
	// complete, targets of fleet missing from results are deleted. It
	// returns the results whose status or digest changed, new ones included.
	Put(ctx context.Context, fleet string, revision int64, results []Result, complete bool) ([]Result, error)
	// Get returns a target's stored render, with its body, or ErrNotFound.
	Get(ctx context.Context, id TargetID) (Stored, error)
	// Digests returns the status and digest of every stored target of fleet.
	Digests(ctx context.Context, fleet string) (map[TargetID]Result, error)
}
