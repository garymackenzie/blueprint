package sim

import (
	"sort"
	"sync"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// shared holds what many simulated agents report identically (a site
// profile's packages, units and firmware), so a big fleet keeps one copy
// and builds it once. Shared resources are never changed: a change replaces
// the agent's own entry.
type shared struct {
	mu   sync.Mutex
	res  map[string]sharedRes // by keyString + "\x00" + resource version
	memo map[string]any
}

type sharedRes struct {
	key string
	r   *agentv1.Resource
}

func newShared() *shared {
	return &shared{res: map[string]sharedRes{}, memo: map[string]any{}}
}

// intern returns r's key and the shared copy of r (r itself if it's the
// first). A nil shared shares nothing.
func (s *shared) intern(r *agentv1.Resource) (string, *agentv1.Resource) {
	k := keyString(r.GetKey())
	if s == nil {
		return k, r
	}
	id := k + "\x00" + r.GetResourceVersion()
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.res[id]; ok {
		return e.key, e.r
	}
	s.res[id] = sharedRes{k, r}
	return k, r
}

// baseSet is a set of resources several agents report identically (a
// profile's packages), held apart from each agent's own map: hundreds of
// entries per agent would otherwise cost more than the resources.
type baseSet struct {
	keys []string // keyString, sorted
	res  []*agentv1.Resource
	hash protocol.StateHash
}

// memo returns build()'s result for key, building it once. A nil shared
// builds it every time.
func memo[T any](s *shared, key string, build func() T) T {
	if s == nil {
		return build()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.memo[key].(T); ok {
		return v
	}
	v := build()
	s.memo[key] = v
	return v
}

func newBaseSet(rs []*agentv1.Resource) *baseSet {
	b := &baseSet{keys: make([]string, len(rs)), res: rs, hash: protocol.HashOf(rs)}
	for i, r := range rs {
		b.keys[i] = keyString(r.GetKey())
	}
	sort.Sort(b)
	return b
}

func (b *baseSet) Len() int {
	if b == nil {
		return 0
	}
	return len(b.keys)
}
func (b *baseSet) Less(i, j int) bool { return b.keys[i] < b.keys[j] }
func (b *baseSet) Swap(i, j int) {
	b.keys[i], b.keys[j] = b.keys[j], b.keys[i]
	b.res[i], b.res[j] = b.res[j], b.res[i]
}

// find returns the resource with key k, or nil.
func (b *baseSet) find(k string) *agentv1.Resource {
	if b == nil {
		return nil
	}
	if i := sort.SearchStrings(b.keys, k); i < len(b.keys) && b.keys[i] == k {
		return b.res[i]
	}
	return nil
}

// each visits every resource of the agent: its own, and the base set's
// that an own resource doesn't replace and an injection didn't remove.
func (a *Agent) each(visit func(key string, r *agentv1.Resource)) {
	for k, r := range a.resources {
		visit(k, r)
	}
	if a.base == nil {
		return
	}
	for i, k := range a.base.keys {
		if _, own := a.resources[k]; !own && !a.removed[k] {
			visit(k, a.base.res[i])
		}
	}
}

// get returns the agent's resource with key k, or nil.
func (a *Agent) get(k string) *agentv1.Resource {
	if r, ok := a.resources[k]; ok {
		return r
	}
	if a.removed[k] {
		return nil
	}
	return a.base.find(k)
}
