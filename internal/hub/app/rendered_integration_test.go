//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus/natstest"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// TestHubRendersDesiredState (#206): a fleet's head is rendered when the
// hub starts, and a revision pushed through the API is rendered for a site
// that has no stored render, on a hub with NATS and on one without.
func TestHubRendersDesiredState(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	natsURL := os.Getenv("BP_TEST_NATS_URL")
	for _, nats := range []bool{false, true} {
		t.Run(fmt.Sprintf("nats=%v", nats), func(t *testing.T) {
			if nats && natsURL == "" {
				t.Skip("BP_TEST_NATS_URL not set")
			}
			cfg := config.Config{DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second, DevAPIToken: "it-token"}
			if nats {
				cfg.CA = ca.Config{Mode: ca.ModeLab, Dir: filepath.Join(t.TempDir(), "ca")}
				cfg.Tunnel = config.Tunnel{
					Addr: freeAddr(t), Hostnames: []string{"127.0.0.1"}, Heartbeat: time.Second,
					NATSURL: natsURL, ReplicaID: "it-render", NATSNamespace: natstest.Namespace(t, natsURL, "rn"),
				}
			}
			testHubRenders(t, cfg)
		})
	}
}

func testHubRenders(t *testing.T, cfg config.Config) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	migs, err := store.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Migrate(ctx, pool, migs); err != nil {
		t.Fatal(err)
	}
	// Two fleets, each with a site whose one node is in no cluster.
	stamp := time.Now().UnixNano()
	before, pushed := fmt.Sprintf("rn%d-a", stamp), fmt.Sprintf("rn%d-b", stamp)
	for _, fleet := range []string{before, pushed} {
		for _, q := range []string{
			`INSERT INTO fleets (id) VALUES ($1)`,
			`INSERT INTO sites (fleet_id, id) VALUES ($1, 's1')`,
			`INSERT INTO nodes (fleet_id, site_id, id) VALUES ($1, 's1', 'n1')`,
		} {
			if _, err = pool.Exec(ctx, q, fleet); err != nil {
				t.Fatal(err)
			}
		}
	}
	doc := func(fleet string) string {
		return "apiVersion: desired.blueprint.dev/v1alpha1\nkind: Global\nmetadata: {fleet: " + fleet + "}\nos: {packages: {vim: {}}}\n"
	}
	// The first fleet's head exists before the hub starts.
	offline := &desiredstore.Service{Repo: &store.DesiredRevisions{Pool: pool}, Targets: &store.DesiredTargets{Pool: pool}}
	res, err := offline.Create(ctx, desiredstore.Write{
		Fleet: before, Message: "before start", Author: desiredstore.Author{Name: "it"},
		Files: []desired.SourceFile{{Path: "global.yaml", Data: []byte(doc(before))}},
	})
	if err != nil {
		t.Fatal(err)
	}

	log, err := logging.New(io.Discard, "info", "json")
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.HTTPAddr = ln.Addr().String()
	hubCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(hubCtx, cfg, log, ln) }()
	t.Cleanup(func() {
		stop()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})

	call := func(method, path, body string) (int, []byte) {
		req, _ := http.NewRequestWithContext(ctx, method, "http://"+cfg.HTTPAddr+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer it-token")
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			return 0, nil
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	// rendered waits for fleet's site s1 to be rendered from revision.
	rendered := func(fleet string, revision desiredstore.ID) {
		t.Helper()
		var code int
		var body []byte
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			code, body = call(http.MethodGet, "/api/v1/desired/"+fleet+"/sites/s1/rendered", "")
			var got struct {
				Revision int64  `json:"revision"`
				Status   string `json:"status"`
			}
			if code == http.StatusOK && json.Unmarshal(body, &got) == nil && got.Revision == int64(revision) {
				if got.Status != "ok" || !strings.Contains(string(body), "vim") {
					t.Fatalf("render of %s: %s", fleet, body)
				}
				return
			}
		}
		t.Fatalf("%s/s1 never rendered from revision %d: %d %s", fleet, revision, code, body)
	}

	rendered(before, res.Revision.ID) // rendered at start

	files, _ := json.Marshal([]map[string]string{{"path": "global.yaml", "content": doc(pushed)}})
	code, body := call(http.MethodPost, "/api/v1/desired/"+pushed+"/revisions", `{"message": "pushed", "files": `+string(files)+`}`)
	var created desiredstore.Result
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil {
		t.Fatalf("push: %d %s", code, body)
	}
	rendered(pushed, created.Revision.ID) // rendered on the head change
}
