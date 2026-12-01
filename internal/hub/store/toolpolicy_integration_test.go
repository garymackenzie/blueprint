//go:build integration

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

func TestToolPolicies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &ToolPolicies{Pool: migratedRegistrations(t).Pool}
	agent := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	effective := func() EffectivePolicy {
		t.Helper()
		e, err := s.Effective(ctx, agent)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	if e := effective(); e.Policy != nil || e.Version != 0 {
		t.Fatalf("default = %+v", e)
	}
	v1, err := s.Set(ctx, ToolPolicy{Scope: PolicyScope{Fleet: "retail"}, DisabledTools: []string{"get_logs"}, UpdatedBy: "ana"})
	if err != nil {
		t.Fatal(err)
	}
	if e := effective(); e.Policy == nil || e.Policy.Scope.Level() != "fleet" || e.Version != v1 || e.Policy.DisabledTools[0] != "get_logs" {
		t.Fatalf("fleet policy = %+v", e)
	}
	v2, err := s.Set(ctx, ToolPolicy{Scope: PolicyScope{Fleet: "retail", Site: "lyon"}, AllowReadWrite: true, UpdatedBy: "ana"})
	if err != nil || v2 <= v1 {
		t.Fatalf("site version %d after %d: %v", v2, v1, err)
	}
	v3, err := s.Set(ctx, ToolPolicy{Scope: PolicyScope{Fleet: "retail", Site: "lyon", Cluster: "edge"}, DisabledTools: []string{"get_events"}, UpdatedBy: "bo"})
	if err != nil {
		t.Fatal(err)
	}
	if e := effective(); e.Policy.Scope.Level() != "agent" || e.Version != v3 || e.Policy.UpdatedBy != "bo" {
		t.Fatalf("agent policy = %+v", e)
	}
	// Another site's agent sees only the fleet policy.
	other, err := s.Effective(ctx, &agentv1.Identity{Fleet: "retail", Site: "paris", Cluster: "edge"})
	if err != nil || other.Policy.Scope.Level() != "fleet" {
		t.Fatalf("other site = %+v %v", other, err)
	}

	// Removing the agent override brings back the site policy at a HIGHER
	// version (ADR-0016: agents ignore older versions).
	v4, err := s.Clear(ctx, PolicyScope{Fleet: "retail", Site: "lyon", Cluster: "edge"}, "bo", "tok-1")
	if err != nil || v4 <= v3 {
		t.Fatalf("clear version %d after %d: %v", v4, v3, err)
	}
	if e := effective(); e.Policy.Scope.Level() != "site" || !e.Policy.AllowReadWrite || e.Version != v4 {
		t.Fatalf("after clearing = %+v", e)
	}
	if _, err = s.Clear(ctx, PolicyScope{Fleet: "retail", Site: "lyon", Cluster: "edge"}, "bo", "tok-1"); !errors.Is(err, ErrNoPolicy) {
		t.Fatalf("clearing twice: %v", err)
	}
	// Updating in place keeps one row.
	if _, err = s.Set(ctx, ToolPolicy{Scope: PolicyScope{Fleet: "retail"}, UpdatedBy: "ana"}); err != nil {
		t.Fatal(err)
	}

	list, err := s.List(ctx, nil, "retail")
	if err != nil {
		t.Fatal(err)
	}
	var levels []string
	for _, p := range list {
		levels = append(levels, p.Scope.Level())
	}
	if diff := cmp.Diff([]string{"fleet", "site"}, levels); diff != "" {
		t.Fatalf("list (-want +got):\n%s", diff)
	}
	if list[0].DisabledTools == nil || len(list[0].DisabledTools) != 0 {
		t.Fatalf("cleared disabled list = %#v", list[0].DisabledTools)
	}
	if scoped, listErr := s.List(ctx, []string{"lab"}, ""); listErr != nil || len(scoped) != 0 {
		t.Fatalf("other fleet's scope: %v %v", scoped, listErr)
	}
	if _, err = s.Set(ctx, ToolPolicy{Scope: PolicyScope{Fleet: "retail", Cluster: "edge"}, UpdatedBy: "x"}); err == nil {
		t.Fatal("a cluster without a site was accepted")
	}

	// Capabilities, recorded on connect.
	if caps, capErr := s.Capabilities(ctx, agent); capErr != nil || caps != nil {
		t.Fatalf("unknown agent caps: %v %v", caps, capErr)
	}
	if err = s.SetCapabilities(ctx, agent, agentv1.AgentMode_AGENT_MODE_CLUSTER, []string{"mcp", "mcp.write-locked"}); err != nil {
		t.Fatal(err)
	}
	if err = s.SetCapabilities(ctx, agent, agentv1.AgentMode_AGENT_MODE_CLUSTER, []string{"mcp"}); err != nil {
		t.Fatal(err)
	}
	if caps, capErr := s.Capabilities(ctx, agent); capErr != nil || len(caps) != 1 || caps[0] != "mcp" {
		t.Fatalf("caps = %v %v", caps, capErr)
	}
}

func TestToolPoliciesFleetAndResolve(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &ToolPolicies{Pool: migratedRegistrations(t).Pool}
	if ps, v, err := s.Fleet(ctx, "retail"); err != nil || len(ps) != 0 || v != 0 {
		t.Fatalf("empty: %v %d %v", ps, v, err)
	}
	for _, sc := range []PolicyScope{{Fleet: "retail"}, {Fleet: "retail", Site: "lyon"}, {Fleet: "retail", Site: "lyon", Node: "pi-1"}, {Fleet: "lab"}} {
		if _, err := s.Set(ctx, ToolPolicy{Scope: sc, UpdatedBy: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	ps, v, err := s.Fleet(ctx, "retail")
	if err != nil || len(ps) != 3 || v != 4 {
		t.Fatalf("fleet: %d policies, version %d, %v", len(ps), v, err)
	}
	for _, tc := range []struct {
		id   *agentv1.Identity
		want string
	}{
		{&agentv1.Identity{Fleet: "retail", Site: "lyon", Node: "pi-1"}, "agent"},
		{&agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}, "site"},
		{&agentv1.Identity{Fleet: "retail", Site: "paris", Cluster: "edge"}, "fleet"},
	} {
		if got := ResolvePolicy(ps, tc.id); got == nil || got.Scope.Level() != tc.want {
			t.Errorf("%v: %+v, want %s", tc.id, got, tc.want)
		}
		eff, err := s.Effective(ctx, tc.id)
		if err != nil || eff.Policy.Scope.Level() != tc.want || eff.Version != 4 {
			t.Errorf("Effective %v: %+v %v", tc.id, eff, err)
		}
	}
	if ResolvePolicy(ps, &agentv1.Identity{Fleet: "other", Site: "x", Cluster: "y"}) != nil {
		t.Fatal("another fleet's policy applied")
	}
}
