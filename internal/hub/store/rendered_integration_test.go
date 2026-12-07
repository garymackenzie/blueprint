//go:build integration

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

func migratedRendered(t *testing.T) *Rendered {
	t.Helper()
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(context.Background(), pool, migs); err != nil {
		t.Fatal(err)
	}
	return &Rendered{Pool: pool}
}

func okResult(site, cluster, body string) render.Result {
	sum := sha256.Sum256([]byte(body))
	return render.Result{
		ID:     render.TargetID{Fleet: "retail", Site: site, Cluster: cluster},
		Status: render.StatusOK, Digest: hex.EncodeToString(sum[:]), Body: []byte(body),
	}
}

func invalidResult(site, msg string) render.Result {
	sum := sha256.Sum256([]byte(msg))
	return render.Result{
		ID:     render.TargetID{Fleet: "retail", Site: site},
		Status: render.StatusInvalid, Digest: hex.EncodeToString(sum[:]),
		Problems: []render.Problem{{File: "sites/" + site + ".yaml", Line: 3, Col: 5, Path: "os", Msg: msg}},
	}
}

func ids(rs []render.Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.ID.Site+"/"+r.ID.Cluster)
	}
	return out
}

func TestRendered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := migratedRendered(t)
	shared := `{"scopes":["Global"],"items":[]}`

	// First render: everything is new; two targets share one body.
	changed, err := s.Put(ctx, "retail", 1, []render.Result{
		okResult("a", "c1", shared), okResult("b", "", shared), invalidResult("bad", "locked"),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"a/c1", "b/", "bad/"}, ids(changed)); diff != "" {
		t.Errorf("changed (-want +got):\n%s", diff)
	}
	var bodies int
	if err = s.Pool.QueryRow(ctx, `SELECT count(*) FROM rendered_bodies`).Scan(&bodies); err != nil || bodies != 1 {
		t.Errorf("bodies = %d, %v: one per digest", bodies, err)
	}

	a, err := s.Get(ctx, render.TargetID{Fleet: "retail", Site: "a", Cluster: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Revision != 1 || a.Status != render.StatusOK || string(a.Body) != shared || a.Digest != okResult("a", "c1", shared).Digest ||
		!a.InvalidSince.IsZero() || a.RenderedAt.IsZero() {
		t.Errorf("a = %+v", a)
	}
	bad, err := s.Get(ctx, render.TargetID{Fleet: "retail", Site: "bad"})
	if err != nil {
		t.Fatal(err)
	}
	if bad.Status != render.StatusInvalid || bad.Body != nil || bad.InvalidSince.IsZero() ||
		!cmp.Equal(bad.Problems, invalidResult("bad", "locked").Problems) {
		t.Errorf("bad = %+v", bad)
	}

	// Same results from a new revision: nothing changed; still invalid
	// since the first time.
	changed, err = s.Put(ctx, "retail", 2, []render.Result{
		okResult("a", "c1", shared), okResult("b", "", shared), invalidResult("bad", "locked"),
	}, true)
	if err != nil || len(changed) != 0 {
		t.Fatalf("unchanged put: %v, %v", ids(changed), err)
	}
	bad2, _ := s.Get(ctx, render.TargetID{Fleet: "retail", Site: "bad"})
	if bad2.Revision != 2 || !bad2.InvalidSince.Equal(bad.InvalidSince) || !bad2.ChangedAt.Equal(bad.ChangedAt) {
		t.Errorf("bad after an unchanged render = %+v", bad2)
	}

	// b changes, bad is fixed, a is gone from a complete render.
	changed, err = s.Put(ctx, "retail", 3, []render.Result{
		okResult("b", "", `{"scopes":["Global","Site b"],"items":[]}`), okResult("bad", "", shared),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"b/", "bad/"}, ids(changed)); diff != "" {
		t.Errorf("changed (-want +got):\n%s", diff)
	}
	if _, err = s.Get(ctx, render.TargetID{Fleet: "retail", Site: "a", Cluster: "c1"}); !errors.Is(err, render.ErrNotFound) {
		t.Errorf("a after a complete render without it: %v", err)
	}
	fixed, _ := s.Get(ctx, render.TargetID{Fleet: "retail", Site: "bad"})
	if fixed.Status != render.StatusOK || !fixed.InvalidSince.IsZero() || fixed.Problems != nil {
		t.Errorf("fixed = %+v", fixed)
	}

	// A partial put keeps the other targets.
	if _, err = s.Put(ctx, "retail", 4, []render.Result{okResult("c", "", shared)}, false); err != nil {
		t.Fatal(err)
	}
	digests, err := s.Digests(ctx, "retail")
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) != 3 || digests[render.TargetID{Fleet: "retail", Site: "c"}].Digest != okResult("c", "", shared).Digest {
		t.Errorf("digests = %+v", digests)
	}
	if other, oerr := s.Digests(ctx, "other"); oerr != nil || len(other) != 0 {
		t.Errorf("another fleet: %v %v", other, oerr)
	}

	// Pruning keeps bodies in use and recent ones.
	if n, perr := s.PruneBodies(ctx, time.Now().Add(-time.Hour)); perr != nil || n != 0 {
		t.Errorf("pruning nothing old: %d, %v", n, perr)
	}
	if _, err = s.Put(ctx, "retail", 5, []render.Result{okResult("b", "", shared)}, true); err != nil {
		t.Fatal(err)
	}
	if n, perr := s.PruneBodies(ctx, time.Now().Add(time.Hour)); perr != nil || n != 1 {
		t.Errorf("pruned %d, %v; want the one body no target uses", n, perr)
	}
	if _, err = s.Get(ctx, render.TargetID{Fleet: "retail", Site: "b"}); err != nil {
		t.Errorf("b's body was pruned: %v", err)
	}
}

func TestRenderedPutRejectsBadResults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := migratedRendered(t)
	other := okResult("a", "", "{}")
	other.ID.Fleet = "other"
	badDigest := okResult("a", "", "{}")
	badDigest.Digest = "nothex"
	for name, rs := range map[string][]render.Result{
		"another fleet": {other},
		"twice":         {okResult("a", "", "{}"), okResult("a", "", "{}")},
		"bad digest":    {badDigest},
		"not JSON":      {okResult("a", "", "{")},
	} {
		if _, err := s.Put(ctx, "retail", 1, rs, false); !errors.Is(err, ErrBadRender) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Get(ctx, render.TargetID{Fleet: "retail", Site: "a"}); !errors.Is(err, render.ErrNotFound) {
		t.Errorf("a rejected put stored something: %v", err)
	}
}

// scopesOf reads the scopes stored with a body.
func scopesOf(t *testing.T, s *Rendered, digest string) []string {
	t.Helper()
	d, err := hex.DecodeString(digest)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	if err = s.Pool.QueryRow(context.Background(), `SELECT scopes FROM rendered_bodies WHERE digest = $1`, d).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each body keeps its chain of scopes beside it, for the drift heatmap's
// group filter (ADR-0027).
func TestRenderedStoresScopes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := migratedRendered(t)
	asia := okResult("a", "c1", `{"scopes":["Global","Group asia","Site a"],"items":[]}`)
	none := okResult("b", "", `{"items":[]}`)
	shared := okResult("c", "", string(asia.Body))
	if _, err := s.Put(ctx, "retail", 1, []render.Result{asia, none, shared, invalidResult("bad", "locked")}, true); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"Global", "Group asia", "Site a"}, scopesOf(t, s, asia.Digest)); diff != "" {
		t.Errorf("scopes (-want +got):\n%s", diff)
	}
	if got := scopesOf(t, s, none.Digest); len(got) != 0 {
		t.Errorf("a body without scopes has %q", got)
	}
}

// Migration 0016 fills in the scopes of bodies stored before it.
func TestMigration0016BackfillsScopes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Migrate(ctx, pool, migs[:15]); err != nil {
		t.Fatal(err)
	}
	old := okResult("a", "", `{"scopes":["Global","Group eu"],"items":[]}`)
	bare := okResult("b", "", `{"items":[]}`)
	for _, r := range []render.Result{old, bare} {
		d, _ := hex.DecodeString(r.Digest)
		if _, err = pool.Exec(ctx, `INSERT INTO rendered_bodies (digest, body) VALUES ($1, $2)`, d, []byte(r.Body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = Migrate(ctx, pool, migs); err != nil {
		t.Fatal(err)
	}
	s := &Rendered{Pool: pool}
	if diff := cmp.Diff([]string{"Global", "Group eu"}, scopesOf(t, s, old.Digest)); diff != "" {
		t.Errorf("backfilled scopes (-want +got):\n%s", diff)
	}
	if got := scopesOf(t, s, bare.Digest); len(got) != 0 {
		t.Errorf("a body without scopes got %q", got)
	}
}

func TestRenderTargets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := migratedRendered(t)
	for _, q := range []string{
		`INSERT INTO fleets (id) VALUES ('retail'), ('other')`,
		`INSERT INTO sites (fleet_id, id, labels) VALUES ('retail', 'lyon', '{"region": "europe"}'), ('retail', 'nice', '{}'), ('other', 'x', '{}')`,
		`INSERT INTO clusters (fleet_id, site_id, id) VALUES ('retail', 'lyon', 'edge'), ('other', 'x', 'c')`,
		// A node that hasn't joined a cluster, and one that has.
		`INSERT INTO nodes (fleet_id, site_id, id, cluster_id) VALUES ('retail', 'nice', 'pi-1', NULL), ('retail', 'lyon', 'n1', 'edge')`,
		// An agent that reports state with no registration row (the simulator).
		`INSERT INTO agent_state (agent_id, fleet_id, site_id, cluster_id, mode) VALUES ('retail/paris/main/', 'retail', 'paris', 'main', 'cluster')`,
	} {
		if _, err := r.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s := &RenderTargets{Pool: r.Pool}
	got, err := s.Targets(ctx, "retail")
	if err != nil {
		t.Fatal(err)
	}
	want := []desired.Target{
		{Site: "lyon", Cluster: "edge", SiteLabels: map[string]string{"region": "europe"}},
		{Site: "nice", SiteLabels: map[string]string{}},
		{Site: "paris", Cluster: "main"},
	}
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("targets (-want +got):\n%s", diff)
	}
	one, err := s.Target(ctx, render.TargetID{Fleet: "retail", Site: "lyon", Cluster: "edge"})
	if err != nil || one.SiteLabels["region"] != "europe" {
		t.Errorf("Target = %+v, %v", one, err)
	}
	for _, id := range []render.TargetID{
		{Fleet: "retail", Site: "lyon"}, // lyon's nodes are all in a cluster
		{Fleet: "retail", Site: "nowhere"},
		{Fleet: "retail"},
	} {
		if _, err = s.Target(ctx, id); !errors.Is(err, render.ErrNotFound) {
			t.Errorf("Target(%+v): %v", id, err)
		}
	}
}
