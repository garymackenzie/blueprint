package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Agent tools (ADR-0016): bp agent tools / bp agent call, and the audit.

// agentAPIPath turns FLEET/SITE/CLUSTER or FLEET/SITE/CLUSTER/NODE ("-"
// for no cluster) into the API's agent path.
func agentAPIPath(arg string) (string, error) {
	const what = "FLEET/SITE/CLUSTER (cluster agent) or FLEET/SITE/CLUSTER/NODE (node agent; - for no cluster)"
	p := strings.Split(arg, "/")
	if len(p) == 3 {
		p = append(p, "-")
	}
	if len(p) != 4 {
		return "", fmt.Errorf("%w: expected %s", ErrUsage, what)
	}
	for i, s := range p {
		if s == "" || (i < 2 && s == "-") {
			return "", fmt.Errorf("%w: expected %s", ErrUsage, what)
		}
	}
	if p[2] == "-" && p[3] == "-" {
		return "", fmt.Errorf("%w: expected %s", ErrUsage, what)
	}
	for i := range p {
		p[i] = url.PathEscape(p[i])
	}
	return "/api/v1/agents/" + strings.Join(p, "/"), nil
}

type toolView struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	ReadOnly    bool   `json:"read_only"`
	InputSchema any    `json:"input_schema"`
}

// agentTools: bp agent tools AGENT [-o json]
func agentTools(e env, args []string) error {
	fs := flag.NewFlagSet("agent tools", flag.ContinueOnError)
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	base, err := agentAPIPath(pos[0])
	if err != nil {
		return err
	}
	var resp struct {
		Tools []toolView `json:"tools"`
	}
	if err = e.hub.do(e.ctx, http.MethodGet, base+"/tools", nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp)
	}
	rows := make([][]string, 0, len(resp.Tools))
	for _, t := range resp.Tools {
		access := "read-write"
		if t.ReadOnly {
			access = "read-only"
		}
		rows = append(rows, []string{t.Name, access, firstSentence(t.Description)})
	}
	return table(e.out, "TOOL\tACCESS\tDESCRIPTION", rows)
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

// toolArg turns key=value into an argument: numbers, true/false and JSON
// arrays or objects are typed; anything else, or a quoted value
// (key="123"), is a string.
func toolArg(kv string) (string, any, error) {
	k, v, ok := strings.Cut(kv, "=")
	if !ok || k == "" {
		return "", nil, fmt.Errorf("%w: arguments look like key=value, got %q", ErrUsage, kv)
	}
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return k, v[1 : len(v)-1], nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return k, n, nil
	}
	if b, err := strconv.ParseBool(v); err == nil && (v == "true" || v == "false") {
		return k, b, nil
	}
	if strings.HasPrefix(v, "[") || strings.HasPrefix(v, "{") {
		var j any
		if json.Unmarshal([]byte(v), &j) == nil {
			return k, j, nil
		}
	}
	return k, v, nil
}

type callView struct {
	IsError    bool   `json:"is_error"`
	Result     any    `json:"result"`
	Text       string `json:"text"`
	Untrusted  bool   `json:"untrusted"`
	DurationMS int64  `json:"duration_ms"`
}

// agentCall: bp agent call AGENT TOOL [key=value ...] [--timeout 30s] [-o json]
func agentCall(e env, args []string) error {
	fs := flag.NewFlagSet("agent call", flag.ContinueOnError)
	o := outputFlag(fs)
	timeout := fs.Duration("timeout", 30*time.Second, "")
	pos, err := parseAtLeast(fs, args, 2)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	if *timeout <= 0 || *timeout > 2*time.Minute {
		return fmt.Errorf("%w: --timeout must be between 1s and 2m", ErrUsage)
	}
	base, err := agentAPIPath(pos[0])
	if err != nil {
		return err
	}
	toolArgs := map[string]any{}
	for _, kv := range pos[2:] {
		k, v, argErr := toolArg(kv)
		if argErr != nil {
			return argErr
		}
		toolArgs[k] = v
	}
	req := map[string]any{"arguments": toolArgs, "timeout_seconds": int(math.Ceil(timeout.Seconds()))}
	var resp callView
	if err = e.hub.callLong(e, http.MethodPost, base+"/tools/"+url.PathEscape(pos[1])+"/call", req, &resp, *timeout); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp)
	}
	if resp.IsError {
		return fmt.Errorf("%w: the tool failed: %s", ErrHub, terminalSafe(resp.Text))
	}
	// Log lines print as text (made safe for the terminal: they are cluster
	// data); other results as JSON, which escapes control characters.
	if m, ok := resp.Result.(map[string]any); ok {
		if lines, ok := m["lines"].([]any); ok {
			for _, l := range lines {
				if _, err := fmt.Fprintln(e.out, terminalSafe(fmt.Sprint(l))); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return printJSON(e.out, resp.Result)
}

// terminalSafe shows control characters (other than tab) as \xNN or \uNNNN,
// so untrusted text can't drive the terminal (escape sequences, OSC 52
// clipboard writes) or visually reorder a line with Unicode bidirectional
// controls.
func terminalSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", r)
		case r >= 0x80 && r < 0xa0, r == 0x2028, r == 0x2029, isBidiControl(r):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isBidiControl reports whether r is a Unicode bidirectional formatting
// character: ALM, LRM/RLM, the embeddings and overrides (LRE, RLE, PDF, LRO,
// RLO) and the isolates (LRI, RLI, FSI, PDI).
func isBidiControl(r rune) bool {
	switch {
	case r == 0x061c, r == 0x200e, r == 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// clip shortens s to at most n runes, marking the cut with "...".
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-3]) + "..."
}

// callLong is do with a client timeout that outlasts the tool call.
func (c *client) callLong(e env, method, path string, body, out any, timeout time.Duration) error {
	long := *c
	long.http = &http.Client{Timeout: timeout + 15*time.Second}
	if c.http != nil {
		long.http.Transport = c.http.Transport
	}
	return long.do(e.ctx, method, path, body, out)
}

// parseAtLeast is parse for commands with a variable number of arguments.
func parseAtLeast(fs *flag.FlagSet, args []string, min int) ([]string, error) {
	pos, err := parse(fs, args, -1)
	if err != nil {
		return nil, err
	}
	if len(pos) < min {
		return nil, fmt.Errorf("%w: %s expects at least %d arguments, got %d", ErrUsage, fs.Name(), min, len(pos))
	}
	return pos, nil
}

type toolCallView struct {
	ID          int64           `json:"id"`
	At          time.Time       `json:"at"`
	Fleet       string          `json:"fleet"`
	Site        string          `json:"site"`
	Cluster     string          `json:"cluster"`
	Node        string          `json:"node"`
	Tool        string          `json:"tool"`
	Arguments   json.RawMessage `json:"arguments"`
	Caller      string          `json:"caller"`
	Outcome     string          `json:"outcome"`
	Error       string          `json:"error"`
	DurationMS  int64           `json:"duration_ms"`
	ResultBytes int             `json:"result_bytes"`
}

// auditToolCalls: bp audit tool-calls [--fleet F] [--site S] [--limit 50] [-o json]
func auditToolCalls(e env, args []string) error {
	fs := flag.NewFlagSet("audit tool-calls", flag.ContinueOnError)
	o := outputFlag(fs)
	fleet := fs.String("fleet", "", "")
	site := fs.String("site", "", "")
	limit := fs.Int("limit", 50, "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := checkOutput(*o); err != nil {
		return err
	}
	q := url.Values{"limit": {strconv.Itoa(*limit)}}
	if *fleet != "" {
		q.Set("fleet", *fleet)
	}
	if *site != "" {
		q.Set("site", *site)
	}
	var resp struct {
		Calls []toolCallView `json:"calls"`
		Next  string         `json:"next"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/audit/tool-calls?"+q.Encode(), nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp)
	}
	rows := make([][]string, 0, len(resp.Calls))
	for _, c := range resp.Calls {
		agent := c.Cluster
		if c.Node != "" {
			agent = strings.Trim(c.Cluster+"/"+c.Node, "/")
		}
		at := c.At
		rows = append(rows, []string{
			e.ago(&at), c.Caller, c.Fleet + "/" + c.Site + "/" + agent, c.Tool, argSummary(c.Arguments), outcome(c), strconv.FormatInt(c.DurationMS, 10) + "ms",
		})
	}
	return table(e.out, "WHEN\tWHO\tAGENT\tTOOL\tARGUMENTS\tOUTCOME\tTOOK", rows)
}

func argSummary(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return terminalSafe(clip(strings.Join(parts, " "), 60))
}

func outcome(c toolCallView) string {
	if c.Error != "" {
		return c.Outcome + ": " + terminalSafe(clip(c.Error, 40))
	}
	return c.Outcome
}
