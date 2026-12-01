//go:build integration

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// testPool connects to BP_TEST_DATABASE_URL on a fresh schema, so tests can't
// interfere with each other or with leftovers from earlier runs.
var schemaSeq atomic.Int64

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("BP_TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	// The clock alone can repeat between parallel tests: add a counter.
	schema := fmt.Sprintf("t_%s_%d", time.Now().Format("150405_000000000"), schemaSeq.Add(1))
	if _, execErr := admin.Exec(ctx, "CREATE SCHEMA "+schema); execErr != nil {
		t.Fatal(execErr)
	}
	admin.Close()

	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		pool.Close()
	})
	return pool
}

func TestMigrateAppliesOnceAndIsIdempotent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}

	n, err := Migrate(ctx, pool, migs)
	if err != nil || n != len(migs) {
		t.Fatalf("first run: applied %d, err %v; want %d", n, err, len(migs))
	}
	n, err = Migrate(ctx, pool, migs)
	if err != nil || n != 0 {
		t.Fatalf("second run: applied %d, err %v; want 0", n, err)
	}
}

func TestMigrateConcurrentReplicas(t *testing.T) {
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := Migrate(context.Background(), pool, migs)
			if err != nil {
				t.Errorf("concurrent migrate: %v", err)
			}
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != len(migs) {
		t.Fatalf("migrations applied %d times in total across replicas, want exactly %d", total, len(migs))
	}
}

func TestMigrateRefusesDowngrade(t *testing.T) {
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	future := append(append([]Migration{}, migs...), Migration{Version: len(migs) + 1, Name: "future", SQL: "SELECT 1"})
	if _, err := Migrate(context.Background(), pool, future); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(context.Background(), pool, migs); !errors.Is(err, ErrBadMigrations) {
		t.Fatalf("err = %v, want ErrBadMigrations for a database newer than the binary", err)
	}
}

func TestMigrateRollsBackFailedMigration(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	bad := []Migration{
		{Version: 1, Name: "ok", SQL: "CREATE TABLE a (x int)"},
		{Version: 2, Name: "broken", SQL: "CREATE TABLE b (x int); SELECT * FROM missing_table"},
	}
	n, err := Migrate(ctx, pool, bad)
	if err == nil || n != 1 {
		t.Fatalf("applied %d, err %v; want 1 applied and an error", n, err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('b') IS NOT NULL").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("table from failed migration should have been rolled back")
	}
}

func TestInventorySchemaEnforcesIdentityRules(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	migs, _ := Migrations()
	if _, err := Migrate(ctx, pool, migs); err != nil {
		t.Fatal(err)
	}

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustExec("INSERT INTO fleets (id) VALUES ('retail')")
	mustExec("INSERT INTO sites (fleet_id, id) VALUES ('retail', 'store-0042')")
	mustExec("INSERT INTO clusters (fleet_id, site_id, id) VALUES ('retail', 'store-0042', 'edge-1')")
	mustExec("INSERT INTO nodes (fleet_id, site_id, id) VALUES ('retail', 'store-0042', 'node-a')") // day-0: no cluster
	mustExec("INSERT INTO nodes (fleet_id, site_id, id, cluster_id) VALUES ('retail', 'store-0042', 'node-b', 'edge-1')")

	for _, bad := range []string{
		"INSERT INTO fleets (id) VALUES ('Bad_Fleet')",                                                    // not a DNS-1123 label
		"INSERT INTO sites (fleet_id, id) VALUES ('nofleet', 's1')",                                       // unknown fleet
		"INSERT INTO nodes (fleet_id, site_id, id, cluster_id) VALUES ('retail', 'store-0042', 'n', 'x')", // unknown cluster
	} {
		if _, err := pool.Exec(ctx, bad); err == nil {
			t.Errorf("expected failure: %s", bad)
		}
	}
}
