package gitsync

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/desiredstore/desiredtest"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// memStates is an in-memory States and Locker.
type memStates struct {
	mu     sync.Mutex
	states map[string]desiredstore.GitSync
	locked map[string]bool
}

func newMemStates() *memStates {
	return &memStates{states: map[string]desiredstore.GitSync{}, locked: map[string]bool{}}
}

func (m *memStates) Get(_ context.Context, fleet string) (desiredstore.GitSync, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[fleet]
	if !ok {
		st = desiredstore.GitSync{Fleet: fleet, State: desiredstore.SyncOK}
	}
	return st, nil
}

func (m *memStates) Put(_ context.Context, st desiredstore.GitSync) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[st.Fleet] = st
	return nil
}

func (m *memStates) Lock(_ context.Context, fleet string) (func(), bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked[fleet] {
		return nil, false, nil
	}
	m.locked[fleet] = true
	return func() { m.mu.Lock(); defer m.mu.Unlock(); delete(m.locked, fleet) }, true, nil
}

const hdr = "apiVersion: desired.blueprint.dev/v1alpha1\n"

func global(swappiness string) string {
	return hdr + "kind: Global\nmetadata: {fleet: retail}\nos: {sysctls: {vm.swappiness: {value: \"" + swappiness + "\"}}}\n"
}

// fixture is a fleet with a desired-state service, a bare repository and
// a syncer between them.
type fixture struct {
	t       *testing.T
	svc     *desiredstore.Service
	bare    *git.Repository
	url     string
	states  *memStates
	syncer  *Syncer
	metrics *Metrics
}

func newFixture(t *testing.T, direction string) *fixture {
	t.Helper()
	url, bare := bareRepo(t)
	f := &fixture{
		t: t, svc: &desiredstore.Service{Repo: &desiredtest.Repo{}}, bare: bare, url: url, states: newMemStates(),
		metrics: NewMetrics(prometheus.NewRegistry()),
	}
	f.syncer = f.newSyncer(direction)
	return f
}

func (f *fixture) newSyncer(direction string) *Syncer {
	cfg := FleetConfig{Fleet: "retail", URL: f.url, Branch: "main", Path: "fleets/retail", Direction: direction, Committer: Person{Name: "Blueprint", Email: "bp@hub"}}
	g, err := NewGoGit(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	return &Syncer{Cfg: cfg, Remote: g, Revisions: f.svc, States: f.states, Metrics: f.metrics}
}

// push creates a revision as a person with the API would.
func (f *fixture) push(swappiness string) desiredstore.Meta {
	f.t.Helper()
	parent := desiredstore.ID(0)
	if h, err := f.svc.Head(context.Background(), "retail"); err == nil {
		parent = h.ID
	}
	res, err := f.svc.Create(context.Background(), desiredstore.Write{
		Fleet: "retail", Parent: parent, Message: "swappiness " + swappiness,
		Author: desiredstore.Author{Name: "ana"}, Files: []desired.SourceFile{{Path: "global.yaml", Data: []byte(global(swappiness))}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return res.Revision
}

func (f *fixture) tick() desiredstore.GitSync {
	f.t.Helper()
	_ = f.syncer.Tick(context.Background())
	st, _ := f.states.Get(context.Background(), "retail")
	return st
}

func (f *fixture) branch() *gitCommit {
	f.t.Helper()
	// Open the repository afresh: a handle opened earlier doesn't see
	// packs pushed since.
	repo, err := git.PlainOpen(strings.TrimPrefix(f.url, "file://"))
	if err != nil {
		f.t.Fatal(err)
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
	if err != nil {
		return nil
	}
	c, err := repo.CommitObject(ref.Hash())
	if err != nil {
		f.t.Fatal(err)
	}
	return &gitCommit{sha: c.Hash.String(), msg: c.Message, author: c.Author.Name, committer: c.Committer.Name, parents: len(c.ParentHashes)}
}

type gitCommit struct {
	sha, msg, author, committer string
	parents                     int
}

func TestExportEachRevision(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Export)
	if st := f.tick(); st.State != desiredstore.SyncOK || st.LastCommit != "" || f.branch() != nil {
		t.Fatalf("nothing to sync: %+v", st)
	}
	r1 := f.push("10")
	st := f.tick()
	c := f.branch()
	if st.State != desiredstore.SyncOK || st.LastRevision != r1.ID || st.LastCommit != c.sha || c.author != "ana" || c.committer != "Blueprint" ||
		!strings.HasPrefix(c.msg, "swappiness 10\n\nBlueprint-Fleet: retail\nBlueprint-Revision: 1\n") || !strings.Contains(c.msg, "Blueprint-Tree: "+r1.TreeDigest) {
		t.Fatalf("first export: %+v %+v", st, c)
	}
	if again := f.tick(); again.LastCommit != c.sha || f.branch().sha != c.sha {
		t.Fatal("a second tick changed something")
	}
	f.push("20")
	r3 := f.push("30")
	st = f.tick()
	c3 := f.branch()
	if st.LastRevision != r3.ID || c3.sha != st.LastCommit || !strings.Contains(c3.msg, "Blueprint-Revision: 3\nBlueprint-Parent: 2\n") {
		t.Fatalf("after two more: %+v %+v", st, c3)
	}
	commits, _ := f.syncer.Remote.FirstParents(context.Background(), c3.sha, "", 10)
	if len(commits) != 3 || commits[1].Trailer("Blueprint-Revision") != "2" {
		t.Errorf("one commit per revision: %d", len(commits))
	}
	if got := testutil.ToFloat64(f.metrics.exports.WithLabelValues("retail")); got != 3 {
		t.Errorf("exports metric %v", got)
	}
	if got := testutil.ToFloat64(f.metrics.state.WithLabelValues("retail", "ok")); got != 1 {
		t.Errorf("state metric %v", got)
	}
}

func TestOwnCommitsAreNotChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Export)
	f.push("10")
	first := f.tick()
	f.push("20")
	second := f.tick()
	// A crash after pushing but before saving the state: the next tick
	// recognises the tip as its own export, not a change in Git.
	if err := f.states.Put(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	st := f.tick()
	if st.State != desiredstore.SyncOK || st.LastCommit != second.LastCommit || st.LastRevision != second.LastRevision {
		t.Fatalf("after the crash: %+v, want %+v", st, second)
	}
	// Another replica, starting with the shared state, changes nothing.
	f.syncer = f.newSyncer(Export)
	if st = f.tick(); st.State != desiredstore.SyncOK || f.branch().sha != second.LastCommit {
		t.Fatalf("another replica: %+v", st)
	}
}

func TestExportOnlyBranchChangedOutside(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Export)
	r1 := f.push("10")
	synced := f.tick()

	// Someone commits to the branch with a forged trailer naming r1.
	forged := humanCommit(t, f.bare, "edit\n\nBlueprint-Fleet: retail\nBlueprint-Revision: 1\nBlueprint-Tree: "+r1.TreeDigest+"\n",
		map[string]entry{"fleets/retail/global.yaml": {data: global("99")}})
	st := f.tick()
	if st.State != desiredstore.SyncConflict || st.LastCommit != synced.LastCommit || !strings.Contains(st.Detail.Message, "changed outside Blueprint") || st.Detail.GitTip != forged {
		t.Fatalf("forged trailer: %+v", st)
	}
	// It stays stopped: a new revision is not exported over the change.
	f.push("20")
	if st = f.tick(); st.State != desiredstore.SyncConflict || f.branch().sha != forged {
		t.Fatalf("still stopped: %+v", st)
	}
	if testutil.ToFloat64(f.metrics.state.WithLabelValues("retail", "conflict")) != 1 {
		t.Error("conflict metric")
	}
	// When Git is made to hold the head's files, sync carries on.
	humanCommit(t, f.bare, "match", map[string]entry{"fleets/retail/global.yaml": {data: global("20")}})
	if st = f.tick(); st.State != desiredstore.SyncOK || st.LastRevision != 2 {
		t.Fatalf("matching again: %+v", st)
	}
}

func TestFirstSyncWithExistingBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Export)
	f.push("10")
	// The branch already holds the same files: adopt it.
	same := humanCommit(t, f.bare, "seed", map[string]entry{"fleets/retail/global.yaml": {data: global("10")}})
	if st := f.tick(); st.State != desiredstore.SyncOK || st.LastCommit != same || st.LastRevision != 1 {
		t.Fatalf("same files: %+v", st)
	}

	g := newFixture(t, Export)
	g.push("10")
	humanCommit(t, g.bare, "seed", map[string]entry{"fleets/retail/global.yaml": {data: global("11")}})
	if st := g.tick(); st.State != desiredstore.SyncConflict {
		t.Fatalf("different files: %+v", st)
	}
}

func TestUnreachableRemote(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Export)
	f.push("10")
	good := f.syncer.Remote
	bad, err := NewGoGit(FleetConfig{Fleet: "retail", URL: "file:///nonexistent/repo.git", Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f.syncer.Remote = bad
	st := f.tick()
	if st.State != desiredstore.SyncError || st.Detail.Error == "" || st.LastRevision != 0 {
		t.Fatalf("unreachable: %+v", st)
	}
	if testutil.ToFloat64(f.metrics.errors.WithLabelValues("retail")) != 1 {
		t.Error("errors metric")
	}
	f.syncer.Remote = good
	if st = f.tick(); st.State != desiredstore.SyncOK || st.Detail.Error != "" || st.LastRevision != 1 {
		t.Fatalf("recovered: %+v", st)
	}
}

func TestRunner(t *testing.T) {
	t.Parallel()
	f := newFixture(t, Export)
	f.syncer.Cfg.Interval = time.Hour
	r := NewRunner(f.states, nil, f.syncer)
	if r.Syncer("retail") != f.syncer || r.Syncer("lab") != nil || r.Wake("lab") {
		t.Fatal("fleets")
	}
	f.push("10")
	// Another replica holds the lock: nothing happens.
	unlock, _, _ := f.states.Lock(context.Background(), "retail")
	r.Once(context.Background(), "retail")
	if f.branch() != nil {
		t.Fatal("synced without the lock")
	}
	unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	waitFor(t, func() bool { return f.branch() != nil }) // the first sync runs at once
	f.push("20")
	r.Wake("retail")
	r.Wake("retail") // coalesced
	waitFor(t, func() bool { b := f.branch(); return b != nil && strings.Contains(b.msg, "Blueprint-Revision: 2") })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
