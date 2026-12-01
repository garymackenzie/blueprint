package tools

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// Source is the agent's observed state (observe.State): tools answer from
// it, without calling Kubernetes or the host again.
type Source interface {
	Resources(match func(*agentv1.ResourceKey) bool) []*agentv1.Resource
}

// Paging limits.
const (
	DefaultLimit = 200
	MaxLimit     = 1000
	// itemOverhead approximates an item's JSON beyond its body (key fields,
	// punctuation), for the result budget.
	itemOverhead = 256
)

// ErrBadCursor is returned for a cursor the agent didn't produce.
var ErrBadCursor = errors.New("invalid cursor: pass back nextCursor from the previous page unchanged")

// Item is one resource in a tool result.
type Item struct {
	Kind            string `json:"kind"`
	APIVersion      string `json:"apiVersion,omitempty"`
	Namespace       string `json:"namespace,omitempty"`
	Name            string `json:"name"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// Body is the resource as the agent reports it to the hub (redacted).
	Body any `json:"body,omitempty"`
	// Truncated is set when the body alone was larger than a result may be,
	// so it was left out.
	Truncated bool `json:"truncated,omitempty"`
}

// Page is one page of resources.
type Page struct {
	Items []Item `json:"items"`
	// Total is how many resources matched, across all pages.
	Total int `json:"total"`
	// NextCursor, when set, fetches the next page.
	NextCursor string `json:"nextCursor,omitempty"`
}

// cursorKey is what a cursor encodes: the last key returned.
type cursorKey struct {
	Layer      int32  `json:"l"`
	Kind       string `json:"k"`
	APIVersion string `json:"a,omitempty"`
	Namespace  string `json:"ns,omitempty"`
	Name       string `json:"n"`
}

func encodeCursor(k *agentv1.ResourceKey) string {
	data, _ := json.Marshal(cursorKey{ //nolint:errchkjson // plain strings and an int: cannot fail
		Layer: int32(k.GetLayer()), Kind: k.GetKind(), APIVersion: k.GetApiVersion(), Namespace: k.GetNamespace(), Name: k.GetName(),
	})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCursor(s string) (*agentv1.ResourceKey, error) {
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, ErrBadCursor
	}
	var c cursorKey
	if json.Unmarshal(data, &c) != nil || c.Kind == "" {
		return nil, ErrBadCursor
	}
	return &agentv1.ResourceKey{
		Layer: agentv1.Layer(c.Layer), Kind: c.Kind, ApiVersion: c.APIVersion, Namespace: c.Namespace, Name: c.Name,
	}, nil
}

// page returns up to limit of rs (sorted by observe.KeyLess) after cursor,
// within mcptunnel.ResultBudget bytes.
func page(rs []*agentv1.Resource, cursor string, limit int) (Page, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	start := 0
	if cursor != "" {
		after, err := decodeCursor(cursor)
		if err != nil {
			return Page{}, err
		}
		start = sort.Search(len(rs), func(i int) bool { return observe.KeyLess(after, rs[i].GetKey()) })
	}
	p := Page{Items: []Item{}, Total: len(rs)}
	used := 0
	for i := start; i < len(rs); i++ {
		r := rs[i]
		size := len(r.GetJson()) + itemOverhead
		tooBig := size > mcptunnel.ResultBudget // listed without its body
		if tooBig {
			size = itemOverhead
		}
		if len(p.Items) == limit || (len(p.Items) > 0 && used+size > mcptunnel.ResultBudget) {
			p.NextCursor = encodeCursor(rs[i-1].GetKey())
			break
		}
		it := Item{
			Kind: r.GetKey().GetKind(), APIVersion: r.GetKey().GetApiVersion(), Namespace: r.GetKey().GetNamespace(),
			Name: r.GetKey().GetName(), ResourceVersion: r.GetResourceVersion(), Truncated: tooBig,
		}
		if !tooBig && json.Unmarshal(r.GetJson(), &it.Body) != nil {
			it.Body, it.Truncated = nil, true // not JSON: never expected from the agent's own state
		}
		p.Items = append(p.Items, it)
		used += size
	}
	return p, nil
}
