//go:build integration

package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return migratedRegistrations(t).Pool
}

const desiredHdr = "apiVersion: desired.blueprint.dev/v1alpha1\n"

func desiredFiles(kv ...string) []desired.SourceFile {
	var out []desired.SourceFile
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, desired.SourceFile{Path: kv[i], Data: []byte(desiredHdr + kv[i+1])})
	}
	return out
}

// record builds a stored revision for fleet on parent, the way the
// Service would.
func record(fleet string, parent desiredstore.ID, files []desired.SourceFile) desiredstore.Record {
	return desiredstore.Record{
		Meta: desiredstore.Meta{
			Fleet: fleet, Parent: parent, Author: desiredstore.Author{Name: "ana", TokenID: "tok-1"}, Message: "m",
			Digest: "sha256:d", TreeDigest: desiredstore.TreeDigest(files), Bytes: 1, Source: desiredstore.Source{Kind: "api"},
		},
		Files: files, Action: desiredstore.ActionPush,
	}
}

var (
	globalDoc = "kind: Global\nmetadata: {fleet: retail}\n"
	siteDoc   = "kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {packages: {vim: {}}}\n"
)

func TestDesiredRevisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := migratedPool(t)
	s := &DesiredRevisions{Pool: pool}

	if _, err := s.Head(ctx, "retail"); !errors.Is(err, desiredstore.ErrNotFound) {
		t.Fatalf("no head yet: %v", err)
	}
	first := desiredFiles("sites/s1.yaml", siteDoc, "global.yaml", globalDoc)
	m1, err := s.Create(ctx, record("retail", 0, first))
	if err != nil {
		t.Fatal(err)
	}
	if m1.ID == 0 || m1.Created.IsZero() || m1.Files != 2 {
		t.Fatalf("created %+v", m1)
	}
	// The second revision shares the unchanged file's blob.
	second := desiredFiles("global.yaml", globalDoc, "sites/s1.yaml", siteDoc, "sites/s2.yaml", strings.Replace(siteDoc, "s1", "s2", 1))
	m2, err := s.Create(ctx, record("retail", m1.ID, second))
	if err != nil {
		t.Fatal(err)
	}
	var blobs int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM desired_blobs`).Scan(&blobs); err != nil || blobs != 3 {
		t.Errorf("%d blobs (%v), want 3", blobs, err)
	}

	if fleets, ferr := s.HeadFleets(ctx); ferr != nil || !cmp.Equal(fleets, []string{"retail"}) {
		t.Errorf("fleets with a head = %v, %v", fleets, ferr)
	}
	head, err := s.Head(ctx, "retail")
	if err != nil || head.ID != m2.ID || head.Parent != m1.ID || head.Author.TokenID != "tok-1" || head.Source.Kind != "api" {
		t.Fatalf("head = %+v, %v", head, err)
	}
	got, err := s.Files(ctx, "retail", m1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]desired.SourceFile{first[1], first[0]}, got); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
	if _, err = s.Files(ctx, "other", m1.ID); !errors.Is(err, desiredstore.ErrNotFound) {
		t.Errorf("another fleet's files: %v", err)
	}
	if _, err = s.Meta(ctx, "other", m1.ID); !errors.Is(err, desiredstore.ErrNotFound) {
		t.Errorf("another fleet's revision: %v", err)
	}

	log, err := s.Log(ctx, "retail", 0, 10)
	if err != nil || len(log) != 2 || log[0].ID != m2.ID {
		t.Fatalf("log = %+v, %v", log, err)
	}
	if older, _ := s.Log(ctx, "retail", m2.ID, 10); len(older) != 1 || older[0].ID != m1.ID {
		t.Errorf("log before %d = %+v", m2.ID, older)
	}

	if err = s.Note(ctx, desiredstore.AuditEntry{Fleet: "retail", Action: desiredstore.ActionResolveGit, From: m2.ID, To: m2.ID, ChangedBy: "root"}); err != nil {
		t.Fatal(err)
	}
	trail, err := s.Audit(ctx, "retail", 0, 10)
	if err == nil && (len(trail) != 3 || trail[0].Action != "resolve-git" || trail[0].ChangedBy != "root") {
		t.Fatalf("note = %+v", trail)
	}
	trail = trail[1:]
	if err != nil || len(trail) != 2 || trail[0].To != m2.ID || trail[0].From != m1.ID || trail[1].From != 0 || trail[0].TokenID != "tok-1" {
		t.Fatalf("audit = %+v, %v", trail, err)
	}
}

func TestDesiredCompareAndSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &DesiredRevisions{Pool: migratedPool(t)}

	race := func(parent desiredstore.ID) (wins []desiredstore.Meta, conflicts int) {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				files := desiredFiles("global.yaml", globalDoc+strings.Repeat("#\n", i))
				m, err := s.Create(ctx, record("retail", parent, files))
				mu.Lock()
				defer mu.Unlock()
				var ce *desiredstore.ConflictError
				switch {
				case err == nil:
					wins = append(wins, m)
				case errors.As(err, &ce):
					conflicts++
				default:
					t.Errorf("Create: %v", err)
				}
			}()
		}
		wg.Wait()
		return wins, conflicts
	}

	wins, conflicts := race(0)
	if len(wins) != 1 || conflicts != 7 {
		t.Fatalf("first revision: %d won, %d conflicts", len(wins), conflicts)
	}
	first := wins[0].ID
	wins, conflicts = race(first)
	if len(wins) != 1 || conflicts != 7 || wins[0].Parent != first {
		t.Fatalf("second revision: %d won, %d conflicts", len(wins), conflicts)
	}
	_, err := s.Create(ctx, record("retail", first, desiredFiles("global.yaml", globalDoc)))
	var ce *desiredstore.ConflictError
	if !errors.As(err, &ce) || ce.Head != wins[0].ID {
		t.Fatalf("stale parent: %v", err)
	}
	// Losers left nothing behind.
	if log, _ := s.Log(ctx, "retail", 0, 100); len(log) != 2 {
		t.Errorf("log has %d revisions, want 2", len(log))
	}
	if trail, _ := s.Audit(ctx, "retail", 0, 100); len(trail) != 2 {
		t.Errorf("audit has %d rows, want 2", len(trail))
	}
}

func TestDesiredAppendOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := migratedPool(t)
	s := &DesiredRevisions{Pool: pool}
	m, err := s.Create(ctx, record("retail", 0, desiredFiles("global.yaml", globalDoc)))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE desired_revisions SET message = 'x'`,
		`DELETE FROM desired_revisions`,
		`UPDATE desired_revision_files SET path = 'x.yaml'`,
		`DELETE FROM desired_revision_files`,
		`UPDATE desired_blobs SET content = 'x'`,
		`DELETE FROM desired_blobs`,
		`UPDATE desired_head_changes SET changed_by = 'mallory'`,
		`DELETE FROM desired_head_changes`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: %v", q, err)
		}
	}
	// A parent must be an earlier revision of the same fleet.
	other := record("lab", m.ID, desiredFiles("global.yaml", strings.Replace(globalDoc, "retail", "lab", 1)))
	other.Pending = true
	other.PendingReason = "r"
	if _, err := s.Create(ctx, other); err == nil {
		t.Error("a revision of another fleet was accepted as a parent")
	}
}

func TestDesiredPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &DesiredRevisions{Pool: migratedPool(t)}
	m1, err := s.Create(ctx, record("retail", 0, desiredFiles("global.yaml", globalDoc)))
	if err != nil {
		t.Fatal(err)
	}
	hold := func(body string) desiredstore.Meta {
		t.Helper()
		r := record("retail", m1.ID, desiredFiles("global.yaml", globalDoc+body))
		r.Pending, r.PendingReason, r.NeededAdmin = true, "needs an admin", true
		r.Author, r.Source = desiredstore.GitImportAuthor, desiredstore.Source{Kind: "git", GitCommit: "abc123"}
		m, createErr := s.Create(ctx, r)
		if createErr != nil {
			t.Fatal(createErr)
		}
		return m
	}
	p1 := hold("# one\n")
	if h, _ := s.Head(ctx, "retail"); h.ID != m1.ID {
		t.Fatalf("holding moved the head to %d", h.ID)
	}
	open, err := s.Pending(ctx, "retail", false)
	if err != nil || len(open) != 1 || open[0].ID != p1.ID || open[0].State != desiredstore.PendingOpen ||
		open[0].Source.GitCommit != "abc123" || !open[0].Author.Service || open[0].Reason != "needs an admin" {
		t.Fatalf("pending = %+v, %v", open, err)
	}
	if log, _ := s.Log(ctx, "retail", 0, 10); len(log) != 1 {
		t.Errorf("the log shows a pending revision: %+v", log)
	}

	admin := desiredstore.Decision{Action: desiredstore.ActionApplyPending, By: desiredstore.Author{Name: "root", TokenID: "tok-root"}}
	if _, err = s.Decide(ctx, "other", p1.ID, admin); !errors.Is(err, desiredstore.ErrNotPending) {
		t.Errorf("another fleet: %v", err)
	}
	if _, err = s.Decide(ctx, "retail", p1.ID, desiredstore.Decision{Action: "bogus"}); err == nil {
		t.Error("an unknown decision was accepted")
	}
	m, err := s.Decide(ctx, "retail", p1.ID, admin)
	if err != nil || m.ID != p1.ID {
		t.Fatalf("apply = %+v, %v", m, err)
	}
	if h, _ := s.Head(ctx, "retail"); h.ID != p1.ID {
		t.Fatalf("head %d after applying %d", h.ID, p1.ID)
	}
	if log, _ := s.Log(ctx, "retail", 0, 10); len(log) != 2 || log[0].ID != p1.ID {
		t.Errorf("log after applying = %+v", log)
	}
	if _, err = s.Decide(ctx, "retail", p1.ID, admin); !errors.Is(err, desiredstore.ErrNotPending) {
		t.Errorf("applying twice: %v", err)
	}

	// p2 was held on m1, which is no longer head: applying it conflicts.
	p2 := hold("# two\n")
	_, err = s.Decide(ctx, "retail", p2.ID, admin)
	var ce *desiredstore.ConflictError
	if !errors.As(err, &ce) || ce.Head != p1.ID {
		t.Fatalf("stale pending: %v", err)
	}
	if _, err = s.Decide(ctx, "retail", p2.ID, desiredstore.Decision{Action: desiredstore.ActionSupersede, By: desiredstore.GitImportAuthor}); err != nil {
		t.Fatal(err)
	}
	p3 := hold("# three\n")
	if _, err = s.Decide(ctx, "retail", p3.ID, desiredstore.Decision{Action: desiredstore.ActionRejectPending, By: admin.By}); err != nil {
		t.Fatal(err)
	}
	all, _ := s.Pending(ctx, "retail", true)
	var states []string
	for _, p := range all {
		states = append(states, p.State)
	}
	if !cmp.Equal(states, []string{"rejected", "superseded", "applied"}) || all[0].DecidedBy != "root" || all[0].DecidedAt == nil {
		t.Errorf("states %q, first %+v", states, all[0])
	}
	trail, _ := s.Audit(ctx, "retail", 0, 20)
	var actions []string
	for _, c := range trail {
		actions = append(actions, c.Action)
	}
	want := []string{"reject-pending", "hold-pending", "supersede-pending", "hold-pending", "apply-pending", "hold-pending", "push"}
	if !cmp.Equal(actions, want) {
		t.Errorf("audit %q, want %q", actions, want)
	}
}

func TestDesiredTargets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := migratedPool(t)
	for _, q := range []string{
		`INSERT INTO fleets (id) VALUES ('retail'), ('lab')`,
		`INSERT INTO sites (fleet_id, id, labels) VALUES ('retail', 'b', '{"region": "eu"}'), ('retail', 'a', '{}'), ('lab', 'x', '{}')`,
		`INSERT INTO clusters (fleet_id, site_id, id) VALUES ('retail', 'b', 'edge-2'), ('retail', 'b', 'edge-1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&DesiredTargets{Pool: pool}).Targets(ctx, "retail")
	if err != nil {
		t.Fatal(err)
	}
	eu := map[string]string{"region": "eu"}
	want := []desired.Target{
		{Site: "a", SiteLabels: map[string]string{}},
		{Site: "b", SiteLabels: eu},
		{Site: "b", Cluster: "edge-1", SiteLabels: eu},
		{Site: "b", Cluster: "edge-2", SiteLabels: eu},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("targets (-want +got):\n%s", diff)
	}
}

// TestDesiredServiceOnPostgres runs the service against the real
// repository: validation against the inventory, the head and reading back.
func TestDesiredServiceOnPostgres(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := migratedPool(t)
	if _, err := pool.Exec(ctx, `INSERT INTO fleets (id) VALUES ('retail'); INSERT INTO sites (fleet_id, id) VALUES ('retail', 's1')`); err != nil {
		t.Fatal(err)
	}
	svc := &desiredstore.Service{Repo: &DesiredRevisions{Pool: pool}, Targets: &DesiredTargets{Pool: pool}}
	author := desiredstore.Author{Name: "ana"}
	res, err := svc.Create(ctx, desiredstore.Write{Fleet: "retail", Files: desiredFiles("global.yaml", globalDoc, "sites/s1.yaml", siteDoc), Message: "first", Author: author})
	if err != nil {
		t.Fatal(err)
	}
	fresh := &desiredstore.Service{Repo: &DesiredRevisions{Pool: pool}}
	head, err := fresh.Head(ctx, "retail")
	if err != nil || head.ID != res.Revision.ID || head.Digest != head.Set.Digest() || head.Set.Docs[1].Source.File != "sites/s1.yaml" {
		t.Fatalf("head = %+v, %v", head.Meta, err)
	}
	_, err = svc.Create(ctx, desiredstore.Write{
		Fleet: "retail", Parent: head.ID, Message: "bad", Author: author,
		Files: desiredFiles("global.yaml", globalDoc, "sites/s1.yaml", "kind: Site\nmetadata: {fleet: retail, name: s1}\nos: {nope: 1}\n"),
	})
	if !errors.Is(err, desiredstore.ErrInvalid) || !strings.Contains(err.Error(), "sites/s1.yaml:4:") {
		t.Fatalf("invalid: %v", err)
	}
}
