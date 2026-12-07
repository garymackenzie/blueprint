package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

func TestControl(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{
		"os-wrong-sysctl.yaml": sysctlYAML,
		"elsewhere.yaml":       strings.ReplaceAll(strings.Replace(sysctlYAML, "{source: sim}", "{hardware: nope}", 1), "os-wrong-sysctl", "elsewhere"),
	})
	if err != nil {
		t.Fatal(err)
	}
	fl := sim.NewFleetWith("dev", 2, 1, sim.FleetOptions{Clean: true})
	var agents []*sim.Agent
	for _, s := range fl.Sites {
		agents = append(agents, s.Agents()...)
	}
	var sent []*agentv1.Frame
	var applyErr error
	apply := func(_ context.Context, f func() ([]*agentv1.Frame, error)) error {
		if applyErr != nil {
			return applyErr
		}
		frames, err := f()
		sent = append(sent, frames...)
		return err
	}
	mux := http.NewServeMux()
	NewControl(c, fl, agents, apply).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	do := func(method, path string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}
	list := func() Listing {
		t.Helper()
		resp, err := http.Get(srv.URL + "/scenarios") //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var l Listing
		if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
			t.Fatal(err)
		}
		return l
	}

	l := list()
	if len(l.Scenarios) != 2 || len(l.Targets) != 2 || len(l.Injected) != 0 || l.Targets[0].Site != "site-0001" || l.Targets[0].Labels["source"] != "sim" {
		t.Fatalf("listing %+v", l)
	}
	before := string(agents[1].StateHash())
	steps := []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/scenarios/os-wrong-sysctl/inject?site=site-0001", http.StatusOK},
		{http.MethodPost, "/scenarios/os-wrong-sysctl/inject?site=site-0001", http.StatusConflict}, // already injected
		{http.MethodPost, "/scenarios/nope/inject?site=site-0001", http.StatusNotFound},
		{http.MethodPost, "/scenarios/os-wrong-sysctl/inject", http.StatusBadRequest},
		{http.MethodPost, "/scenarios/os-wrong-sysctl/inject?site=site-9999", http.StatusNotFound},
		{http.MethodPost, "/scenarios/elsewhere/inject?site=site-0002", http.StatusConflict}, // doesn't fit
	}
	for _, s := range steps {
		if code, body := do(s.method, s.path); code != s.want {
			t.Errorf("%s %s: %d %v, want %d", s.method, s.path, code, body, s.want)
		}
	}
	if len(sent) != 1 || sent[0].GetDelta() == nil {
		t.Fatalf("sent %v", sent)
	}
	if diff := cmp.Diff(map[string][]string{"site-0001": {"os-wrong-sysctl"}}, list().Injected); diff != "" {
		t.Errorf("injected (-want +got):\n%s", diff)
	}
	if code, body := do(http.MethodPost, "/scenarios/os-wrong-sysctl/revert?site=site-0001"); code != http.StatusOK || body["frames"] != float64(1) {
		t.Fatalf("revert: %d %v", code, body)
	}
	if string(agents[1].StateHash()) != before || len(list().Injected) != 0 {
		t.Fatal("revert didn't restore the agent")
	}
	if code, _ := do(http.MethodPost, "/scenarios/os-wrong-sysctl/revert?site=site-0001"); code != http.StatusConflict {
		t.Errorf("revert of nothing: %d", code)
	}
	applyErr = errors.New("simulator stopped")
	if code, body := do(http.MethodPost, "/scenarios/os-wrong-sysctl/inject?site=site-0001"); code != http.StatusInternalServerError {
		t.Errorf("apply failing: %d %v", code, body)
	}
}
