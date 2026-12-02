package gitsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Revisions is what sync needs from the desired-state service.
type Revisions interface {
	Head(ctx context.Context, fleet string) (desiredstore.Revision, error)
	Get(ctx context.Context, fleet string, id desiredstore.ID) (desiredstore.Revision, error)
	Log(ctx context.Context, fleet string, before desiredstore.ID, limit int) ([]desiredstore.Meta, error)
	Files(ctx context.Context, fleet string, id desiredstore.ID) ([]desired.SourceFile, error)
	Create(ctx context.Context, w desiredstore.Write) (desiredstore.Result, error)
	Pending(ctx context.Context, fleet string, all bool) ([]desiredstore.Pending, error)
	Decide(ctx context.Context, fleet string, id desiredstore.ID, d desiredstore.Decision) (desiredstore.Meta, error)
	Note(ctx context.Context, e desiredstore.AuditEntry) error
}

// States keeps each fleet's sync state (store.DesiredGitSync).
type States interface {
	Get(ctx context.Context, fleet string) (desiredstore.GitSync, error)
	Put(ctx context.Context, st desiredstore.GitSync) error
}

// maxExports bounds the commits one tick pushes; the rest follow on the
// next tick.
const maxExports = 50

// Syncer syncs one fleet. Tick is not safe for concurrent use: the Runner
// calls it under the fleet's lock.
type Syncer struct {
	Cfg       FleetConfig
	Remote    Remote
	Revisions Revisions
	States    States
	Log       *slog.Logger
	Metrics   *Metrics // nil: none
}

func (s *Syncer) logger() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

// side is what one tick sees.
type side struct {
	st   desiredstore.GitSync
	tip  string
	head desiredstore.Meta // ID 0: no revision yet
}

// Tick runs one sync of the fleet: it fetches the branch, compares both
// sides with what last matched, and exports, imports or stops.
func (s *Syncer) Tick(ctx context.Context) error {
	st, err := s.States.Get(ctx, s.Cfg.Fleet)
	if err != nil {
		return err
	}
	tip, err := s.Remote.Tip(ctx)
	if err != nil {
		return s.fail(ctx, st, err)
	}
	head, err := s.Revisions.Head(ctx, s.Cfg.Fleet)
	if err != nil && !errors.Is(err, desiredstore.ErrNotFound) && !errors.Is(err, desiredstore.ErrUnreadable) {
		return fmt.Errorf("reading the head: %w", err)
	}
	v := &side{st: st, tip: tip, head: head.Meta}
	v.st.Detail.GitTip, v.st.Detail.Head, v.st.Detail.Error = tip, head.ID, ""
	if err = s.step(ctx, v); err != nil {
		return s.fail(ctx, v.st, err)
	}
	s.Metrics.observe(v.st)
	return s.States.Put(ctx, v.st)
}

// fail records an error reaching or updating either side; sync carries
// on from the same pointers next time.
func (s *Syncer) fail(ctx context.Context, st desiredstore.GitSync, err error) error {
	s.logger().WarnContext(ctx, "desired-state Git sync failed", "fleet", s.Cfg.Fleet, "err", err)
	if st.State == desiredstore.SyncOK {
		st.State = desiredstore.SyncError
	}
	st.Detail.Error = err.Error()
	s.Metrics.failed(s.Cfg.Fleet)
	s.Metrics.observe(st)
	if putErr := s.States.Put(ctx, st); putErr != nil {
		return errors.Join(err, putErr)
	}
	return err
}

func (s *Syncer) step(ctx context.Context, v *side) error {
	if err := s.adoptOwnCommit(ctx, v); err != nil {
		return err
	}
	switch v.st.State {
	case desiredstore.SyncConflict:
		// Stays stopped until an admin resolves it, unless both sides now
		// hold the same files.
		return s.sameFiles(ctx, v)
	case desiredstore.SyncAwaitingAdmin:
		if wait, err := s.checkPending(ctx, v); wait || err != nil {
			return err
		}
	}
	if v.st.State == desiredstore.SyncInvalid {
		if v.tip == v.st.Detail.FailedCommit {
			// Not tried again; but a head change meanwhile is a conflict,
			// so an export never silently replaces the broken commit.
			if v.head.ID != v.st.LastRevision {
				return s.sameFiles(ctx, v)
			}
			return nil
		}
		v.st.Detail.FailedCommit, v.st.Detail.Problems = "", nil
	}
	v.st.State, v.st.Detail.Message = desiredstore.SyncOK, ""
	gitMoved, hubMoved := v.tip != v.st.LastCommit, v.head.ID != v.st.LastRevision
	switch {
	case !gitMoved && !hubMoved:
		return nil
	case gitMoved && hubMoved, gitMoved && !s.Cfg.Imports():
		return s.sameFiles(ctx, v)
	case hubMoved && s.Cfg.Exports():
		return s.export(ctx, v)
	case gitMoved:
		return s.importTip(ctx, v)
	}
	return nil // the head moved and this fleet only imports: nothing to do yet
}

// adoptOwnCommit moves the pointers to a branch tip that is this hub's
// export of a revision (a crash between pushing and saving the state).
func (s *Syncer) adoptOwnCommit(ctx context.Context, v *side) error {
	if v.tip == "" || v.tip == v.st.LastCommit {
		return nil
	}
	id, ok, err := s.ownExport(ctx, v.tip)
	if err != nil || !ok {
		return err
	}
	if id >= v.st.LastRevision && id <= v.head.ID {
		v.st.LastCommit, v.st.LastRevision = v.tip, id
	}
	return nil
}

// ownExport reports whether commit sha is this hub's export of one of the
// fleet's revisions, recognised by its trailers AND its files: a forged or
// edited trailer doesn't match, and the commit counts as anyone's
// (ADR-0023).
func (s *Syncer) ownExport(ctx context.Context, sha string) (desiredstore.ID, bool, error) {
	c, err := s.Remote.Commit(ctx, sha)
	if err != nil {
		return 0, false, err
	}
	n := revisionTrailer(c)
	if n <= 0 || c.Trailer("Blueprint-Fleet") != s.Cfg.Fleet {
		return 0, false, nil
	}
	rev, err := s.Revisions.Get(ctx, s.Cfg.Fleet, desiredstore.ID(n))
	switch {
	case errors.Is(err, desiredstore.ErrNotFound):
		return 0, false, nil
	case err != nil && !errors.Is(err, desiredstore.ErrUnreadable):
		return 0, false, err
	case c.Trailer("Blueprint-Tree") != rev.TreeDigest:
		return 0, false, nil
	}
	files, err := s.Remote.Files(ctx, sha)
	if errors.Is(err, ErrUnsafeTree) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return rev.ID, desiredstore.TreeDigest(files) == rev.TreeDigest, nil
}

// revisionTrailer is the commit's Blueprint-Revision, or 0.
func revisionTrailer(c Commit) int64 {
	n, err := strconv.ParseInt(c.Trailer("Blueprint-Revision"), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// sameFiles stops sync as a conflict, unless Git's tip and the head hold
// the same files, in which case both pointers simply advance.
func (s *Syncer) sameFiles(ctx context.Context, v *side) error {
	if v.tip != "" && v.head.ID != 0 {
		files, err := s.Remote.Files(ctx, v.tip)
		if err == nil && desiredstore.TreeDigest(files) == v.head.TreeDigest {
			v.st = desiredstore.GitSync{
				Fleet: v.st.Fleet, LastCommit: v.tip, LastRevision: v.head.ID, State: desiredstore.SyncOK,
				Detail: desiredstore.GitSyncDetail{GitTip: v.tip, Head: v.head.ID},
			}
			return nil
		}
	}
	if v.tip == "" && v.head.ID == 0 {
		v.st.LastCommit, v.st.LastRevision, v.st.State = "", 0, desiredstore.SyncOK
		return nil
	}
	if v.st.State != desiredstore.SyncConflict {
		s.logger().ErrorContext(ctx, "desired-state Git sync stopped: Blueprint and Git both changed; an admin must choose which wins",
			"fleet", s.Cfg.Fleet, "git_tip", v.tip, "head", v.head.ID, "last_commit", v.st.LastCommit, "last_revision", v.st.LastRevision)
	}
	v.st.State = desiredstore.SyncConflict
	v.st.Detail.Message = conflictMessage(s.Cfg, v)
	return nil
}

func conflictMessage(cfg FleetConfig, v *side) string {
	if !cfg.Imports() {
		return fmt.Sprintf("branch %s changed outside Blueprint (now %s); it is export-only. Resolve with bp desired git-resolve --winner blueprint|git", cfg.Branch, short(v.tip))
	}
	return fmt.Sprintf("Blueprint (revision %d) and Git (%s) both changed since they last matched (revision %d, %s). Resolve with bp desired git-resolve --winner blueprint|git",
		v.head.ID, short(v.tip), v.st.LastRevision, short(v.st.LastCommit))
}

func short(sha string) string {
	if sha == "" {
		return "no commit"
	}
	return sha[:min(12, len(sha))]
}

// export pushes each revision after the last synced one, in order, one
// commit each.
func (s *Syncer) export(ctx context.Context, v *side) error {
	chain, err := s.chainAfter(ctx, v.st.LastRevision, v.head.ID)
	if err != nil {
		return err
	}
	parent := v.st.LastCommit
	for _, r := range chain {
		files, err := s.Revisions.Files(ctx, s.Cfg.Fleet, r.ID)
		if err != nil {
			return fmt.Errorf("reading revision %d: %w", r.ID, err)
		}
		sha, err := s.Remote.Push(ctx, parent, files, exportCommit(s.Cfg.Fleet, r))
		if errors.Is(err, ErrRemoteMoved) {
			return nil // seen as a change in Git on the next tick
		}
		if err != nil {
			return err
		}
		parent = sha
		v.st.LastCommit, v.st.LastRevision, v.st.Detail.GitTip = sha, r.ID, sha
		s.Metrics.exported(s.Cfg.Fleet)
		s.logger().InfoContext(ctx, "desired-state revision exported to Git", "fleet", s.Cfg.Fleet, "revision", r.ID, "commit", sha)
		if err = s.States.Put(ctx, v.st); err != nil {
			return err
		}
	}
	return nil
}

// chainAfter lists the head chain after revision `after` up to head,
// oldest first, at most maxExports.
func (s *Syncer) chainAfter(ctx context.Context, after, head desiredstore.ID) ([]desiredstore.Meta, error) {
	var chain []desiredstore.Meta
	before := head + 1
	for {
		page, err := s.Revisions.Log(ctx, s.Cfg.Fleet, before, 200)
		if err != nil {
			return nil, fmt.Errorf("listing revisions: %w", err)
		}
		for _, m := range page {
			if m.ID <= after {
				page = nil
				break
			}
			chain = append(chain, m)
		}
		if len(page) < 200 {
			break
		}
		before = page[len(page)-1].ID
	}
	slices.Reverse(chain)
	return chain[:min(len(chain), maxExports)], nil
}

// exportCommit is the commit for a revision: its message, then trailers
// that let Blueprint recognise its own commits and anyone check them.
func exportCommit(fleet string, r desiredstore.Meta) ExportCommit {
	var b strings.Builder
	b.WriteString(strings.TrimRight(r.Message, "\n"))
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "Blueprint-Fleet: %s\nBlueprint-Revision: %d\n", fleet, r.ID)
	if r.Parent != 0 {
		fmt.Fprintf(&b, "Blueprint-Parent: %d\n", r.Parent)
	}
	fmt.Fprintf(&b, "Blueprint-Digest: %s\nBlueprint-Tree: %s\n", r.Digest, r.TreeDigest)
	return ExportCommit{Message: b.String(), Author: Person{Name: r.Author.Name}, When: r.Created}
}
