package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// Cluster agent tools that read beyond get_cluster_info.

// ResourcesInput is get_resources' input.
type ResourcesInput struct {
	Kind      string `json:"kind" jsonschema:"the kind, e.g. Pod, Deployment, Node, StorageClass, Volume (Longhorn), HelmChart; case-insensitive"`
	Namespace string `json:"namespace,omitempty" jsonschema:"only this namespace"`
	Name      string `json:"name,omitempty" jsonschema:"only names containing this text (case-insensitive)"`
	Labels    string `json:"labels,omitempty" jsonschema:"only resources with all these labels, e.g. app=web,tier=frontend"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous page"`
	Limit     int    `json:"limit,omitempty" jsonschema:"items per page, default 200, at most 1000"`
}

// ErrBadInput is a tool input the agent refuses.
var ErrBadInput = errors.New("invalid input")

// parseLabels parses "k=v,k2=v2" (equality only).
func parseLabels(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" || strings.ContainsAny(k+v, "!=()") {
			return nil, fmt.Errorf("%w: labels must look like key=value,key2=value2, got %q", ErrBadInput, part)
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out, nil
}

func hasLabels(body []byte, want map[string]string) bool {
	if len(want) == 0 {
		return true
	}
	var obj struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	for k, v := range want {
		if got, ok := obj.Metadata.Labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// ResourcesTool is get_resources: the cluster objects the agent watches,
// from its watch cache (no extra calls to Kubernetes), as reported to the
// hub (trimmed and redacted; Secrets are never watched).
func ResourcesTool(src Source) Tool {
	return Tool{Name: "get_resources", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{
			Name:  "get_resources",
			Title: "Cluster resources",
			Description: "Kubernetes objects of one kind as the agent currently sees them, filtered by namespace, name and labels, and paged. " +
				"Bodies are trimmed and redacted as reported to the hub; Secrets are never included. Read-only; answers from the agent's live watch.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		}, func(_ context.Context, _ *mcp.CallToolRequest, in ResourcesInput) (*mcp.CallToolResult, Page, error) {
			if strings.TrimSpace(in.Kind) == "" {
				return nil, Page{}, fmt.Errorf("%w: kind is required", ErrBadInput)
			}
			labels, err := parseLabels(in.Labels)
			if err != nil {
				return nil, Page{}, err
			}
			name := strings.ToLower(in.Name)
			rs := src.Resources(func(k *agentv1.ResourceKey) bool {
				return strings.EqualFold(k.GetKind(), in.Kind) &&
					(in.Namespace == "" || k.GetNamespace() == in.Namespace) &&
					(name == "" || strings.Contains(strings.ToLower(k.GetName()), name))
			})
			if len(labels) > 0 {
				kept := rs[:0:0]
				for _, r := range rs {
					if hasLabels(r.GetJson(), labels) {
						kept = append(kept, r)
					}
				}
				rs = kept
			}
			p, err := page(rs, in.Cursor, in.Limit)
			if err != nil {
				return nil, Page{}, err
			}
			return summary("%d of %d %s", len(p.Items), p.Total, in.Kind), p, nil
		})
	}}
}

// EventLister lists Kubernetes events live (the agent doesn't watch them:
// they are too many), page by page, passing each to visit, until all are
// seen or max have been; it reports whether it saw them all.
// fieldSelector is built by the tool from validated input.
type EventLister interface {
	ListEvents(ctx context.Context, namespace, fieldSelector string, max int, visit func(map[string]any)) (complete bool, err error)
}

// EventsInput is get_events' input.
type EventsInput struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"only this namespace (default: all)"`
	Kind      string `json:"kind,omitempty" jsonschema:"only events about objects of this kind, e.g. Pod"`
	Name      string `json:"name,omitempty" jsonschema:"only events about the object with this name"`
	Type      string `json:"type,omitempty" jsonschema:"Warning or Normal (default: both)"`
	Limit     int    `json:"limit,omitempty" jsonschema:"most recent events to return, default 50, at most 200"`
}

// Event is one event in get_events' result.
type Event struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	// Object is what the event is about: Kind namespace/name.
	Object string    `json:"object"`
	Count  int64     `json:"count"`
	First  time.Time `json:"first,omitzero"`
	Last   time.Time `json:"last,omitzero"`
	Source string    `json:"source,omitempty"`
}

// Events is get_events' result.
type Events struct {
	Events []Event `json:"events"`
	// Matched is how many matching events were looked at (the result keeps
	// the most recent).
	Matched int `json:"matched"`
	// Incomplete is set when more events matched than the agent looks at in
	// one call (narrow the filters), or the result reached its size budget.
	Incomplete bool `json:"incomplete,omitempty"`
}

// Event limits.
const (
	defaultEvents = 50
	maxEvents     = 200
	// scanEvents bounds how many events are looked at to pick the most
	// recent from (the API returns them in name order, not by time). They
	// are fetched a page at a time and only the most recent are kept.
	scanEvents     = 10000
	maxEventLength = 2048
	eventOverhead  = 512 // JSON beyond the message, for the size budget
)

var (
	dnsName  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	kindName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,62}$`)
)

// EventsTool is get_events, for the cluster agent.
func EventsTool(lister EventLister) Tool {
	return Tool{Name: "get_events", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{
			Name:  "get_events",
			Title: "Cluster events",
			Description: "Recent Kubernetes events, most recent first, filtered by namespace, the object they are about and type (Warning or Normal). " +
				"Messages are redacted on the agent. Read-only.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in EventsInput) (*mcp.CallToolResult, Events, error) {
			sel, err := eventSelector(in)
			if err != nil {
				return nil, Events{}, err
			}
			limit := in.Limit
			if limit <= 0 {
				limit = defaultEvents
			}
			recent := newRecentEvents(min(limit, maxEvents))
			complete, err := lister.ListEvents(ctx, in.Namespace, sel, scanEvents, recent.add)
			if err != nil {
				return nil, Events{}, fmt.Errorf("listing events: %w", err)
			}
			out := recent.result()
			out.Incomplete = out.Incomplete || !complete
			return summary("%d of %d events", len(out.Events), out.Matched), out, nil
		})
	}}
}

// eventSelector validates in and builds its field selector.
func eventSelector(in EventsInput) (string, error) {
	if in.Namespace != "" && !dnsName.MatchString(in.Namespace) {
		return "", fmt.Errorf("%w: namespace %q", ErrBadInput, in.Namespace)
	}
	if in.Name != "" && !dnsName.MatchString(in.Name) {
		return "", fmt.Errorf("%w: name %q", ErrBadInput, in.Name)
	}
	if in.Kind != "" && !kindName.MatchString(in.Kind) {
		return "", fmt.Errorf("%w: kind %q", ErrBadInput, in.Kind)
	}
	if in.Type != "" && in.Type != "Warning" && in.Type != "Normal" {
		return "", fmt.Errorf("%w: type must be Warning or Normal", ErrBadInput)
	}
	var sel []string
	for field, v := range map[string]string{"involvedObject.kind": in.Kind, "involvedObject.name": in.Name, "type": in.Type} {
		if v != "" {
			sel = append(sel, field+"="+v)
		}
	}
	sort.Strings(sel)
	return strings.Join(sel, ","), nil
}

// recentEvents keeps the most recent events seen, a bounded number of them,
// so memory doesn't grow with the cluster's events.
type recentEvents struct {
	keep    int
	events  []Event // sorted, most recent first
	matched int
}

func newRecentEvents(keep int) *recentEvents { return &recentEvents{keep: keep} }

func (r *recentEvents) add(obj map[string]any) {
	r.matched++
	e := toEvent(obj)
	i := sort.Search(len(r.events), func(i int) bool { return e.Last.After(r.events[i].Last) })
	if i >= r.keep {
		return
	}
	r.events = slices.Insert(r.events, i, e)
	if len(r.events) > r.keep {
		r.events = r.events[:r.keep]
	}
}

// result returns the events kept, within the result budget.
func (r *recentEvents) result() Events {
	out := Events{Events: []Event{}, Matched: r.matched}
	used := 0
	for _, e := range r.events {
		// Escaping can grow a message up to 6x; budget for the worst.
		size := 6*len(e.Message) + eventOverhead
		if used+size > mcptunnel.ResultBudget {
			out.Incomplete = true
			break
		}
		out.Events = append(out.Events, e)
		used += size
	}
	return out
}

// toEvent trims a core/v1 Event, redacting its message.
func toEvent(obj map[string]any) Event {
	str := func(path ...string) string {
		var cur any = obj
		for _, p := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return ""
			}
			cur = m[p]
		}
		s, _ := cur.(string)
		return s
	}
	when := func(path ...string) time.Time {
		t, _ := time.Parse(time.RFC3339, str(path...))
		return t
	}
	e := Event{
		Type: str("type"), Reason: str("reason"),
		Object: strings.TrimSpace(str("involvedObject", "kind") + " " + strings.TrimPrefix(str("involvedObject", "namespace")+"/"+str("involvedObject", "name"), "/")),
		First:  when("firstTimestamp"), Last: when("lastTimestamp"),
		Source: str("source", "component"),
	}
	if e.Source == "" {
		e.Source = str("reportingComponent")
	}
	// events.k8s.io-style events carry eventTime (when the series began)
	// and series.lastObservedTime instead.
	eventTime, _ := time.Parse(time.RFC3339Nano, str("eventTime"))
	if e.Last.IsZero() {
		e.Last = when("series", "lastObservedTime")
	}
	if e.Last.IsZero() {
		e.Last = eventTime
	}
	if e.First.IsZero() {
		e.First = eventTime
	}
	if e.First.IsZero() {
		e.First = e.Last
	}
	e.Count = number(obj["count"])
	if series, ok := obj["series"].(map[string]any); ok && e.Count == 0 {
		e.Count = number(series["count"])
	}
	if e.Count == 0 {
		e.Count = 1
	}
	msg := observe.RedactText(str("message"))
	if len(msg) > maxEventLength {
		msg = strings.ToValidUTF8(msg[:maxEventLength], "") + "…"
	}
	e.Message = msg
	return e
}

// number reads a count decoded as int64 (Kubernetes clients) or float64
// (encoding/json).
func number(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
