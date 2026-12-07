package sim

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Change is one injected change to what an agent reports (drift
// scenarios, #37): an edit of a reported resource, a new resource, or a
// resource removed. Exactly one of Edit, Add and Remove is set.
type Change struct {
	// Kind, Namespace and Name pick the resource (whatever its layer).
	Kind, Namespace, Name string
	// Edit changes the resource's decoded JSON body in place.
	Edit func(body map[string]any) error
	// Add reports a new resource with this key and body.
	Add *NewResource
	// Remove stops reporting the resource.
	Remove bool
}

// NewResource is a resource a Change adds.
type NewResource struct {
	Layer      agentv1.Layer
	APIVersion string
	Body       any
}

// ErrInjection means a change can't be applied or reverted.
var ErrInjection = errors.New("injection")

// injection is what Revert needs to undo one Inject: each touched key's
// own entry and tombstone as they were before.
type injection struct {
	id     string
	keys   []string
	before []prior
}

type prior struct {
	own     *agentv1.Resource // the agent's own entry; nil if none
	removed bool              // tombstoned over the base set
}

// Inject applies changes as one injection named id and returns the
// StateDelta frame to send. Nothing changes if any change fails. An id
// can't be injected twice before it is reverted.
func (a *Agent) Inject(id string, changes []Change) (*agentv1.Frame, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.ContainsFunc(a.journal, func(j injection) bool { return j.id == id }) {
		return nil, fmt.Errorf("%w: %s is already injected on %s", ErrInjection, id, simKey(a.identity))
	}
	j := injection{id: id}
	var out []*agentv1.Change
	for _, c := range changes {
		k, next, err := a.prepare(c)
		if err != nil {
			a.restore(j) // undo the changes already applied
			return nil, fmt.Errorf("%w: %s on %s: %w", ErrInjection, id, simKey(a.identity), err)
		}
		if !slices.Contains(j.keys, k) {
			j.keys = append(j.keys, k)
			j.before = append(j.before, prior{own: a.resources[k], removed: a.removed[k]})
		}
		out = append(out, a.set(k, next))
	}
	a.journal = append(a.journal, j)
	return a.deltaOf(out), nil
}

// prepare works out what change c makes: the key and the resource the
// agent reports afterwards (nil when removed).
func (a *Agent) prepare(c Change) (string, *agentv1.Resource, error) {
	cur := a.lookup(c.Kind, c.Namespace, c.Name)
	switch {
	case c.Add != nil:
		if cur != nil {
			return "", nil, fmt.Errorf("%s %s/%s is already reported", c.Kind, c.Namespace, c.Name)
		}
		return a.encode(c.Add.Layer, c.Add.APIVersion, c.Kind, c.Namespace, c.Name, c.Add.Body)
	case cur == nil:
		return "", nil, fmt.Errorf("%s %s/%s is not reported", c.Kind, c.Namespace, c.Name)
	case c.Remove:
		return keyString(cur.GetKey()), nil, nil
	case c.Edit != nil:
		var body map[string]any
		if err := json.Unmarshal(cur.GetJson(), &body); err != nil {
			return "", nil, fmt.Errorf("decoding %s %s: %w", c.Kind, c.Name, err)
		}
		if err := c.Edit(body); err != nil {
			return "", nil, fmt.Errorf("editing %s %s: %w", c.Kind, c.Name, err)
		}
		k := cur.GetKey()
		return a.encode(k.GetLayer(), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName(), body)
	}
	return "", nil, fmt.Errorf("%s %s: no edit, add or remove", c.Kind, c.Name)
}

func (a *Agent) encode(layer agentv1.Layer, apiVersion, kind, ns, name string, body any) (string, *agentv1.Resource, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return "", nil, fmt.Errorf("encoding %s %s: %w", kind, name, err)
	}
	r := resourceOf(&agentv1.ResourceKey{Layer: layer, ApiVersion: apiVersion, Kind: kind, Namespace: ns, Name: name}, b)
	return keyString(r.GetKey()), r, nil
}

// lookup finds a reported resource by kind, namespace and name.
func (a *Agent) lookup(kind, ns, name string) *agentv1.Resource {
	var found *agentv1.Resource
	a.each(func(_ string, r *agentv1.Resource) {
		if k := r.GetKey(); found == nil && k.GetKind() == kind && k.GetNamespace() == ns && k.GetName() == name {
			found = r
		}
	})
	return found
}

// set makes the agent report r under key k (nil: not at all) and returns
// the protocol change.
func (a *Agent) set(k string, r *agentv1.Resource) *agentv1.Change {
	if r != nil {
		delete(a.removed, k)
		a.resources[k] = r
		return &agentv1.Change{Op: agentv1.Change_OP_UPSERT, Resource: r}
	}
	gone := a.get(k)
	delete(a.resources, k)
	if a.base.find(k) != nil {
		a.removed[k] = true
	}
	return &agentv1.Change{Op: agentv1.Change_OP_DELETE, Resource: &agentv1.Resource{Key: gone.GetKey(), ResourceVersion: gone.GetResourceVersion()}}
}

// Revert undoes injection id, restoring each resource it touched to the
// exact bytes it had, so the state hash is what it was before (unless
// churn changed the same resource since). It returns the StateDelta to
// send. A later injection touching the same resources must be reverted
// first.
func (a *Agent) Revert(id string) (*agentv1.Frame, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.journal, func(j injection) bool { return j.id == id })
	if i < 0 {
		return nil, fmt.Errorf("%w: %s is not injected on %s", ErrInjection, id, simKey(a.identity))
	}
	j := a.journal[i]
	for _, later := range a.journal[i+1:] {
		for _, k := range later.keys {
			if slices.Contains(j.keys, k) {
				return nil, fmt.Errorf("%w: revert %s on %s first", ErrInjection, later.id, simKey(a.identity))
			}
		}
	}
	a.journal = slices.Delete(a.journal, i, i+1)
	return a.deltaOf(a.restore(j)), nil
}

// restore puts back j's keys as they were, returning the changes.
func (a *Agent) restore(j injection) []*agentv1.Change {
	var out []*agentv1.Change
	for n, k := range j.keys {
		p, cur := j.before[n], a.get(k)
		if p.own != nil {
			a.resources[k] = p.own
		} else {
			delete(a.resources, k)
		}
		if p.removed {
			a.removed[k] = true
		} else {
			delete(a.removed, k)
		}
		switch after := a.get(k); {
		case after != nil:
			out = append(out, &agentv1.Change{Op: agentv1.Change_OP_UPSERT, Resource: after})
		case cur != nil:
			out = append(out, &agentv1.Change{Op: agentv1.Change_OP_DELETE, Resource: &agentv1.Resource{Key: cur.GetKey(), ResourceVersion: cur.GetResourceVersion()}})
		}
	}
	return out
}

// Injected lists the injections not yet reverted, oldest first.
func (a *Agent) Injected() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.journal))
	for _, j := range a.journal {
		out = append(out, j.id)
	}
	return out
}

// deltaOf is one StateDelta carrying changes, at the next generation.
func (a *Agent) deltaOf(changes []*agentv1.Change) *agentv1.Frame {
	base := a.gen
	a.gen++
	return a.frame(func(f *agentv1.Frame) {
		f.Body = &agentv1.Frame_Delta{Delta: &agentv1.StateDelta{BaseGeneration: base, Generation: a.gen, Changes: changes}}
	})
}
