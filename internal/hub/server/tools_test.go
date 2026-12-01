package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

type fakeTools struct {
	mu      sync.Mutex
	id      *agentv1.Identity
	tool    string
	args    map[string]any
	timeout time.Duration
	result  ToolResult
	err     error
}

func (f *fakeTools) Tools(_ context.Context, id *agentv1.Identity) ([]ToolInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.id = id
	return []ToolInfo{{Name: "get_logs", ReadOnly: true}}, f.err
}

func (f *fakeTools) Call(_ context.Context, id *agentv1.Identity, tool string, args map[string]any, timeout time.Duration) (ToolResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.id, f.tool, f.args, f.timeout = id, tool, args, timeout
	return f.result, f.err
}

type fakeAudit struct {
	mu    sync.Mutex
	recs  []ToolCallRecord
	query ToolCallQuery
	err   error
}

func (f *fakeAudit) Record(_ context.Context, rec ToolCallRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs = append(f.recs, rec)
	return f.err
}

func (f *fakeAudit) List(_ context.Context, q ToolCallQuery) ([]ToolCallView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.query = q
	if f.err != nil {
		return nil, f.err
	}
	var out []ToolCallView
	for i := range q.Limit {
		out = append(out, ToolCallView{ID: int64(100 - i), Tool: "get_logs", Outcome: "ok"})
	}
	return out, nil
}

func (f *fakeAudit) last() ToolCallRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recs[len(f.recs)-1]
}

func toolsHub(t *testing.T) (http.Handler, *fakeTools, *fakeAudit, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":      m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil),
		"operator":    m.issue(t, "ana", rbac.Grant{Role: rbac.Operator}, nil),
		"laboperator": m.issue(t, "lo", rbac.Grant{Role: rbac.Operator, Fleets: []string{"lab"}}, nil),
		"admin":       m.issue(t, "adm", rbac.Grant{Role: rbac.Admin}, nil),
		"labadmin":    m.issue(t, "ladm", rbac.Grant{Role: rbac.Admin, Fleets: []string{"lab"}}, nil),
	}
	ft := &fakeTools{result: ToolResult{Result: map[string]any{"lines": []string{"ok"}}, Text: "1 line", Bytes: 17}}
	fa := &fakeAudit{}
	return New(Options{Auth: TokenAuth{Store: m}, Tools: ft, ToolAudit: fa}), ft, fa, toks
}

const callPath = "/api/v1/agents/retail/lyon/edge/-/tools/get_logs/call"

func TestToolList(t *testing.T) {
	t.Parallel()
	h, ft, _, tok := toolsHub(t)
	rec := do(t, h, http.MethodGet, "/api/v1/agents/retail/lyon/edge/-/tools", bearer(tok["viewer"]))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"get_logs"`) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if !proto.Equal(ft.id, &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}) {
		t.Fatalf("identity = %v", ft.id)
	}
	// Outside the caller's fleets it is not found.
	if rec = do(t, h, http.MethodGet, "/api/v1/agents/retail/lyon/edge/-/tools", bearer(tok["laboperator"])); rec.Code != http.StatusNotFound {
		t.Fatalf("other fleet: %d", rec.Code)
	}
}

func TestToolCall(t *testing.T) {
	t.Parallel()
	h, ft, fa, tok := toolsHub(t)
	body := `{"arguments":{"namespace":"shop","pod":"web-1"},"timeout_seconds":5}`
	rec := doBody(t, h, http.MethodPost, callPath, body, bearer(tok["operator"]))
	if rec.Code != http.StatusOK {
		t.Fatalf("call: %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["untrusted"] != true || resp["is_error"] != false || resp["text"] != "1 line" || resp["result"] == nil {
		t.Fatalf("response = %v", resp)
	}
	if ft.tool != "get_logs" || ft.args["pod"] != "web-1" || ft.timeout != 5*time.Second {
		t.Fatalf("called %s %v %v", ft.tool, ft.args, ft.timeout)
	}
	a := fa.last()
	if a.Caller != "ana" || a.TokenID == "" || a.Tool != "get_logs" || a.Outcome != "ok" || a.ResultBytes != 17 ||
		a.Agent.GetSite() != "lyon" || !strings.Contains(string(a.Arguments), `"pod":"web-1"`) {
		t.Fatalf("audit = %+v", a)
	}

	// No body: no arguments, default timeout; an over-long timeout is capped.
	if rec = doBody(t, h, http.MethodPost, callPath, "", bearer(tok["operator"])); rec.Code != http.StatusOK || ft.timeout != defaultToolTimeout {
		t.Fatalf("no body: %d %v", rec.Code, ft.timeout)
	}
	for _, secs := range []string{"9999", "10000000000000"} {
		if rec = doBody(t, h, http.MethodPost, callPath, `{"timeout_seconds":`+secs+`}`, bearer(tok["operator"])); rec.Code != http.StatusOK || ft.timeout != maxToolTimeout {
			t.Fatalf("timeout %s: %d %v", secs, rec.Code, ft.timeout)
		}
	}
}

func TestToolCallAccessAndValidation(t *testing.T) {
	t.Parallel()
	h, _, fa, tok := toolsHub(t)
	tests := []struct {
		name, path, body, token string
		want                    int
	}{
		{"viewer may not call", callPath, "", "viewer", http.StatusForbidden},
		{"other fleet", callPath, "", "laboperator", http.StatusNotFound},
		{"unauthenticated", callPath, "", "", http.StatusUnauthorized},
		{"bad tool name", "/api/v1/agents/retail/lyon/edge/-/tools/Get-Logs/call", "", "operator", http.StatusBadRequest},
		{"bad identity", "/api/v1/agents/retail/Lyon/edge/-/tools/get_logs/call", "", "operator", http.StatusBadRequest},
		{"bad cluster", "/api/v1/agents/retail/lyon/e_dge/-/tools/get_logs/call", "", "operator", http.StatusBadRequest},
		{"no cluster or node", "/api/v1/agents/retail/lyon/-/-/tools/get_logs/call", "", "operator", http.StatusBadRequest},
		{"bad JSON", callPath, "{", "operator", http.StatusBadRequest},
		{"too large", callPath, `{"arguments":{"x":"` + strings.Repeat("a", maxToolArgsBytes) + `"}}`, "operator", http.StatusBadRequest},
	}
	for _, tc := range tests {
		hdr := map[string]string{}
		if tc.token != "" {
			hdr = bearer(tok[tc.token])
		}
		if rec := doBody(t, h, http.MethodPost, tc.path, tc.body, hdr); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	if len(fa.recs) != 0 {
		t.Fatalf("refused requests were audited: %d", len(fa.recs))
	}
}

func TestToolCallOutcomes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		result      ToolResult
		err         error
		wantCode    int
		wantOutcome string
	}{
		{"tool error", ToolResult{IsError: true, Text: "pods \"x\" not found"}, nil, http.StatusOK, "tool_error"},
		{"offline", ToolResult{}, fmt.Errorf("x: %w", ErrAgentOffline), http.StatusServiceUnavailable, "offline"},
		{"timeout", ToolResult{}, fmt.Errorf("x: %w", ErrToolTimeout), http.StatusGatewayTimeout, "timeout"},
		{"other", ToolResult{}, errors.New("stream closed"), http.StatusBadGateway, "error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, ft, fa, tok := toolsHub(t)
			ft.result, ft.err = tc.result, tc.err
			rec := doBody(t, h, http.MethodPost, callPath, "", bearer(tok["operator"]))
			if rec.Code != tc.wantCode {
				t.Fatalf("code %d %s, want %d", rec.Code, rec.Body.String(), tc.wantCode)
			}
			if a := fa.last(); a.Outcome != tc.wantOutcome {
				t.Fatalf("outcome %q, want %q", a.Outcome, tc.wantOutcome)
			}
		})
	}
	// Listing tools on an offline agent is 503 too.
	h, ft, _, tok := toolsHub(t)
	ft.err = ErrAgentOffline
	if rec := do(t, h, http.MethodGet, "/api/v1/agents/retail/lyon/edge/-/tools", bearer(tok["viewer"])); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("list offline: %d", rec.Code)
	}
}

func TestToolCallAuditFailureDoesNotFailTheCall(t *testing.T) {
	t.Parallel()
	h, _, fa, tok := toolsHub(t)
	fa.err = errors.New("database down")
	if rec := doBody(t, h, http.MethodPost, callPath, "", bearer(tok["operator"])); rec.Code != http.StatusOK {
		t.Fatalf("call with a failing audit: %d", rec.Code)
	}
}

func TestAuditArgs(t *testing.T) {
	t.Parallel()
	if got := string(auditArgs(nil)); got != "{}" {
		t.Fatalf("nil args = %s", got)
	}
	big := auditArgs(map[string]any{"q": strings.Repeat("x", maxAuditedArgs)})
	if len(big) > maxAuditedArgs || !strings.Contains(string(big), `"_truncated":true`) || !strings.Contains(string(big), `"q"`) {
		t.Fatalf("big args = %s", big)
	}
	if truncate("abcdef", 3) != "abc" || truncate("ab", 3) != "ab" {
		t.Fatal("truncate")
	}
	if got := truncate("aé", 2); got != "a" {
		t.Fatalf("truncate mid-character = %q", got)
	}
	if got := truncate("a\x00b\xffc", 10); got != "ab\uFFFDc" {
		t.Fatalf("truncate unsafe text = %q", got)
	}
}

func TestNoToolRoutesWithoutCaller(t *testing.T) {
	t.Parallel()
	h := New(Options{Auth: StaticToken{Token: "dev"}})
	if rec := doBody(t, h, http.MethodPost, callPath, "", bearer("dev")); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("tool route without a caller: %d", rec.Code)
	}
}

func TestAuditList(t *testing.T) {
	t.Parallel()
	h, _, fa, tok := toolsHub(t)
	rec := do(t, h, http.MethodGet, "/api/v1/audit/tool-calls?fleet=lab&site=bench&before=50&limit=2", bearer(tok["labadmin"]))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"next":"99"`) || !strings.Contains(rec.Body.String(), `"tool":"get_logs"`) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if q := fa.query; len(q.Fleets) != 1 || q.Fleets[0] != "lab" || q.Fleet != "lab" || q.Site != "bench" || q.BeforeID != 50 || q.Limit != 2 {
		t.Fatalf("query = %+v", q)
	}
	if rec = do(t, h, http.MethodGet, "/api/v1/audit/tool-calls", bearer(tok["admin"])); rec.Code != http.StatusOK || fa.query.Limit != 100 || fa.query.Fleets != nil {
		t.Fatalf("defaults: %d %+v", rec.Code, fa.query)
	}
	if rec = do(t, h, http.MethodGet, "/api/v1/audit/tool-calls?limit=1000", bearer(tok["admin"])); rec.Code != http.StatusOK || fa.query.Limit != 500 {
		t.Fatalf("large limit: %d %d", rec.Code, fa.query.Limit)
	}
	for path, want := range map[string]int{
		"/api/v1/audit/tool-calls?before=x":   http.StatusBadRequest,
		"/api/v1/audit/tool-calls?fleet=Bad!": http.StatusBadRequest,
		"/api/v1/audit/tool-calls?site=a_b":   http.StatusBadRequest,
	} {
		if rec = do(t, h, http.MethodGet, path, bearer(tok["admin"])); rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if rec = do(t, h, http.MethodGet, "/api/v1/audit/tool-calls", bearer(tok["operator"])); rec.Code != http.StatusForbidden {
		t.Fatalf("operator: %d", rec.Code)
	}
	fa.err = errors.New("db down")
	if rec = do(t, h, http.MethodGet, "/api/v1/audit/tool-calls", bearer(tok["admin"])); rec.Code != http.StatusInternalServerError {
		t.Fatalf("store error: %d", rec.Code)
	}
}
