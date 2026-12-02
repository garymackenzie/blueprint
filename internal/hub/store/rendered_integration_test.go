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

	"github.com/garymackenzie/blueprint/internal/hub/render"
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
	} {
		if _, err := s.Put(ctx, "retail", 1, rs, false); !errors.Is(err, ErrBadRender) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Get(ctx, render.TargetID{Fleet: "retail", Site: "a"}); !errors.Is(err, render.ErrNotFound) {
		t.Errorf("a rejected put stored something: %v", err)
	}
}
