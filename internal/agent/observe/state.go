// Package observe turns what the cluster agent sees into the observed state
// it reports (#23, ADR-0010): per-kind trimming and redaction of Kubernetes
// objects (kinds.go, redact.go) and the agent's State, which keeps the
// resources, their generation and state hash, batches changes into deltas,
// and serves snapshots. It does no I/O; the Kubernetes watches live in
// observe/k8s.
package observe

import (
	"cmp"
	"sort"
	"sync"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// MaxChunkBytes bounds one snapshot chunk's encoded resources (ADR-0007:
// frames stay well under 1 MiB).
const MaxChunkBytes = 512 << 10

type resKey struct {
	layer                             agentv1.Layer
	apiVersion, kind, namespace, name string
}

func keyOf(k *agentv1.ResourceKey) resKey {
	return resKey{k.GetLayer(), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName()}
}

// State is the agent's observed state. Changes accumulate until Flush turns
// them into one StateDelta at the next generation; Version and Snapshot
// always describe a generation the hub can hold (pending changes are not in
// the reported hash until flushed). Safe for concurrent use.
type State struct {
	mu        sync.Mutex
	resources map[resKey]*agentv1.Resource
	live      protocol.StateHash // hash of resources, pending changes included
	flushed   protocol.StateHash // hash at generation gen
	flushedRV map[resKey]string  // resource versions at generation gen
	gen       uint64
	pending   map[resKey]*agentv1.Change
	order     []resKey // pending keys in first-change order
}

// NewState returns an empty State at generation 0.
func NewState() *State {
	return &State{resources: map[resKey]*agentv1.Resource{}, pending: map[resKey]*agentv1.Change{}, flushedRV: map[resKey]string{}}
}

func (s *State) note(k resKey, c *agentv1.Change) {
	if _, ok := s.pending[k]; !ok {
		s.order = append(s.order, k)
	}
	s.pending[k] = c // the latest change for a key wins
}

// Upsert records a resource. It returns false, changing nothing, if the
// same version is already held.
func (s *State) Upsert(r *agentv1.Resource) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := keyOf(r.GetKey())
	if old, ok := s.resources[k]; ok {
		if old.GetResourceVersion() == r.GetResourceVersion() {
			return false
		}
		s.live.Remove(old.GetKey(), old.GetResourceVersion())
	}
	s.resources[k] = r
	s.live.Add(r.GetKey(), r.GetResourceVersion())
	s.note(k, &agentv1.Change{Op: agentv1.Change_OP_UPSERT, Resource: r})
	return true
}

// Delete removes a resource; false if it wasn't held.
func (s *State) Delete(key *agentv1.ResourceKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := keyOf(key)
	old, ok := s.resources[k]
	if !ok {
		return false
	}
	delete(s.resources, k)
	s.live.Remove(old.GetKey(), old.GetResourceVersion())
	s.note(k, &agentv1.Change{Op: agentv1.Change_OP_DELETE, Resource: &agentv1.Resource{
		Key: old.GetKey(), ResourceVersion: old.GetResourceVersion(),
	}})
	return true
}

// Flush returns pending changes as one delta at the next generation, or nil
// if there are none. A delta holds at most MaxChunkBytes of changes (frames
// stay under 1 MiB, ADR-0007); call Flush again until it returns nil.
func (s *State) Flush() *agentv1.StateDelta {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) == 0 {
		return nil
	}
	d := &agentv1.StateDelta{BaseGeneration: s.gen, Generation: s.gen + 1}
	size, n := 0, 0
	for _, k := range s.order {
		c := s.pending[k]
		cs := proto.Size(c)
		if n > 0 && size+cs > MaxChunkBytes {
			break
		}
		d.Changes = append(d.Changes, c)
		size += cs
		n++
		s.markFlushed(k, c)
		delete(s.pending, k)
	}
	s.order = s.order[n:]
	s.gen++
	return d
}

// markFlushed applies a change to the hash and versions at the flushed
// generation.
func (s *State) markFlushed(k resKey, c *agentv1.Change) {
	if old, ok := s.flushedRV[k]; ok {
		s.flushed.Remove(c.GetResource().GetKey(), old)
		delete(s.flushedRV, k)
	}
	if c.GetOp() == agentv1.Change_OP_UPSERT {
		rv := c.GetResource().GetResourceVersion()
		s.flushed.Add(c.GetResource().GetKey(), rv)
		s.flushedRV[k] = rv
	}
}

// advance moves to the next generation with every change included.
func (s *State) advance() {
	s.gen++
	s.flushed = s.live
	s.flushedRV = make(map[resKey]string, len(s.resources))
	for k, r := range s.resources {
		s.flushedRV[k] = r.GetResourceVersion()
	}
	s.pending = map[resKey]*agentv1.Change{}
	s.order = nil
}

// Version returns the generation and the hash of the state at it
// (tunnel.StateSource).
func (s *State) Version() (uint64, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen, s.flushed.Bytes()
}

// Snapshot returns the whole state in chunks of at most MaxChunkBytes, at a
// generation that includes every change so far (pending changes are folded
// in: the snapshot carries them, so no delta is needed for them).
func (s *State) Snapshot() (uint64, []byte, [][]*agentv1.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) > 0 {
		s.advance()
	}
	var chunks [][]*agentv1.Resource
	var cur []*agentv1.Resource
	size := 0
	for _, r := range s.resources {
		n := proto.Size(r)
		if len(cur) > 0 && size+n > MaxChunkBytes {
			chunks = append(chunks, cur)
			cur, size = nil, 0
		}
		cur = append(cur, r)
		size += n
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return s.gen, s.flushed.Bytes(), chunks
}

// Resources returns the held resources that match (all of them if match is
// nil), sorted by kind, namespace, name, apiVersion and layer (KeyLess),
// pending changes included. The resources are shared:
// callers must not modify them.
func (s *State) Resources(match func(*agentv1.ResourceKey) bool) []*agentv1.Resource {
	s.mu.Lock()
	out := make([]*agentv1.Resource, 0, len(s.resources))
	for _, r := range s.resources {
		if match == nil || match(r.GetKey()) {
			out = append(out, r)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return KeyLess(out[i].GetKey(), out[j].GetKey()) })
	return out
}

// KeyLess orders resource keys by kind, namespace, name, apiVersion, then
// layer: the order Resources returns, readable for people and stable for
// paging.
func KeyLess(a, b *agentv1.ResourceKey) bool {
	if c := cmp.Compare(a.GetKind(), b.GetKind()); c != 0 {
		return c < 0
	}
	if c := cmp.Compare(a.GetNamespace(), b.GetNamespace()); c != 0 {
		return c < 0
	}
	if c := cmp.Compare(a.GetName(), b.GetName()); c != 0 {
		return c < 0
	}
	if c := cmp.Compare(a.GetApiVersion(), b.GetApiVersion()); c != 0 {
		return c < 0
	}
	return a.GetLayer() < b.GetLayer()
}

// Len returns how many resources are held.
func (s *State) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.resources)
}

// SyncScope is Sync for one of several polled sources sharing the state
// (the node agent's OS and firmware inventories): only resources owns says
// belong to the source can be deleted.
func (s *State) SyncScope(owns func(*agentv1.ResourceKey) bool, rs []*agentv1.Resource, retain func(*agentv1.ResourceKey) bool) int {
	return s.Sync(rs, func(k *agentv1.ResourceKey) bool { return !owns(k) || (retain != nil && retain(k)) })
}

// Sync makes the state hold rs: new and changed resources are upserted, and
// any resource not in rs is deleted (a polled source, such as the node
// agent's OS inventory, reports everything each time), unless retain says to
// keep it (a section that couldn't be read this time). It returns how many
// resources changed.
func (s *State) Sync(rs []*agentv1.Resource, retain func(*agentv1.ResourceKey) bool) int {
	keep := make(map[resKey]bool, len(rs))
	changed := 0
	for _, r := range rs {
		keep[keyOf(r.GetKey())] = true
		if s.Upsert(r) {
			changed++
		}
	}
	s.mu.Lock()
	var gone []*agentv1.ResourceKey
	for k, r := range s.resources {
		if !keep[k] && (retain == nil || !retain(r.GetKey())) {
			gone = append(gone, r.GetKey())
		}
	}
	s.mu.Unlock()
	for _, k := range gone {
		if s.Delete(k) {
			changed++
		}
	}
	return changed
}
