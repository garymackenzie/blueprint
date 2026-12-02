package gitsync

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

func gitFiles(swappiness string, extra ...string) map[string]entry {
	m := map[string]entry{"fleets/retail/global.yaml": {data: global(swappiness)}, "README.md": {data: "notes"}}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = entry{data: extra[i+1]}
	}
	return m
}

func (f *fixture) head() desiredstore.Revision {
	f.t.Helper()
	h, err := f.svc.Head(context.Background(), "retail")
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func TestImport(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Import)
	c1 := humanCommit(t, f.bare, "Set swappiness to 10\n\nReviewed in PR 7.", gitFiles("10"))
	st := f.tick()
	h := f.head()
	if st.State != desiredstore.SyncOK || st.LastCommit != c1 || st.LastRevision != h.ID || h.Author != desiredstore.GitImportAuthor ||
		h.Source.Kind != "git" || h.Source.GitCommit != c1 || !strings.HasPrefix(h.Message, "Import from Git: Set swappiness to 10\n") ||
		!strings.Contains(h.Message, "Git-Commit: "+c1+"\nGit-Author: Hana <hana@example.com>\nGit-Committer: Forge <forge@example.com>") {
		t.Fatalf("first import: %+v\n%+v", st, h.Meta)
	}
	humanCommit(t, f.bare, "one", gitFiles("20"))
	c3 := humanCommit(t, f.bare, "two", gitFiles("30"))
	st = f.tick()
	h = f.head()
	// The tip becomes one revision; the commits since are listed.
	if st.LastCommit != c3 || h.Parent != 1 || h.ID != 2 || !strings.Contains(h.Message, "- "+c3[:12]+" two (Hana)\n- ") || !strings.Contains(h.Message, " one (Hana)") {
		t.Fatalf("second import: %+v\n%s", st, h.Message)
	}
	// A commit that changes nothing in the fleet's files moves only the pointer.
	c4 := humanCommit(t, f.bare, "docs", gitFiles("30", "README.md", "more notes"))
	if st = f.tick(); st.LastCommit != c4 || st.LastRevision != 2 || f.head().ID != 2 {
		t.Fatalf("no change: %+v", st)
	}
	if testutil.ToFloat64(f.metrics.imports.WithLabelValues("retail")) != 2 {
		t.Error("imports metric")
	}
}

func TestBothWaysWithoutLoops(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Both)
	f.push("10") // revision 1, from the API
	st := f.tick()
	exported := f.branch()
	if st.LastRevision != 1 || exported.sha != st.LastCommit {
		t.Fatalf("export: %+v", st)
	}
	// The export is not imported back.
	if st = f.tick(); f.head().ID != 1 || st.LastCommit != exported.sha {
		t.Fatalf("re-import: %+v head %d", st, f.head().ID)
	}
	// A merged pull request comes in, on top of the export.
	merged := humanCommit(t, f.bare, "Merge pull request 8", gitFiles("20"))
	if st = f.tick(); st.LastCommit != merged || f.head().ID != 2 || f.head().Source.GitCommit != merged {
		t.Fatalf("import: %+v", st)
	}
	if again := f.tick(); again.LastCommit != merged || f.head().ID != 2 || f.branch().sha != merged {
		t.Fatal("the import was exported back")
	}
	// Then an API change goes out on top of it.
	f.push("30")
	st = f.tick()
	out := f.branch()
	if st.LastRevision != 3 || out.sha != st.LastCommit || out.parents != 1 || !strings.Contains(out.msg, "Blueprint-Revision: 3") {
		t.Fatalf("export after import: %+v %+v", st, out)
	}
	commits, _ := f.syncer.Remote.FirstParents(context.Background(), out.sha, "", 10)
	if len(commits) != 3 || commits[1].SHA != merged {
		t.Errorf("history %d commits", len(commits))
	}
}

func TestInvalidCommits(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Both)
	f.push("10")
	synced := f.tick()

	bad := humanCommit(t, f.bare, "typo", gitFiles("10", "fleets/retail/sites/s1.yaml", hdr+"kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {nope: 1}\n"))
	st := f.tick()
	if st.State != desiredstore.SyncInvalid || st.Detail.FailedCommit != bad || st.LastCommit != synced.LastCommit || f.head().ID != 1 ||
		len(st.Detail.Problems) != 1 || st.Detail.Problems[0].File != "sites/s1.yaml" || st.Detail.Problems[0].Line != 4 || st.Detail.Problems[0].Path != "os.nope" {
		t.Fatalf("invalid: %+v", st)
	}
	// Not tried again while the branch stays there.
	f.tick()
	if got := testutil.ToFloat64(f.metrics.failures.WithLabelValues("retail")); got != 1 {
		t.Errorf("failures %v, want 1", got)
	}
	// A fix is imported.
	fixed := humanCommit(t, f.bare, "fix", gitFiles("10", "fleets/retail/sites/s1.yaml", hdr+"kind: Site\nmetadata: {fleet: retail, name: s1}\n"))
	if st = f.tick(); st.State != desiredstore.SyncOK || st.LastCommit != fixed || f.head().ID != 2 || st.Detail.Problems != nil {
		t.Fatalf("fixed: %+v", st)
	}

	// Unsafe content is refused the same way.
	link := humanCommit(t, f.bare, "link", map[string]entry{"fleets/retail/global.yaml": {data: "/etc/shadow", mode: filemode.Symlink}})
	if st = f.tick(); st.State != desiredstore.SyncInvalid || st.Detail.FailedCommit != link || !strings.Contains(st.Detail.Problems[0].Msg, "symlinks") {
		t.Fatalf("symlink: %+v", st)
	}
	// A head change while Git holds a broken commit is a conflict: the
	// export doesn't silently replace it.
	f.push("40")
	if st = f.tick(); st.State != desiredstore.SyncConflict || f.branch().sha != link {
		t.Fatalf("head moved over an invalid commit: %+v", st)
	}
}

func TestNeverHeldForAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, Both)
	f.push("10")
	f.tick()
	// never sets approval: never on a group selecting env=<env>.
	never := func(swappiness, env string) map[string]entry {
		return gitFiles(swappiness, "fleets/retail/groups/lab.yaml",
			hdr+"kind: Group\nmetadata: {fleet: retail, name: lab}\nselector: {matchLabels: {env: "+env+"}}\nlabels: {blueprint.io/approval: never}\n")
	}

	c := humanCommit(t, f.bare, "lab runs unattended", never("10", "lab"))
	st := f.tick()
	if st.State != desiredstore.SyncAwaitingAdmin || st.Detail.Pending != 2 || f.head().ID != 1 || !strings.Contains(st.Detail.Message, "bp desired apply-pending --fleet retail 2") {
		t.Fatalf("held: %+v", st)
	}
	if st = f.tick(); st.State != desiredstore.SyncAwaitingAdmin || st.Detail.Pending != 2 {
		t.Fatalf("still waiting: %+v", st)
	}
	// An admin applies it in Blueprint: Git and Blueprint match again.
	if _, err := f.svc.Decide(ctx, "retail", 2, desiredstore.Decision{Action: desiredstore.ActionApplyPending, By: desiredstore.Author{Name: "root"}}); err != nil {
		t.Fatal(err)
	}
	if st = f.tick(); st.State != desiredstore.SyncOK || st.LastCommit != c || st.LastRevision != 2 || f.branch().sha != c {
		t.Fatalf("applied: %+v", st)
	}

	// Changing something else keeps the group as it is: no admin needed.
	humanCommit(t, f.bare, "swappiness", never("15", "lab"))
	if st = f.tick(); st.State != desiredstore.SyncOK || f.head().ID != 3 {
		t.Fatalf("unrelated change: %+v", st)
	}

	// Widening the group is held; rejected, sync waits until the branch changes.
	c2 := humanCommit(t, f.bare, "and staging", never("20", "staging"))
	f.tick()
	if _, err := f.svc.Decide(ctx, "retail", 4, desiredstore.Decision{Action: desiredstore.ActionRejectPending, By: desiredstore.Author{Name: "root"}}); err != nil {
		t.Fatal(err)
	}
	if st = f.tick(); st.State != desiredstore.SyncInvalid || st.Detail.FailedCommit != c2 || st.Detail.Problems[0].Msg != "rejected by root" {
		t.Fatalf("rejected: %+v", st)
	}

	// A held change is superseded when the branch moves on.
	humanCommit(t, f.bare, "again", never("30", "qa"))
	if st = f.tick(); st.State != desiredstore.SyncAwaitingAdmin || st.Detail.Pending != 5 {
		t.Fatalf("held again: %+v", st)
	}
	c5 := humanCommit(t, f.bare, "drop the lab group", gitFiles("30"))
	st = f.tick()
	ps, _ := f.svc.Pending(ctx, "retail", true)
	if st.State != desiredstore.SyncOK || st.LastCommit != c5 || ps[0].State != desiredstore.PendingSuperseded {
		t.Fatalf("superseded: %+v %+v", st, ps[0])
	}

	// A held change is superseded when the head moves, and that's a conflict.
	humanCommit(t, f.bare, "lab again", never("40", "lab"))
	f.tick()
	f.push("50")
	st = f.tick()
	ps, _ = f.svc.Pending(ctx, "retail", true)
	if st.State != desiredstore.SyncConflict || ps[0].State != desiredstore.PendingSuperseded {
		t.Fatalf("head moved while held: %+v %+v", st, ps[0])
	}
}

func TestImportOnlyConflict(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Import)
	humanCommit(t, f.bare, "first", gitFiles("10"))
	f.tick()
	f.push("20") // edited in Blueprint: not exported by an import-only fleet
	if st := f.tick(); st.State != desiredstore.SyncOK || f.head().ID != 2 {
		t.Fatalf("hub ahead: %+v", st)
	}
	humanCommit(t, f.bare, "second", gitFiles("30"))
	if st := f.tick(); st.State != desiredstore.SyncConflict || !strings.Contains(st.Detail.Message, "both changed") {
		t.Fatalf("both moved: %+v", st)
	}
}

func TestImportMessage(t *testing.T) {
	t.Parallel()
	var commits []Commit
	for range 25 {
		commits = append(commits, Commit{SHA: strings.Repeat("a", 40), Message: "subject\x00 " + strings.Repeat("é", 300) + "\nbody", Author: Person{Name: "N\xffame"}})
	}
	msg := importMessage(commits)
	if len(msg) > desiredstore.MaxMessage || !utf8.ValidString(msg) || strings.ContainsRune(msg, 0) || !strings.Contains(msg, "Git-Commit: "+strings.Repeat("a", 40)) {
		t.Errorf("message (%d bytes): %q", len(msg), msg)
	}
	if !strings.Contains(importMessage(commits[:21]), "- and earlier commits") {
		t.Error("no note of earlier commits")
	}
}
