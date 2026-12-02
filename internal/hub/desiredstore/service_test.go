package desiredstore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// fakeRepo is an in-memory Repo with the same compare-and-set rules.
type fakeRepo struct {
	mu      sync.Mutex
	revs    []Record
	heads   map[string]ID
	pending map[ID]*Pending
	audit   []string
	fail    error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{heads: map[string]ID{}, pending: map[ID]*Pending{}}
}

func (f *fakeRepo) Create(_ context.Context, r Record) (Meta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return Meta{}, f.fail
	}
	if !r.Pending && f.heads[r.Fleet] != r.Parent {
		return Meta{}, &ConflictError{Head: f.heads[r.Fleet]}
	}
	r.ID, r.Created = ID(len(f.revs)+1), time.Unix(int64(len(f.revs)), 0).UTC()
	f.revs = append(f.revs, r)
	if r.Pending {
		f.pending[r.ID] = &Pending{Meta: r.Meta, Reason: r.PendingReason, State: PendingOpen}
	} else {
		f.heads[r.Fleet] = r.ID
	}
	f.audit = append(f.audit, r.Action)
	return r.Meta, nil
}

func (f *fakeRepo) get(fleet string, id ID) (Record, error) {
	if id <= 0 || int(id) > len(f.revs) || f.revs[id-1].Fleet != fleet {
		return Record{}, ErrNotFound
	}
	return f.revs[id-1], nil
}

func (f *fakeRepo) Head(_ context.Context, fleet string) (Meta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.heads[fleet]
	if !ok {
		return Meta{}, ErrNotFound
	}
	r, err := f.get(fleet, id)
	return r.Meta, err
}

func (f *fakeRepo) Meta(_ context.Context, fleet string, id ID) (Meta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(fleet, id)
	return r.Meta, err
}

func (f *fakeRepo) Files(_ context.Context, fleet string, id ID) ([]desired.SourceFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(fleet, id)
	return r.Files, err
}

func (f *fakeRepo) Log(_ context.Context, fleet string, before ID, limit int) ([]Meta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Meta
	for i := len(f.revs) - 1; i >= 0 && len(out) < limit; i-- {
		r := f.revs[i]
		if r.Fleet == fleet && !r.Pending && (before == 0 || r.ID < before) {
			out = append(out, r.Meta)
		}
	}
	return out, nil
}

func (f *fakeRepo) Pending(_ context.Context, fleet string, all bool) ([]Pending, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Pending
	for _, p := range f.pending {
		if p.Fleet == fleet && (all || p.State == PendingOpen) {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (f *fakeRepo) Decide(_ context.Context, fleet string, id ID, d Decision) (Meta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[id]
	if !ok || p.Fleet != fleet || p.State != PendingOpen {
		return Meta{}, ErrNotPending
	}
	switch d.Action {
	case ActionApplyPending:
		if f.heads[fleet] != p.Parent {
			return Meta{}, &ConflictError{Head: f.heads[fleet]}
		}
		f.heads[fleet], p.State = id, PendingApplied
	case ActionRejectPending:
		p.State = PendingRejected
	default:
		p.State = PendingSuperseded
	}
	f.audit = append(f.audit, d.Action)
	return p.Meta, nil
}

func (f *fakeRepo) Audit(_ context.Context, fleet string, _ int64, _ int) ([]AuditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []AuditEntry
	for i := len(f.audit) - 1; i >= 0; i-- {
		out = append(out, AuditEntry{ID: int64(i + 1), Fleet: fleet, Action: f.audit[i]})
	}
	return out, nil
}

func (f *fakeRepo) Note(_ context.Context, e AuditEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audit = append(f.audit, e.Action)
	return nil
}

type fakeTargets []desired.Target

func (t fakeTargets) Targets(context.Context, string) ([]desired.Target, error) { return t, nil }

type events struct {
	mu  sync.Mutex
	got []HeadChanged
}

func (e *events) HeadChanged(_ context.Context, h HeadChanged) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.got = append(e.got, h)
}

const hdr = "apiVersion: desired.blueprint.dev/v1alpha1\n"

func files(kv ...string) []desired.SourceFile {
	var out []desired.SourceFile
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, desired.SourceFile{Path: kv[i], Data: []byte(hdr + kv[i+1])})
	}
	return out
}

var (
	globalUsually = "kind: Global\nmetadata: {fleet: retail}\nlabels: {blueprint.io/approval: usually}\nlocks: ['os.sysctls[net.ipv4.ip_forward]']\nos: {sysctls: {net.ipv4.ip_forward: {value: \"1\"}}}\n"
	globalNever   = strings.Replace(globalUsually, "usually", "never", 1)
	siteOK        = "kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {packages: {vim: {}}}\n"
	ana           = Author{Name: "ana", TokenID: "tok-ana"}
	targets       = fakeTargets{{Site: "s1"}, {Site: "s1", Cluster: "c1"}, {Site: "s2", SiteLabels: map[string]string{"region": "eu"}}}
)

func newService() (*Service, *fakeRepo, *events) {
	repo, ev := newFakeRepo(), &events{}
	return &Service{Repo: repo, Targets: targets, Events: ev}, repo, ev
}

func TestCreateAndRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, repo, ev := newService()

	res, err := s.Create(ctx, Write{Fleet: "retail", Files: files("global.yaml", globalUsually, "sites/s1.yaml", siteOK), Message: "first", Author: ana})
	if err != nil {
		t.Fatal(err)
	}
	m := res.Revision
	if m.ID != 1 || m.Parent != 0 || m.Files != 2 || m.Source.Kind != "api" || !strings.HasPrefix(m.Digest, "sha256:") || m.TreeDigest == m.Digest {
		t.Fatalf("meta = %+v", m)
	}
	if len(res.Changes) != 2 || res.Changes[0].Op != desired.OpAdd {
		t.Errorf("changes = %+v", res.Changes)
	}
	if !cmp.Equal(ev.got, []HeadChanged{{Fleet: "retail", Revision: 1, Digest: m.Digest}}) {
		t.Errorf("events = %+v", ev.got)
	}

	// A comment-only change is a new revision with the same digest.
	res2, err := s.Create(ctx, Write{Fleet: "retail", Parent: 1, Files: files("global.yaml", "# why\n"+globalUsually, "sites/s1.yaml", siteOK), Message: "comment", Author: ana})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Revision.Digest != m.Digest || res2.Revision.TreeDigest == m.TreeDigest || len(res2.Changes) != 0 {
		t.Errorf("comment-only revision = %+v, %d changes", res2.Revision, len(res2.Changes))
	}

	head, err := s.Head(ctx, "retail")
	if err != nil || head.ID != 2 || head.Set == nil || len(head.Set.Docs) != 2 {
		t.Fatalf("Head = %+v, %v", head, err)
	}
	// Read back from the repository (not the cache): explain keeps files.
	s2 := &Service{Repo: repo}
	got, err := s2.Get(ctx, "retail", 1)
	if err != nil || got.Set.Docs[0].Source == nil || got.Set.Docs[0].Source.File != "global.yaml" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if _, err = s2.Get(ctx, "other", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("another fleet's revision: %v", err)
	}
	if _, err = s2.Head(ctx, "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no head: %v", err)
	}
}

func TestCreateRefuses(t *testing.T) {
	t.Parallel()
	ok := files("global.yaml", globalUsually)
	tests := []struct {
		name   string
		w      Write
		want   error
		inProb string // a problem's text contains this
	}{
		{"no message", Write{Files: ok, Author: ana}, ErrInvalid, "needs a message"},
		{"long message", Write{Files: ok, Author: ana, Message: strings.Repeat("x", MaxMessage+1)}, ErrInvalid, "at most 4096"},
		{"no author", Write{Files: ok, Message: "m"}, ErrInvalid, "no author"},
		{"no files", Write{Author: ana, Message: "m"}, ErrInvalid, "no files"},
		{"bad path", Write{Files: files("../etc.yaml", globalUsually), Author: ana, Message: "m"}, ErrInvalid, "../etc.yaml: want a relative path"},
		{"hidden path", Write{Files: files(".git/x.yaml", globalUsually), Author: ana, Message: "m"}, ErrInvalid, "want a relative path"},
		{"not yaml", Write{Files: files("global.json", globalUsually), Author: ana, Message: "m"}, ErrInvalid, "want a relative path"},
		{"control characters", Write{Files: files("a\nb.yaml", globalUsually), Author: ana, Message: "m"}, ErrInvalid, `"a\nb.yaml"`},
		{"twice", Write{Files: files("a.yaml", globalUsually, "a.yaml", siteOK), Author: ana, Message: "m"}, ErrInvalid, "the same path twice"},
		{"not utf-8", Write{Files: []desired.SourceFile{{Path: "a.yaml", Data: []byte{0xff}}}, Author: ana, Message: "m"}, ErrInvalid, "not UTF-8"},
		{"parse error with position", Write{Files: files("global.yaml", globalUsually, "sites/s1.yaml", "kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {nope: 1}\n"), Author: ana, Message: "m"}, ErrInvalid, "sites/s1.yaml:4:"},
		{"other fleet", Write{Files: files("global.yaml", strings.Replace(globalUsually, "retail", "lab", 1)), Author: ana, Message: "m"}, ErrInvalid, `for fleet "lab", not "retail"`},
		{"no documents", Write{Files: []desired.SourceFile{{Path: "a.yaml", Data: []byte("# nothing\n")}}, Author: ana, Message: "m"}, ErrInvalid, "no desired-state documents"},
		{"lock violated at render", Write{Files: files("global.yaml", globalUsually, "sites/s1.yaml", "kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {sysctls: {net.ipv4.ip_forward: {value: \"0\"}}}\n"), Author: ana, Message: "m"}, ErrInvalid, "sites/s1.yaml:4:"},
		{"group conflict at render", Write{Files: files("global.yaml", globalUsually,
			"groups/a.yaml", "kind: Group\nmetadata: {fleet: retail, name: a}\nselector: {matchLabels: {region: eu}}\nos: {packages: {vim: {version: \"1\"}}}\n",
			"groups/b.yaml", "kind: Group\nmetadata: {fleet: retail, name: b}\nselector: {matchLabels: {region: eu}}\nos: {packages: {vim: {version: \"2\"}}}\n"), Author: ana, Message: "m"}, ErrInvalid, "groups/"},
		{"never without admin", Write{Files: files("global.yaml", globalNever), Author: ana, Message: "m"}, ErrNeedsAdmin, ""},
		{"unknown parent", Write{Parent: 9, Files: ok, Author: ana, Message: "m"}, ErrConflict, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, repo, ev := newService()
			tt.w.Fleet = "retail"
			_, err := s.Create(context.Background(), tt.w)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tt.inProb != "" && !strings.Contains(err.Error(), tt.inProb) {
				t.Errorf("err = %v, want it to mention %q", err, tt.inProb)
			}
			if len(repo.revs) != 0 || len(ev.got) != 0 {
				t.Errorf("stored %d revisions, announced %d", len(repo.revs), len(ev.got))
			}
		})
	}
}

func TestRenderProblemsShownOnce(t *testing.T) {
	t.Parallel()
	s, _, _ := newService()
	_, err := s.Create(context.Background(), Write{Fleet: "retail", Message: "m", Author: ana, Files: files("global.yaml", globalUsually,
		"sites/s1.yaml", "kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {sysctls: {net.ipv4.ip_forward: {value: \"0\"}}}\n")})
	var pe *ProblemsError
	if !errors.As(err, &pe) || len(pe.Problems) != 1 {
		t.Fatalf("err = %v; want one problem although two targets render s1", err)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	s := &Service{Repo: newFakeRepo(), Limits: Limits{FileBytes: 200, TotalBytes: 300, Files: 2}}
	big := strings.Repeat("# padding\n", 30)
	for name, fs := range map[string][]desired.SourceFile{
		"larger than 200 bytes": files("global.yaml", globalUsually+big),
		"bytes in all":          files("global.yaml", globalUsually, "sites/s1.yaml", siteOK+big[:120]),
		"at most 2":             files("a.yaml", "", "b.yaml", "", "c.yaml", ""),
	} {
		_, err := s.Create(context.Background(), Write{Fleet: "retail", Message: "m", Author: ana, Files: fs})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestCompareAndSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, _ := newService()
	first := Write{Fleet: "retail", Files: files("global.yaml", globalUsually), Message: "m", Author: ana}
	if _, err := s.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	// Starting again from nothing, or from a stale parent, is a conflict.
	again := first
	again.Files = files("global.yaml", globalUsually, "sites/s1.yaml", siteOK)
	_, err := s.Create(ctx, again)
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Head != 1 || !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want a conflict at head 1", err)
	}
	again.Parent = 1
	if _, err = s.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
	stale := again
	stale.Files = files("global.yaml", globalUsually)
	if _, err = s.Create(ctx, stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale parent: %v", err)
	}
	// The same files as the parent: nothing to do.
	same := again
	same.Parent = 2
	if _, err = s.Create(ctx, same); !errors.Is(err, ErrNoChange) {
		t.Fatalf("same files: %v", err)
	}
}

func TestNeverRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, repo, ev := newService()
	base := Write{Fleet: "retail", Files: files("global.yaml", globalUsually), Message: "m", Author: ana}
	if _, err := s.Create(ctx, base); err != nil {
		t.Fatal(err)
	}
	never := Write{Fleet: "retail", Parent: 1, Files: files("global.yaml", globalNever), Message: "lab", Author: ana}

	_, err := s.Create(ctx, never)
	var na *NeedsAdminError
	if !errors.As(err, &na) || !cmp.Equal(na.Scopes, []string{"Global"}) {
		t.Fatalf("operator: %v", err)
	}

	// A dry run says so without storing anything.
	dry := never
	dry.DryRun, dry.HoldForAdmin = true, true
	res, err := s.Create(ctx, dry)
	if err != nil || !res.DryRun || !res.Pending || len(repo.revs) != 1 {
		t.Fatalf("dry run = %+v, %v; %d stored", res, err, len(repo.revs))
	}

	// Held for an admin: stored, not head, not announced.
	held := never
	held.HoldForAdmin, held.Author, held.Source, held.Action = true, GitImportAuthor, Source{Kind: "git", GitCommit: "abc"}, ActionImport
	res, err = s.Create(ctx, held)
	if err != nil || !res.Pending || !res.Revision.NeededAdmin || res.Revision.Source.GitCommit != "abc" {
		t.Fatalf("held = %+v, %v", res, err)
	}
	if h, _ := s.Head(ctx, "retail"); h.ID != 1 || len(ev.got) != 1 {
		t.Fatalf("head %d, %d events after holding", h.ID, len(ev.got))
	}
	ps, _ := repo.Pending(ctx, "retail", false)
	if len(ps) != 1 || !strings.Contains(ps[0].Reason, "Global") {
		t.Fatalf("pending = %+v", ps)
	}
	// An admin applies it: it becomes head and is announced.
	m, err := s.Decide(ctx, "retail", res.Revision.ID, Decision{Action: ActionApplyPending, By: Author{Name: "root"}})
	if err != nil || m.ID != 2 {
		t.Fatalf("apply: %+v %v", m, err)
	}
	if h, _ := s.Head(ctx, "retail"); h.ID != 2 || len(ev.got) != 2 || ev.got[1].Revision != 2 {
		t.Fatalf("head %d, events %+v", h.ID, ev.got)
	}
	if _, err = s.Decide(ctx, "retail", 2, Decision{Action: ActionRejectPending}); !errors.Is(err, ErrNotPending) {
		t.Errorf("deciding twice: %v", err)
	}

	// An admin's own write passes, and is marked.
	admin := Write{Fleet: "retail", Parent: 2, Files: files("global.yaml", globalUsually), Message: "back", Author: ana}
	if _, err = s.Create(ctx, admin); err != nil {
		t.Fatalf("relaxing never needs no admin: %v", err)
	}
	admin = Write{Fleet: "retail", Parent: 3, Files: files("global.yaml", globalNever), Message: "lab", Author: ana, Admin: true}
	res, err = s.Create(ctx, admin)
	if err != nil || res.Pending || !res.Revision.NeededAdmin {
		t.Fatalf("admin = %+v, %v", res, err)
	}
	if !slices.Equal(repo.audit, []string{ActionPush, ActionImport, ActionApplyPending, ActionPush, ActionPush}) {
		t.Errorf("audit = %q", repo.audit)
	}
}

func TestRevertAndDiff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, repo, _ := newService()
	if _, err := s.Create(ctx, Write{Fleet: "retail", Files: files("global.yaml", globalUsually), Message: "one", Author: ana}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, Write{Fleet: "retail", Parent: 1, Files: files("global.yaml", globalUsually, "sites/s1.yaml", siteOK), Message: "two", Author: ana}); err != nil {
		t.Fatal(err)
	}
	changes, err := s.Diff(ctx, "retail", 1, 2)
	if err != nil || len(changes) != 1 || changes[0].Scope != "Site s1" || changes[0].Op != desired.OpAdd {
		t.Fatalf("Diff = %+v, %v", changes, err)
	}
	if log, _ := s.Log(ctx, "retail", 0, 10); len(log) != 2 || log[0].ID != 2 {
		t.Errorf("Log = %+v", log)
	}
	if fs, fErr := s.Files(ctx, "retail", 2); fErr != nil || len(fs) != 2 {
		t.Errorf("Files = %v, %v", fs, fErr)
	}
	if _, err = s.Files(ctx, "lab", 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("another fleet's files: %v", err)
	}
	if err = s.Note(ctx, AuditEntry{Fleet: "retail", Action: ActionResolveGit, To: 2}); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.Audit(ctx, "retail", 0, 10); len(a) != 3 || a[0].Action != ActionResolveGit {
		t.Errorf("Audit = %+v", a)
	}
	if p, pErr := s.Pending(ctx, "retail", true); pErr != nil || len(p) != 0 {
		t.Errorf("Pending = %+v, %v", p, pErr)
	}
	if all, _ := s.Diff(ctx, "retail", 0, 2); len(all) != 2 {
		t.Errorf("Diff from nothing = %+v", all)
	}
	if _, err = s.Diff(ctx, "retail", 7, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("Diff from unknown: %v", err)
	}

	res, err := s.Revert(ctx, Write{Fleet: "retail", Parent: 2, Message: "undo", Author: ana}, 1)
	if err != nil || res.Revision.Parent != 2 || res.Revision.TreeDigest != repo.revs[0].TreeDigest || repo.revs[2].Action != ActionRevert {
		t.Fatalf("Revert = %+v, %v", res, err)
	}
	if _, err = s.Revert(ctx, Write{Fleet: "retail", Parent: 3, Message: "undo", Author: ana}, 9); !errors.Is(err, ErrNotFound) {
		t.Errorf("revert to unknown: %v", err)
	}
}

func TestUnreadableRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newFakeRepo()
	// A revision stored by an older hub whose format no longer parses.
	if _, err := repo.Create(ctx, Record{Meta: Meta{Fleet: "retail", Author: ana, Message: "old"}, Files: []desired.SourceFile{{Path: "a.yaml", Data: []byte("apiVersion: desired.blueprint.dev/v0\nkind: Global\n")}}}); err != nil {
		t.Fatal(err)
	}
	s := &Service{Repo: repo, Targets: targets}
	r, err := s.Get(ctx, "retail", 1)
	if !errors.Is(err, ErrUnreadable) || r.ID != 1 {
		t.Fatalf("Get = %+v, %v", r, err)
	}
	// Building on it compares with nothing: any never needs an admin.
	if _, err = s.Create(ctx, Write{Fleet: "retail", Parent: 1, Files: files("global.yaml", globalNever), Message: "m", Author: ana}); !errors.Is(err, ErrNeedsAdmin) {
		t.Fatalf("on an unreadable parent: %v", err)
	}
	if _, err = s.Create(ctx, Write{Fleet: "retail", Parent: 1, Files: files("global.yaml", globalUsually), Message: "m", Author: ana}); err != nil {
		t.Fatalf("replacing it: %v", err)
	}
}

func TestRepoErrorsPassThrough(t *testing.T) {
	t.Parallel()
	s, repo, ev := newService()
	repo.fail = errors.New("db down")
	_, err := s.Create(context.Background(), Write{Fleet: "retail", Files: files("global.yaml", globalUsually), Message: "m", Author: ana})
	if err == nil || !strings.Contains(err.Error(), "db down") || len(ev.got) != 0 {
		t.Fatalf("err = %v, events %d", err, len(ev.got))
	}
}
