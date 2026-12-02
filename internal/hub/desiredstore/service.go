package desiredstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Service validates and stores revisions and reads them back parsed.
type Service struct {
	Repo    Repo
	Targets Targets   // nil: no render check (tests only)
	Events  Publisher // nil: no announcements
	Limits  Limits
	Logger  *slog.Logger
	// CacheSize is how many parsed revisions to keep; default 16.
	CacheSize int

	once  sync.Once
	cache *setCache
}

func (s *Service) init() {
	s.once.Do(func() {
		n := s.CacheSize
		if n <= 0 {
			n = 16
		}
		s.cache = newSetCache(n)
		if s.Logger == nil {
			s.Logger = slog.New(slog.DiscardHandler)
		}
	})
}

// Write is a new revision to create.
type Write struct {
	Fleet   string
	Parent  ID // the head the author started from; 0 for the first
	Files   []desired.SourceFile
	Message string
	Author  Author
	// Admin says the caller may make changes that need an admin.
	Admin  bool
	Source Source // Kind defaults to "api"
	Action string // defaults to ActionPush
	// HoldForAdmin stores a change that needs an admin as a pending
	// revision instead of refusing it (Git import).
	HoldForAdmin bool
	// DryRun validates and diffs without storing anything.
	DryRun bool
}

// Result is what Create did.
type Result struct {
	Revision Meta             `json:"revision"`
	Changes  []desired.Change `json:"changes"`
	// NeverScopes are the scopes that made the change need an admin.
	NeverScopes []string `json:"never_scopes,omitempty"`
	Pending     bool     `json:"pending,omitempty"`
	DryRun      bool     `json:"dry_run,omitempty"`
}

// Create validates w and stores it as the fleet's new head (or as a
// pending revision). Errors: *ProblemsError, *ConflictError, ErrNoChange,
// *NeedsAdminError, ErrNotFound (unknown parent).
func (s *Service) Create(ctx context.Context, w Write) (Result, error) {
	s.init()
	if msg := checkMeta(w); msg != "" {
		return Result{}, &ProblemsError{Problems: desired.ValidationErrors{{Msg: msg}}}
	}
	// Fail fast on a stale parent; the repository's compare-and-set
	// still decides races.
	switch head, err := s.Repo.Head(ctx, w.Fleet); {
	case errors.Is(err, ErrNotFound):
		if w.Parent != 0 {
			return Result{}, &ConflictError{}
		}
	case err != nil:
		return Result{}, fmt.Errorf("reading the head: %w", err)
	case head.ID != w.Parent:
		return Result{}, &ConflictError{Head: head.ID}
	}
	files, probs := checkFiles(w.Files, s.Limits)
	if probs.Err() != nil {
		return Result{}, &ProblemsError{Problems: probs}
	}
	set, err := s.validate(ctx, w.Fleet, files)
	if err != nil {
		return Result{}, err
	}
	var parent *Revision
	if w.Parent != 0 {
		p, getErr := s.Get(ctx, w.Fleet, w.Parent)
		if getErr != nil && !errors.Is(getErr, ErrUnreadable) {
			return Result{}, fmt.Errorf("reading the parent revision: %w", getErr)
		}
		parent = &p
	}
	tree := TreeDigest(files)
	if parent != nil && parent.TreeDigest == tree {
		return Result{}, ErrNoChange
	}
	var parentSet *desired.Set
	if parent != nil {
		parentSet = parent.Set
	}
	res := Result{Changes: desired.Diff(parentSet, set), NeverScopes: desired.NeverChanges(parentSet, set)}
	if res.Changes == nil {
		res.Changes = []desired.Change{}
	}
	needsAdmin := len(res.NeverScopes) > 0
	if needsAdmin && !w.Admin && !w.HoldForAdmin {
		return Result{}, &NeedsAdminError{Scopes: res.NeverScopes}
	}
	rec := Record{
		Meta: Meta{
			Fleet: w.Fleet, Parent: w.Parent, Author: w.Author, Message: w.Message,
			Digest: set.Digest(), TreeDigest: tree, Files: len(files), Bytes: totalBytes(files),
			Source: w.Source, NeededAdmin: needsAdmin,
		},
		Files: files, Action: w.Action,
	}
	if rec.Source.Kind == "" {
		rec.Source.Kind = "api"
	}
	if rec.Action == "" {
		rec.Action = ActionPush
	}
	if needsAdmin && !w.Admin {
		rec.Pending, rec.PendingReason = true, "needs an admin: approval settings changed in "+strings.Join(res.NeverScopes, ", ")
	}
	res.Pending = rec.Pending
	if w.DryRun {
		res.Revision, res.DryRun = rec.Meta, true
		return res, nil
	}
	meta, err := s.Repo.Create(ctx, rec)
	if err != nil {
		return Result{}, err
	}
	res.Revision = meta
	s.cache.put(meta.ID, set)
	s.Logger.InfoContext(ctx, "desired-state revision created", "fleet", meta.Fleet, "revision", meta.ID,
		"parent", meta.Parent, "author", meta.Author.Name, "action", rec.Action, "pending", rec.Pending, "needed_admin", needsAdmin)
	if !rec.Pending {
		s.announce(ctx, meta)
	}
	return res, nil
}

func checkMeta(w Write) string {
	switch {
	case w.Fleet == "":
		return "no fleet"
	case strings.TrimSpace(w.Message) == "":
		return "a revision needs a message"
	case len(w.Message) > MaxMessage:
		return fmt.Sprintf("messages are at most %d bytes", MaxMessage)
	case w.Author.Name == "":
		return "no author"
	case w.Parent < 0:
		return "bad parent"
	}
	return ""
}

func totalBytes(files []desired.SourceFile) int64 {
	var n int64
	for _, f := range files {
		n += int64(len(f.Data))
	}
	return n
}

// validate parses files as fleet's set and renders every current target
// of the fleet, so lock violations and group conflicts are refused now.
func (s *Service) validate(ctx context.Context, fleet string, files []desired.SourceFile) (*desired.Set, error) {
	set, probs := desired.ParseFiles(files)
	if probs.Err() == nil && len(set.Docs) == 0 {
		probs = append(probs, desired.ValidationError{Msg: "no desired-state documents"})
	}
	if probs.Err() == nil && set.Fleet != fleet {
		probs = append(probs, desired.ValidationError{Msg: fmt.Sprintf("the documents are for fleet %q, not %q", set.Fleet, fleet)})
	}
	if probs.Err() != nil {
		return nil, &ProblemsError{Problems: probs}
	}
	if s.Targets == nil {
		return set, nil
	}
	targets, err := s.Targets.Targets(ctx, fleet)
	if err != nil {
		return nil, fmt.Errorf("listing the fleet's sites and clusters: %w", err)
	}
	seen := map[string]bool{}
	for _, t := range targets {
		_, ps := set.Resolve(t)
		for _, p := range ps {
			// The same problem shows once, however many targets hit it.
			if key := p.Error(); !seen[key] {
				seen[key] = true
				probs = append(probs, p)
			}
		}
	}
	if probs.Err() != nil {
		return nil, &ProblemsError{Problems: probs}
	}
	return set, nil
}

func (s *Service) announce(ctx context.Context, m Meta) {
	if s.Events != nil {
		s.Events.HeadChanged(ctx, HeadChanged{Fleet: m.Fleet, Revision: m.ID, Parent: m.Parent, Digest: m.Digest})
	}
}

// Revert creates a revision whose files are those of revision target, on
// top of parent. The head never moves backwards.
func (s *Service) Revert(ctx context.Context, w Write, target ID) (Result, error) {
	s.init()
	if _, err := s.Repo.Meta(ctx, w.Fleet, target); err != nil {
		return Result{}, err
	}
	files, err := s.Repo.Files(ctx, w.Fleet, target)
	if err != nil {
		return Result{}, fmt.Errorf("reading revision %d: %w", target, err)
	}
	w.Files, w.Action = files, ActionRevert
	return s.Create(ctx, w)
}

// Head is the fleet's head revision, parsed, or ErrNotFound.
func (s *Service) Head(ctx context.Context, fleet string) (Revision, error) {
	m, err := s.Repo.Head(ctx, fleet)
	if err != nil {
		return Revision{}, err
	}
	return s.load(ctx, m)
}

// Get is one revision of the fleet, parsed. A stored revision that no
// longer parses returns its Meta with ErrUnreadable.
func (s *Service) Get(ctx context.Context, fleet string, id ID) (Revision, error) {
	m, err := s.Repo.Meta(ctx, fleet, id)
	if err != nil {
		return Revision{}, err
	}
	return s.load(ctx, m)
}

func (s *Service) load(ctx context.Context, m Meta) (Revision, error) {
	s.init()
	if set := s.cache.get(m.ID); set != nil {
		return Revision{Meta: m, Set: set}, nil
	}
	files, err := s.Repo.Files(ctx, m.Fleet, m.ID)
	if err != nil {
		return Revision{}, fmt.Errorf("reading revision %d: %w", m.ID, err)
	}
	set, probs := desired.ParseFiles(files)
	if probs.Err() != nil {
		return Revision{Meta: m}, fmt.Errorf("revision %d: %w: %w", m.ID, ErrUnreadable, probs)
	}
	s.cache.put(m.ID, set)
	return Revision{Meta: m, Set: set}, nil
}

// Diff lists the changes from revision from (0: nothing) to revision to.
func (s *Service) Diff(ctx context.Context, fleet string, from, to ID) ([]desired.Change, error) {
	var a *desired.Set
	if from != 0 {
		r, err := s.Get(ctx, fleet, from)
		if err != nil {
			return nil, err
		}
		a = r.Set
	}
	b, err := s.Get(ctx, fleet, to)
	if err != nil {
		return nil, err
	}
	out := desired.Diff(a, b.Set)
	if out == nil {
		out = []desired.Change{}
	}
	return out, nil
}

// Decide applies, rejects or supersedes an open pending revision. Only
// admins apply or reject (the caller checks); applying announces the new
// head.
func (s *Service) Decide(ctx context.Context, fleet string, id ID, d Decision) (Meta, error) {
	s.init()
	m, err := s.Repo.Decide(ctx, fleet, id, d)
	if err != nil {
		return Meta{}, err
	}
	s.Logger.InfoContext(ctx, "pending desired-state revision decided", "fleet", fleet, "revision", id, "action", d.Action, "by", d.By.Name)
	if d.Action == ActionApplyPending {
		s.announce(ctx, m)
	}
	return m, nil
}

// Log is the fleet's head chain, newest first (see Repo.Log).
func (s *Service) Log(ctx context.Context, fleet string, before ID, limit int) ([]Meta, error) {
	return s.Repo.Log(ctx, fleet, before, limit)
}

// Files are a revision's files, sorted by path.
func (s *Service) Files(ctx context.Context, fleet string, id ID) ([]desired.SourceFile, error) {
	if _, err := s.Repo.Meta(ctx, fleet, id); err != nil {
		return nil, err
	}
	return s.Repo.Files(ctx, fleet, id)
}

// Pending lists the fleet's pending revisions (open only, or all).
func (s *Service) Pending(ctx context.Context, fleet string, all bool) ([]Pending, error) {
	return s.Repo.Pending(ctx, fleet, all)
}

// Audit is the fleet's audit trail, newest first.
func (s *Service) Audit(ctx context.Context, fleet string, before int64, limit int) ([]AuditEntry, error) {
	return s.Repo.Audit(ctx, fleet, before, limit)
}

// Note adds an audit entry that moves no head.
func (s *Service) Note(ctx context.Context, e AuditEntry) error {
	return s.Repo.Note(ctx, e)
}
