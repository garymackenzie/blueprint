package drift

import (
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/render"
)

func TestInputDigest(t *testing.T) {
	t.Parallel()
	base := func() (render.Stored, []AgentVersion) {
		st := render.Stored{Result: render.Result{Status: render.StatusOK, Digest: "ab"}}
		return st, []AgentVersion{
			{ID: "f/s/c/", Generation: 4, StateHash: "01", Synced: true},
			{ID: "f/s/c/n1", Generation: 2, StateHash: "02", Synced: true, Stale: true},
		}
	}
	st, agents := base()
	want := InputDigest(st, agents)
	if len(want) != 64 {
		t.Fatalf("digest %q isn't hex SHA-256", want)
	}
	st, agents = base()
	agents[0], agents[1] = agents[1], agents[0]
	if got := InputDigest(st, agents); got != want {
		t.Error("the agents' order changes the digest")
	}

	for name, change := range map[string]func(*render.Stored, []AgentVersion) []AgentVersion{
		"render digest": func(s *render.Stored, a []AgentVersion) []AgentVersion { s.Digest = "ac"; return a },
		"render status": func(s *render.Stored, a []AgentVersion) []AgentVersion { s.Status = render.StatusInvalid; return a },
		"generation":    func(_ *render.Stored, a []AgentVersion) []AgentVersion { a[0].Generation++; return a },
		"state hash":    func(_ *render.Stored, a []AgentVersion) []AgentVersion { a[0].StateHash = "03"; return a },
		"synced":        func(_ *render.Stored, a []AgentVersion) []AgentVersion { a[0].Synced = false; return a },
		"stale":         func(_ *render.Stored, a []AgentVersion) []AgentVersion { a[1].Stale = false; return a },
		"agent gone":    func(_ *render.Stored, a []AgentVersion) []AgentVersion { return a[:1] },
		"agent id":      func(_ *render.Stored, a []AgentVersion) []AgentVersion { a[1].ID = "f/s/c/n2"; return a },
		// Length prefixes keep fields apart: "0" + "12" isn't "01" + "2".
		"field boundary": func(_ *render.Stored, a []AgentVersion) []AgentVersion {
			a[0].ID, a[0].StateHash = "f/s/c/0", "1"
			return a
		},
	} {
		st, agents := base()
		agents = change(&st, agents)
		if InputDigest(st, agents) == want {
			t.Errorf("changing the %s leaves the digest", name)
		}
	}
}
