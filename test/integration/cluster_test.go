//go:build integration

// Package integration holds tests that need a real Kubernetes cluster (kind in CI).
// Run with: make test-integration (requires a reachable cluster in the current kubeconfig).
package integration

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// requireCluster skips the test when no cluster tooling is available, unless
// BLUEPRINT_INTEGRATION_REQUIRED=1 (set in CI), in which case it fails instead.
func requireCluster(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		if os.Getenv("BLUEPRINT_INTEGRATION_REQUIRED") == "1" {
			t.Fatalf("kubectl not found but integration tests are required: %v", err)
		}
		t.Skip("kubectl not found; skipping integration test")
	}
}

// TestClusterReachable is the harness smoke test: it proves the CI job really has a
// working cluster, so later integration tests (cluster agent, informers, SSA) can rely on it.
func TestClusterReachable(t *testing.T) {
	requireCluster(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "kubectl", "get", "nodes", "--no-headers").CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl get nodes: %v\n%s", err, out)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatal("cluster has no nodes")
	}
	for _, l := range lines {
		if !strings.Contains(l, " Ready ") {
			t.Errorf("node not Ready: %q", l)
		}
	}
}
