// Package desiredtest provides an in-memory desiredstore.Repo for tests
// of the packages built on the desired-state store (the API, the CLI, Git
// sync). It follows the Postgres repository's rules: compare-and-set on
// the head, pending revisions that don't move it, and an audit trail.
package desiredtest

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Repo is an in-memory desiredstore.Repo. Its zero value is ready to use.
type Repo struct {
	mu      sync.Mutex
	revs    []desiredstore.Record
	heads   map[string]desiredstore.ID
	pending map[desiredstore.ID]*desiredstore.Pending
	audit   []desiredstore.AuditEntry
	// Now stamps new revisions; default time.Now.
	Now func() time.Time
}

func (r *Repo) init() {
	if r.heads == nil {
		r.heads, r.pending = map[string]desiredstore.ID{}, map[desiredstore.ID]*desiredstore.Pending{}
	}
}

func (r *Repo) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now().UTC()
}

func (r *Repo) record(fleet, action string, from, to desiredstore.ID, admin bool, by desiredstore.Author) {
	r.audit = append(r.audit, desiredstore.AuditEntry{
		ID: int64(len(r.audit) + 1), At: r.now(), Fleet: fleet, Action: action,
		From: from, To: to, NeededAdmin: admin, ChangedBy: by.Name, TokenID: by.TokenID,
	})
}

// Create implements desiredstore.Repo.
func (r *Repo) Create(_ context.Context, rec desiredstore.Record) (desiredstore.Meta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	if !rec.Pending && r.heads[rec.Fleet] != rec.Parent {
		return desiredstore.Meta{}, &desiredstore.ConflictError{Head: r.heads[rec.Fleet]}
	}
	rec.ID, rec.Created, rec.Files = desiredstore.ID(len(r.revs)+1), r.now(), append([]desired.SourceFile(nil), rec.Files...)
	rec.Meta.Files = len(rec.Files)
	sort.Slice(rec.Files, func(i, j int) bool { return rec.Files[i].Path < rec.Files[j].Path })
	r.revs = append(r.revs, rec)
	action := rec.Action
	if rec.Pending {
		action = desiredstore.ActionHoldPending
		r.pending[rec.ID] = &desiredstore.Pending{Meta: rec.Meta, Reason: rec.PendingReason, State: desiredstore.PendingOpen}
	} else {
		r.heads[rec.Fleet] = rec.ID
	}
	r.record(rec.Fleet, action, rec.Parent, rec.ID, rec.NeededAdmin, rec.Author)
	return rec.Meta, nil
}

func (r *Repo) get(fleet string, id desiredstore.ID) (desiredstore.Record, error) {
	if id <= 0 || int(id) > len(r.revs) || r.revs[id-1].Fleet != fleet {
		return desiredstore.Record{}, desiredstore.ErrNotFound
	}
	return r.revs[id-1], nil
}

// Head implements desiredstore.Repo.
func (r *Repo) Head(_ context.Context, fleet string) (desiredstore.Meta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	id, ok := r.heads[fleet]
	if !ok {
		return desiredstore.Meta{}, desiredstore.ErrNotFound
	}
	rec, err := r.get(fleet, id)
	return rec.Meta, err
}

// Meta implements desiredstore.Repo.
func (r *Repo) Meta(_ context.Context, fleet string, id desiredstore.ID) (desiredstore.Meta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, err := r.get(fleet, id)
	return rec.Meta, err
}

// Files implements desiredstore.Repo.
func (r *Repo) Files(_ context.Context, fleet string, id desiredstore.ID) ([]desired.SourceFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, err := r.get(fleet, id)
	return rec.Files, err
}

// Log implements desiredstore.Repo.
func (r *Repo) Log(_ context.Context, fleet string, before desiredstore.ID, limit int) ([]desiredstore.Meta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	var out []desiredstore.Meta
	for i := len(r.revs) - 1; i >= 0 && len(out) < limit; i-- {
		rec := r.revs[i]
		p := r.pending[rec.ID]
		if rec.Fleet == fleet && rec.ID <= r.heads[fleet] && (before == 0 || rec.ID < before) && (p == nil || p.State == desiredstore.PendingApplied) {
			out = append(out, rec.Meta)
		}
	}
	return out, nil
}

// Pending implements desiredstore.Repo.
func (r *Repo) Pending(_ context.Context, fleet string, all bool) ([]desiredstore.Pending, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	var out []desiredstore.Pending
	for i := len(r.revs) - 1; i >= 0; i-- {
		if p := r.pending[r.revs[i].ID]; p != nil && p.Fleet == fleet && (all || p.State == desiredstore.PendingOpen) {
			out = append(out, *p)
		}
	}
	return out, nil
}

// Decide implements desiredstore.Repo.
func (r *Repo) Decide(_ context.Context, fleet string, id desiredstore.ID, d desiredstore.Decision) (desiredstore.Meta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	p, ok := r.pending[id]
	if !ok || p.Fleet != fleet || p.State != desiredstore.PendingOpen {
		return desiredstore.Meta{}, desiredstore.ErrNotPending
	}
	switch d.Action {
	case desiredstore.ActionApplyPending:
		if r.heads[fleet] != p.Parent {
			return desiredstore.Meta{}, &desiredstore.ConflictError{Head: r.heads[fleet]}
		}
		r.heads[fleet], p.State = id, desiredstore.PendingApplied
	case desiredstore.ActionRejectPending:
		p.State = desiredstore.PendingRejected
	default:
		p.State = desiredstore.PendingSuperseded
	}
	at := r.now()
	p.DecidedBy, p.DecidedAt = d.By.Name, &at
	r.record(fleet, d.Action, p.Parent, id, p.NeededAdmin, d.By)
	return p.Meta, nil
}

// Audit implements desiredstore.Repo.
func (r *Repo) Audit(_ context.Context, fleet string, before int64, limit int) ([]desiredstore.AuditEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []desiredstore.AuditEntry
	for i := len(r.audit) - 1; i >= 0 && len(out) < limit; i-- {
		if a := r.audit[i]; a.Fleet == fleet && (before == 0 || a.ID < before) {
			out = append(out, a)
		}
	}
	return out, nil
}

// Note implements desiredstore.Repo.
func (r *Repo) Note(_ context.Context, e desiredstore.AuditEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.record(e.Fleet, e.Action, e.From, e.To, e.NeededAdmin, desiredstore.Author{Name: e.ChangedBy, TokenID: e.TokenID})
	return nil
}
