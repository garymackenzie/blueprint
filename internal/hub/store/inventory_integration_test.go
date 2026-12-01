//go:build integration

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/inventory"
)

// seedFleet creates sites sites in fleets "edge" and "lab" (alternating),
// each with a cluster, a node, a cluster agent and a node agent, all heard
// from at now except: every 10th site's node agent stale, every 25th site
// entirely offline, and every 100th site with no agents at all.
func seedFleet(t *testing.T, s *Inventory, sites int, now time.Time) {
	t.Helper()
	ctx := context.Background()
	stmts := []string{
		`INSERT INTO fleets (id) VALUES ('edge'), ('lab')`,
		fmt.Sprintf(`INSERT INTO sites (fleet_id, id, labels)
		  SELECT CASE WHEN g %% 2 = 0 THEN 'edge' ELSE 'lab' END, 'site-' || lpad(g::text, 5, '0'),
		         jsonb_build_object('region', CASE WHEN g %% 3 = 0 THEN 'north' ELSE 'south' END, 'lat', (g %% 90)::text, 'lon', (g %% 180)::text)
		  FROM generate_series(1, %d) g`, sites),
		`INSERT INTO clusters (fleet_id, site_id, id) SELECT fleet_id, id, 'k3s' FROM sites`,
		`INSERT INTO nodes (fleet_id, site_id, id, cluster_id) SELECT fleet_id, id, 'node-1', 'k3s' FROM sites`,
		`INSERT INTO agent_state (agent_id, fleet_id, site_id, cluster_id, node_id, mode, generation, last_seen_at)
		  SELECT fleet_id || '/' || id || '/k3s/', fleet_id, id, 'k3s', NULL, 'cluster', 1,
		         CASE WHEN substr(id, 6)::int % 25 = 0 THEN $1::timestamptz - interval '1 hour' ELSE $1::timestamptz END
		    FROM sites WHERE substr(id, 6)::int % 100 <> 0`,
		`INSERT INTO agent_state (agent_id, fleet_id, site_id, cluster_id, node_id, mode, generation, last_seen_at)
		  SELECT fleet_id || '/' || id || '/k3s/node-1', fleet_id, id, 'k3s', 'node-1', 'node', 1,
		         CASE WHEN substr(id, 6)::int % 25 = 0 THEN $1::timestamptz - interval '1 hour'
		              WHEN substr(id, 6)::int % 10 = 0 THEN $1::timestamptz - interval '5 minutes'
		              ELSE $1::timestamptz END
		    FROM sites WHERE substr(id, 6)::int % 100 <> 0`,
	}
	for _, q := range stmts {
		args := []any{}
		if contains(q, "$1") {
			args = append(args, now)
		}
		if _, err := s.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seeding: %v\n%s", err, q)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestInventoryAt2kSites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := &Inventory{Pool: migratedRegistrations(t).Pool, Now: func() time.Time { return now }}
	seedFleet(t, s, 2000, now)

	// Every site, exactly once, over pages; each page fast.
	seen, cursor, pages := map[string]bool{}, inventory.SiteCursor{}, 0
	for {
		start := time.Now()
		page, next, err := s.Sites(ctx, inventory.SiteQuery{After: cursor, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("page %d took %v", pages, d)
		}
		pages++
		for _, site := range page {
			k := site.Fleet + "/" + site.Name
			if seen[k] {
				t.Fatalf("site %s on two pages", k)
			}
			seen[k] = true
		}
		if next == "" {
			break
		}
		if err := inventory.DecodeCursor(next, &cursor); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2000 || pages != 10 {
		t.Fatalf("paged %d sites in %d pages, want 2000 in 10", len(seen), pages)
	}

	// Status roll-up and filters.
	count := func(q inventory.SiteQuery) int {
		t.Helper()
		q.Limit = 500
		n := 0
		for {
			page, next, err := s.Sites(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			n += len(page)
			if next == "" {
				return n
			}
			if err := inventory.DecodeCursor(next, &q.After); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 20 sites have no agents; 80 (every 25th, minus every 100th) are offline;
	// every 10th not already counted is degraded.
	want := map[inventory.SiteStatus]int{inventory.SiteUnknown: 20, inventory.SiteOffline: 60, inventory.SiteDegraded: 160}
	want[inventory.SiteOnline] = 2000 - 20 - 60 - 160
	for st, n := range want {
		if got := count(inventory.SiteQuery{Status: st}); got != n {
			t.Errorf("%s sites = %d, want %d", st, got, n)
		}
	}
	if got := count(inventory.SiteQuery{Fleet: "edge"}); got != 1000 {
		t.Errorf("edge sites = %d", got)
	}
	if got := count(inventory.SiteQuery{Scope: inventory.Scope{Fleets: []string{"lab"}}, Fleet: "edge"}); got != 0 {
		t.Errorf("a lab-scoped caller filtering edge saw %d sites", got)
	}
	if got := count(inventory.SiteQuery{Search: "site-0001"}); got != 10 { // site-00010..00019
		t.Errorf("search site-0001 = %d sites, want 10", got)
	}
	if got := count(inventory.SiteQuery{Search: "NORTH"}); got != 666 {
		t.Errorf("label search = %d sites, want 666", got)
	}
	if got := count(inventory.SiteQuery{Search: "100%"}); got != 0 {
		t.Errorf("a literal %% matched %d sites", got)
	}

	sum, err := s.Summary(ctx, inventory.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sites != 2000 || sum.Fleets != 2 || sum.Clusters != 2000 || sum.Nodes != 2000 || sum.Agents.Total != 3960 ||
		sum.ByStatus[inventory.SiteOnline] != want[inventory.SiteOnline] || sum.Agents.Stale != 160 || sum.Agents.Offline != 120 {
		t.Errorf("summary = %+v", sum)
	}
	if lab, _ := s.Summary(ctx, inventory.Scope{Fleets: []string{"lab"}}); lab.Sites != 1000 || lab.Fleets != 1 {
		t.Errorf("lab summary = %+v", lab)
	}

	d, err := s.Site(ctx, inventory.Scope{}, "edge", "site-00010")
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != inventory.SiteDegraded || len(d.Agents) != 2 || d.Location == nil || d.Labels["region"] != "south" {
		t.Errorf("site detail = %+v", d)
	}
	for _, a := range d.Agents {
		want := inventory.Online
		if a.Mode == "node" {
			want = inventory.Stale
		}
		if a.Status != want || a.Syncing {
			t.Errorf("agent %+v, want %s", a, want)
		}
	}
	if _, err := s.Site(ctx, inventory.Scope{Fleets: []string{"lab"}}, "edge", "site-00010"); !errors.Is(err, ErrSiteNotFound) {
		t.Errorf("out-of-scope site: %v", err)
	}
	if _, err := s.Site(ctx, inventory.Scope{}, "edge", "nope"); !errors.Is(err, ErrSiteNotFound) {
		t.Errorf("missing site: %v", err)
	}
}

func TestInventoryResourcesAndLabels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()
	s := &Inventory{Pool: migratedRegistrations(t).Pool, Now: func() time.Time { return now }}
	seedFleet(t, s, 2, now)
	key := "edge/site-00002/k3s/node-1"
	if _, err := s.Pool.Exec(ctx, `INSERT INTO observed_resources (agent_id, layer, api_version, kind, namespace, name, resource_version, body, generation)
		SELECT $1, 2, 'node.blueprint.dev/v1alpha1', 'Package', '', 'pkg-' || lpad(g::text, 3, '0'), 'v1', jsonb_build_object('name', 'pkg-' || g), 1
		  FROM generate_series(1, 120) g`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO observed_resources (agent_id, layer, api_version, kind, namespace, name, resource_version, body, generation)
		VALUES ($1, 2, 'node.blueprint.dev/v1alpha1', 'ManagedFile', '', '/etc/chrony.conf', 'v1', '{"sha256":"ab"}', 1)`, key); err != nil {
		t.Fatal(err)
	}
	all := 0
	q := inventory.ResourceQuery{Limit: 50}
	var facets []inventory.Facet
	for {
		page, next, f, err := s.Resources(ctx, inventory.Scope{}, "edge", "site-00002", "k3s", "node-1", q)
		if err != nil {
			t.Fatal(err)
		}
		all += len(page)
		facets = f
		if next == "" {
			break
		}
		if err := inventory.DecodeCursor(next, &q.After); err != nil {
			t.Fatal(err)
		}
	}
	if all != 121 || len(facets) != 2 || facets[1].Kind != "Package" || facets[1].Count != 120 {
		t.Errorf("resources %d, facets %+v", all, facets)
	}
	page, _, _, err := s.Resources(ctx, inventory.Scope{}, "edge", "site-00002", "k3s", "node-1", inventory.ResourceQuery{Kind: "Package", Search: "pkg-11"})
	if err != nil || len(page) != 10 { // pkg-110..119
		t.Errorf("search: %d, %v", len(page), err)
	}
	r, body, err := s.Resource(ctx, inventory.Scope{}, "edge", "site-00002", "k3s", "node-1", 2, "node.blueprint.dev/v1alpha1", "ManagedFile", "", "/etc/chrony.conf")
	if err != nil || r.Version != "v1" || string(body) != `{"sha256": "ab"}` {
		t.Errorf("resource = %+v %s %v", r, body, err)
	}
	for name, err := range map[string]error{
		"missing resource":   second(s.Resource(ctx, inventory.Scope{}, "edge", "site-00002", "k3s", "node-1", 2, "x", "y", "", "z")),
		"out of scope":       second(s.Resource(ctx, inventory.Scope{Fleets: []string{"lab"}}, "edge", "site-00002", "k3s", "node-1", 2, "x", "y", "", "z")),
		"missing agent":      fourth(s.Resources(ctx, inventory.Scope{}, "edge", "site-00002", "", "ghost", inventory.ResourceQuery{})),
		"agent out of scope": fourth(s.Resources(ctx, inventory.Scope{Fleets: []string{"lab"}}, "edge", "site-00002", "k3s", "node-1", inventory.ResourceQuery{})),
	} {
		if !errors.Is(err, ErrSiteNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}

	labels, err := s.SetSiteLabels(ctx, "edge", "site-00002", map[string]string{"lat": "51.5", "lon": "-0.12", "region": ""})
	if err != nil || labels["lat"] != "51.5" || labels["region"] != "" || len(labels) != 2 {
		t.Fatalf("labels = %v, %v", labels, err)
	}
	if d, _ := s.Site(ctx, inventory.Scope{}, "edge", "site-00002"); d.Location == nil || d.Location.Lat != 51.5 {
		t.Errorf("location = %+v", d.Location)
	}
	if labels, err := s.SetSiteLabels(ctx, "new-fleet", "new-site", map[string]string{"owner": "ops"}); err != nil || labels["owner"] != "ops" {
		t.Errorf("labels on a new site: %v %v", labels, err)
	}
}

func second(_ inventory.Resource, _ json.RawMessage, err error) error { return err }

func fourth(_ []inventory.Resource, _ string, _ []inventory.Facet, err error) error { return err }
