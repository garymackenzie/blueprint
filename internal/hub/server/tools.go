package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// Agent tools over MCP (ADR-0016): list an agent's tools (viewer) and call
// one (operator), within the caller's fleets. Every call is audited.

// ToolInfo describes one tool an agent exposes.
type ToolInfo struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	ReadOnly    bool   `json:"read_only"`
	InputSchema any    `json:"input_schema,omitempty"`
}

// ToolResult is a tool's answer.
type ToolResult struct {
	// IsError is set when the tool itself failed (bad arguments, a pod that
	// doesn't exist); Text then says why.
	IsError bool `json:"is_error"`
	// Result is the tool's structured content: cluster data, untrusted
	// (CLAUDE.md invariant 7).
	Result any    `json:"result,omitempty"`
	Text   string `json:"text,omitempty"`
	// Bytes is the size of the structured content.
	Bytes int `json:"-"`
}

// Errors a ToolCaller returns.
var (
	ErrAgentOffline = errors.New("agent is not connected")
	ErrToolTimeout  = errors.New("tool call timed out")
)

// ToolCaller lists and calls agents' tools (agentmcp.Client, adapted).
type ToolCaller interface {
	Tools(ctx context.Context, id *agentv1.Identity) ([]ToolInfo, error)
	Call(ctx context.Context, id *agentv1.Identity, tool string, args map[string]any, timeout time.Duration) (ToolResult, error)
}

// ToolCallRecord is one audited call.
type ToolCallRecord struct {
	At          time.Time
	Agent       *agentv1.Identity
	Tool        string
	Arguments   json.RawMessage
	Caller      string
	TokenID     string
	Outcome     string // ok | tool_error | offline | timeout | error
	Error       string
	Duration    time.Duration
	ResultBytes int
}

// ToolAudit records tool calls and lists them.
type ToolAudit interface {
	Record(ctx context.Context, rec ToolCallRecord) error
	List(ctx context.Context, q ToolCallQuery) ([]ToolCallView, error)
}

// ToolCallQuery selects audited calls, newest first.
type ToolCallQuery struct {
	Fleets      []string // the caller's scope (nil: all)
	Fleet, Site string
	BeforeID    int64
	Limit       int
}

// ToolCallView is an audited call as the API shows it.
type ToolCallView struct {
	ID          int64           `json:"id"`
	At          time.Time       `json:"at"`
	Fleet       string          `json:"fleet"`
	Site        string          `json:"site"`
	Cluster     string          `json:"cluster,omitempty"`
	Node        string          `json:"node,omitempty"`
	Tool        string          `json:"tool"`
	Arguments   json.RawMessage `json:"arguments"`
	Caller      string          `json:"caller"`
	Outcome     string          `json:"outcome"`
	Error       string          `json:"error,omitempty"`
	DurationMS  int64           `json:"duration_ms"`
	ResultBytes int             `json:"result_bytes"`
}

// Tool-call limits.
const (
	defaultToolTimeout = 30 * time.Second
	maxToolTimeout     = 2 * time.Minute
	maxToolArgsBytes   = 16 << 10
	maxAuditedArgs     = 2 << 10
)

var toolNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type toolHandlers struct {
	o Options
}

func registerToolRoutes(o Options, route func(string, http.Handler)) {
	if o.Tools == nil {
		return
	}
	h := toolHandlers{o: o}
	route("GET /api/v1/agents/{fleet}/{site}/{cluster}/{node}/tools", requireRole(o, rbac.Viewer, http.HandlerFunc(h.list)))
	route("POST /api/v1/agents/{fleet}/{site}/{cluster}/{node}/tools/{tool}/call", requireRole(o, rbac.Operator, http.HandlerFunc(h.call)))
	if o.ToolAudit != nil {
		route("GET /api/v1/audit/tool-calls", requireRole(o, rbac.Admin, http.HandlerFunc(h.auditList)))
	}
}

// auditList: GET /api/v1/audit/tool-calls?fleet=&site=&before=&limit= (admin,
// within the caller's fleets).
func (h toolHandlers) auditList(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	q := ToolCallQuery{Fleets: scopeOf(r).Fleets, Fleet: qs.Get("fleet"), Site: qs.Get("site")}
	if q.Fleet != "" && !identityLabelRE.MatchString(q.Fleet) || q.Site != "" && !identityLabelRE.MatchString(q.Site) {
		badRequest(w, "fleet and site must be DNS labels")
		return
	}
	if b := qs.Get("before"); b != "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			badRequest(w, "before must be a call id")
			return
		}
		q.BeforeID = n
	}
	q.Limit, _ = strconv.Atoi(qs.Get("limit"))
	if q.Limit <= 0 {
		q.Limit = 100
	}
	q.Limit = min(q.Limit, 500)
	calls, err := h.o.ToolAudit.List(r.Context(), q)
	if err != nil {
		h.o.Logger.ErrorContext(r.Context(), "listing tool calls", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if calls == nil {
		calls = []ToolCallView{}
	}
	next := ""
	if len(calls) == q.Limit {
		next = strconv.FormatInt(calls[len(calls)-1].ID, 10)
	}
	writeJSON(w, http.StatusOK, map[string]any{"calls": calls, "next": next})
}

// agentIdentity reads and validates the agent in the path; ok is false (and
// a response written) if it is malformed or outside the caller's fleets.
func agentIdentity(w http.ResponseWriter, r *http.Request) (*agentv1.Identity, bool) {
	fleet, site, cluster, node := agentPath(r)
	for _, part := range []string{fleet, site} {
		if !identityLabelRE.MatchString(part) {
			badRequest(w, "fleet and site must be DNS labels")
			return nil, false
		}
	}
	for _, part := range []string{cluster, node} {
		if part != "" && !identityLabelRE.MatchString(part) {
			badRequest(w, "cluster and node must be DNS labels, or - for none")
			return nil, false
		}
	}
	if cluster == "" && node == "" {
		badRequest(w, "give a cluster, a node or both")
		return nil, false
	}
	if !scopeOf(r).Sees(fleet) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return nil, false
	}
	return &agentv1.Identity{Fleet: fleet, Site: site, Cluster: cluster, Node: node}, true
}

func (h toolHandlers) list(w http.ResponseWriter, r *http.Request) {
	id, ok := agentIdentity(w, r)
	if !ok {
		return
	}
	tools, err := h.o.Tools.Tools(r.Context(), id)
	if err != nil {
		h.callFailed(w, r, err)
		return
	}
	if tools == nil {
		tools = []ToolInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": tools})
}

type callRequest struct {
	Arguments      map[string]any `json:"arguments"`
	TimeoutSeconds int            `json:"timeout_seconds"`
}

type callResponse struct {
	ToolResult
	// Untrusted marks the result as cluster data (CLAUDE.md invariant 7).
	Untrusted  bool  `json:"untrusted"`
	DurationMS int64 `json:"duration_ms"`
}

func (h toolHandlers) call(w http.ResponseWriter, r *http.Request) {
	id, ok := agentIdentity(w, r)
	if !ok {
		return
	}
	tool := r.PathValue("tool")
	if !toolNameRE.MatchString(tool) {
		badRequest(w, "tool names are lower-case letters, digits and _")
		return
	}
	var req callRequest
	body := http.MaxBytesReader(w, r.Body, maxToolArgsBytes)
	if err := json.NewDecoder(body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		badRequest(w, "body must be JSON: {\"arguments\": {...}, \"timeout_seconds\": n}")
		return
	}
	timeout := defaultToolTimeout
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(min(req.TimeoutSeconds, int(maxToolTimeout/time.Second))) * time.Second
	}
	// The server's write timeout is shorter than the longest call.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 10*time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.o.Logger.DebugContext(r.Context(), "extending the write deadline for a tool call", "err", err)
	}

	p, _ := PrincipalFrom(r.Context())
	rec := ToolCallRecord{At: time.Now().UTC(), Agent: id, Tool: tool, Arguments: auditArgs(req.Arguments), Caller: p.Name, TokenID: p.TokenID}
	start := time.Now()
	res, err := h.o.Tools.Call(r.Context(), id, tool, req.Arguments, timeout)
	rec.Duration = time.Since(start)
	rec.ResultBytes = res.Bytes
	switch {
	case err == nil && res.IsError:
		rec.Outcome, rec.Error = "tool_error", truncate(res.Text, 512)
	case err == nil:
		rec.Outcome = "ok"
	case errors.Is(err, ErrAgentOffline):
		rec.Outcome = "offline"
	case errors.Is(err, ErrToolTimeout):
		rec.Outcome = "timeout"
	default:
		rec.Outcome, rec.Error = "error", truncate(err.Error(), 512)
	}
	h.audit(r, rec)
	if err != nil {
		h.callFailed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, callResponse{ToolResult: res, Untrusted: true, DurationMS: rec.Duration.Milliseconds()})
}

// audit records a call. A failure to record is logged, not shown to the
// caller: the call already happened.
func (h toolHandlers) audit(r *http.Request, rec ToolCallRecord) {
	if h.o.ToolAudit == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := h.o.ToolAudit.Record(ctx, rec); err != nil {
		h.o.Logger.ErrorContext(r.Context(), "recording tool call", "tool", rec.Tool, "err", err)
	}
	h.o.Logger.InfoContext(r.Context(), "agent tool called", "tool", rec.Tool, "by", rec.Caller,
		"fleet", rec.Agent.GetFleet(), "site", rec.Agent.GetSite(), "cluster", rec.Agent.GetCluster(), "node", rec.Agent.GetNode(),
		"outcome", rec.Outcome, "took", rec.Duration.Round(time.Millisecond))
}

func (h toolHandlers) callFailed(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrAgentOffline):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent is not connected"})
	case errors.Is(err, ErrToolTimeout):
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "the agent didn't answer in time"})
	default:
		h.o.Logger.WarnContext(r.Context(), "agent tool request failed", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the agent couldn't be reached"})
	}
}

// auditArgs is the arguments as stored in the audit: JSON, capped.
func auditArgs(args map[string]any) json.RawMessage {
	if len(args) == 0 {
		return json.RawMessage(`{}`)
	}
	data, err := json.Marshal(args)
	if err != nil || len(data) > maxAuditedArgs {
		keys := make([]string, 0, len(args))
		for k := range args {
			keys = append(keys, k)
		}
		data, _ = json.Marshal(map[string]any{"_truncated": true, "_keys": keys}) //nolint:errchkjson // strings only
	}
	return data
}

// truncate makes s safe to store (valid UTF-8, no NUL: it may come from an
// agent) and at most about n bytes, cut on a character boundary.
func truncate(s string, n int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
