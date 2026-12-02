package gitsync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

var root = desiredstore.Author{Name: "root", TokenID: "tok-root"}

// conflicted is a fleet syncing both ways where Blueprint (revision 2)
// and Git (a person's commit) both changed since revision 1.
func conflicted(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t, Both)
	f.push("10")
	f.tick()
	f.push("20")
	human := humanCommit(t, f.bare, "edited in Git", gitFiles("30"))
	if st := f.tick(); st.State != desiredstore.SyncConflict {
		t.Fatalf("not a conflict: %+v", st)
	}
	return f, human
}

func TestResolveBlueprintWins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, human := conflicted(t)
	st, err := f.syncer.Resolve(ctx, WinnerBlueprint, root)
	if err != nil {
		t.Fatal(err)
	}
	tip := f.branch()
	if st.State != desiredstore.SyncOK || st.LastCommit != tip.sha || st.LastRevision != 2 || st.Detail.Resolved.Winner != "blueprint" || st.Detail.Resolved.By != "root" ||
		!strings.HasPrefix(tip.msg, "Blueprint wins: revision 2 replaces the branch (resolved by root)") {
		t.Fatalf("resolved: %+v %+v", st, tip)
	}
	commits, _ := f.syncer.Remote.FirstParents(ctx, tip.sha, "", 10)
	if commits[1].SHA != human {
		t.Error("the person's commit isn't kept in Git's history")
	}
	files, _ := f.syncer.Remote.Files(ctx, tip.sha)
	if desiredstore.TreeDigest(files) != f.head().TreeDigest {
		t.Error("Git doesn't hold the head's files")
	}
	// Sync carries on with nothing to do; the decision is audited.
	if again := f.tick(); again.State != desiredstore.SyncOK || f.branch().sha != tip.sha || f.head().ID != 2 {
		t.Fatalf("after: %+v", again)
	}
	audit, _ := f.svc.Audit(ctx, "retail", 0, 1)
	if audit[0].Action != desiredstore.ActionResolveGit || audit[0].ChangedBy != "root" || audit[0].TokenID != "tok-root" {
		t.Errorf("audit %+v", audit[0])
	}
}

func TestResolveGitWins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, human := conflicted(t)
	st, err := f.syncer.Resolve(ctx, WinnerGit, root)
	if err != nil {
		t.Fatal(err)
	}
	h := f.head()
	if st.State != desiredstore.SyncOK || st.LastCommit != human || st.LastRevision != h.ID || h.ID != 3 || h.Parent != 2 || h.Author.Name != "root" || h.Source.GitCommit != human {
		t.Fatalf("resolved: %+v %+v", st, h.Meta)
	}
	if again := f.tick(); again.State != desiredstore.SyncOK || f.branch().sha != human {
		t.Fatalf("after: %+v", again)
	}
	// Revision 2 is still in the history to go back to.
	if r, err := f.svc.Get(ctx, "retail", 2); err != nil || r.ID != 2 {
		t.Errorf("revision 2: %v", err)
	}
}

func TestResolveGitWinsNeedsValidAndCountsAsAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, Both)
	f.push("10")
	f.tick()
	f.push("20")
	humanCommit(t, f.bare, "broken", gitFiles("30", "fleets/retail/sites/s.yaml", "kind: Nope\n"))
	f.tick()
	humanCommit(t, f.bare, "lab", gitFiles("30", "fleets/retail/groups/lab.yaml",
		hdr+"kind: Group\nmetadata: {fleet: retail, name: lab}\nselector: {matchLabels: {env: lab}}\nlabels: {blueprint.io/approval: never}\n",
		"fleets/retail/sites/s.yaml", "kind: Nope\n"))
	if st := f.tick(); st.State != desiredstore.SyncConflict {
		t.Fatalf("setup: %+v", st)
	}
	if _, err := f.syncer.Resolve(ctx, WinnerGit, root); !errors.Is(err, desiredstore.ErrInvalid) {
		t.Fatalf("an invalid tip won: %v", err)
	}
	if st, _ := f.states.Get(ctx, "retail"); st.State != desiredstore.SyncConflict {
		t.Fatalf("not still a conflict: %+v", st)
	}
	humanCommit(t, f.bare, "fixed", gitFiles("30", "fleets/retail/groups/lab.yaml",
		hdr+"kind: Group\nmetadata: {fleet: retail, name: lab}\nselector: {matchLabels: {env: lab}}\nlabels: {blueprint.io/approval: never}\n"))
	if _, err := f.syncer.Resolve(ctx, WinnerGit, root); err != nil {
		t.Fatal(err)
	}
	if h := f.head(); !h.NeededAdmin || h.Author.Name != "root" {
		t.Errorf("never via the resolving admin: %+v", h.Meta)
	}
}

func TestResolveRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, Both)
	f.push("10")
	f.tick()
	if _, err := f.syncer.Resolve(ctx, WinnerGit, root); !errors.Is(err, ErrNotConflict) {
		t.Errorf("no conflict: %v", err)
	}
	if _, err := f.syncer.Resolve(ctx, "both", root); !errors.Is(err, ErrWinner) {
		t.Errorf("bad winner: %v", err)
	}

	g, _ := conflicted(t)
	r := NewRunner(g.states, nil, g.syncer)
	if _, err := r.Resolve(ctx, "lab", WinnerGit, root); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("unknown fleet: %v", err)
	}
	unlock, _, _ := g.states.Lock(ctx, "retail")
	go func() { time.Sleep(300 * time.Millisecond); unlock() }()
	if st, err := r.Resolve(ctx, "retail", WinnerBlueprint, root); err != nil || st.State != desiredstore.SyncOK {
		t.Fatalf("after the lock freed: %+v %v", st, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	unlock, _, _ = g.states.Lock(ctx, "retail")
	defer unlock()
	if _, err := r.Resolve(cctx, "retail", WinnerBlueprint, root); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}
