package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// recorder is a Kubectl that records its calls and fails the one whose
// arguments contain fail.
type recorder struct {
	runs []string
	fail string
}

func (r *recorder) Run(_ context.Context, kubeContext string, args []string) error {
	r.runs = append(r.runs, kubeContext+" "+strings.Join(args, " "))
	if r.fail != "" && slices.Contains(args, r.fail) {
		return errors.New("kubectl failed")
	}
	return nil
}

func TestRealSteps(t *testing.T) {
	t.Parallel()
	s := &Scenario{ID: "two", Real: &Real{Steps: []RealStep{
		{Run: []string{"kubectl", "a"}, Revert: []string{"kubectl", "undo-a"}},
		{Run: []string{"kubectl", "b"}, Revert: []string{"kubectl", "undo-b"}},
	}}}
	k := &recorder{fail: "b"}
	if err := InjectReal(t.Context(), k, s, "ctx"); err == nil {
		t.Fatal("a failing step should fail")
	}
	if want := []string{"ctx kubectl a", "ctx kubectl b", "ctx kubectl undo-a"}; !slices.Equal(k.runs, want) {
		t.Errorf("calls %q, want %q", k.runs, want)
	}
	k.runs, k.fail = nil, ""
	if err := RevertReal(t.Context(), k, s, "ctx"); err != nil || !slices.Equal(k.runs, []string{"ctx kubectl undo-b", "ctx kubectl undo-a"}) {
		t.Errorf("revert: %v, %q", err, k.runs)
	}
	noReal := &Scenario{ID: "sim-only"}
	if InjectReal(t.Context(), k, noReal, "ctx") == nil || RevertReal(t.Context(), k, noReal, "ctx") == nil {
		t.Error("a scenario without a real variant")
	}
}

func TestExecKubectl(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if err := (ExecKubectl{Path: "true"}).Run(ctx, "k3d-x", []string{"kubectl", "get", "pods"}); err != nil {
		t.Errorf("true: %v", err)
	}
	err := (ExecKubectl{Path: "false"}).Run(ctx, "k3d-x", []string{"kubectl", "get", "pods"})
	if err == nil || !strings.Contains(err.Error(), "--context k3d-x get pods") {
		t.Errorf("false: %v", err)
	}
	for _, bad := range []struct {
		ctx  string
		args []string
	}{{"k3d-x", []string{"sh", "-c", "x"}}, {"", []string{"kubectl", "get"}}, {"k3d-x", nil}} {
		if err := (ExecKubectl{}).Run(ctx, bad.ctx, bad.args); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q on %q: %v", bad.args, bad.ctx, err)
		}
	}
}

func TestHubClient(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/drift/dev/sites/s1/history", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": []map[string]string{{"digest": "b"}, {"digest": "a"}}})
	})
	mux.HandleFunc("GET /api/v1/drift/dev/sites/s2", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /api/v1/drift/dev/sites/s3", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"desired-invalid"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h := &Hub{URL: srv.URL}
	if got, err := h.History(t.Context(), Target{Fleet: "dev", Site: "s1"}); err != nil || !slices.Equal(got, []string{"b", "a"}) {
		t.Errorf("history %v, %v", got, err)
	}
	if _, err := h.Report(t.Context(), Target{Fleet: "dev", Site: "s2"}); !errors.Is(err, ErrHTTP) || !strings.Contains(err.Error(), "boom") {
		t.Errorf("server error: %v", err)
	}
	if st, err := h.Report(t.Context(), Target{Fleet: "dev", Site: "s3"}); st != nil || err != nil {
		t.Errorf("no report body: %v, %v", st, err)
	}
	if _, err := h.History(t.Context(), Target{Fleet: "dev", Site: "s2"}); err == nil {
		t.Error("history of a failing site")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, problems := h.Await(ctx, []Target{{Fleet: "dev", Site: "s2"}}, time.Minute, nil); len(problems) != 1 {
		t.Errorf("await with a cancelled context: %v", problems)
	}
}

func TestSimClient(t *testing.T) {
	t.Parallel()
	c, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	fl := sim.NewFleetWith("dev", 8, 1, sim.FleetOptions{Clean: true})
	var agents []*sim.Agent
	for _, s := range fl.Sites {
		agents = append(agents, s.Agents()...)
	}
	mux := http.NewServeMux()
	NewControl(c, fl, agents, func(_ context.Context, f func() ([]*agentv1.Frame, error)) error {
		_, ferr := f()
		return ferr
	}).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	s := &Sim{URL: srv.URL + "/"}
	ctx := t.Context()
	var site string
	for _, st := range fl.Sites {
		if s.Inject(ctx, "os-wrong-sysctl", st.Name) == nil {
			site = st.Name
			break
		}
	}
	if site == "" {
		t.Fatal("no site took os-wrong-sysctl")
	}
	ls, err := s.List(ctx)
	if err != nil || len(ls.Targets) != 8 || !slices.Equal(ls.Injected[site], []string{"os-wrong-sysctl"}) {
		t.Fatalf("list after inject: %v, %+v", err, ls)
	}
	if err := s.Revert(ctx, "os-wrong-sysctl", site); err != nil {
		t.Fatal(err)
	}
	if err := s.Inject(ctx, "no-such-scenario", site); !errors.Is(err, ErrHTTP) {
		t.Errorf("unknown scenario: %v", err)
	}
	if _, err := (&Sim{URL: "http://127.0.0.1:1"}).List(ctx); err == nil {
		t.Error("list from nowhere")
	}
}
