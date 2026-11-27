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

// requireCluster runs cluster tests only when explicitly asked for with
// BP_REQUIRE_CLUSTER=1 (set by the CI kind job). Having kubectl installed is not
// enough: CI runners ship kubectl with no cluster behind it.
func requireCluster(t *testing.T) {
	t.Helper()
	if os.Getenv("BP_REQUIRE_CLUSTER") != "1" {
		t.Skip("set BP_REQUIRE_CLUSTER=1 with a reachable cluster in the current kubeconfig to run")
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Fatalf("BP_REQUIRE_CLUSTER=1 but kubectl not found: %v", err)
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
