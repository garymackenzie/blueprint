package scenario

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// role is an agent's role in a scenario: "cluster" or its node name.
func role(a *sim.Agent) string {
	if n := a.Identity().GetNode(); n != "" {
		return n
	}
	return "cluster"
}

// changes is s's simulator changes, by agent role.
func (s *Scenario) changes() map[string][]sim.Change {
	out := map[string][]sim.Change{}
	for _, c := range s.Inject.Sim {
		var ch sim.Change
		switch {
		case c.Edit != nil:
			set := c.Edit.Set
			ch = sim.Change{Kind: c.Edit.Kind, Namespace: c.Edit.Namespace, Name: c.Edit.Name, Edit: func(body map[string]any) error {
				for _, p := range slices.Sorted(maps.Keys(set)) {
					path, err := desired.ParsePath(p)
					if err != nil {
						return err
					}
					if err := setPath(body, path, set[p]); err != nil {
						return fmt.Errorf("%s: %w", p, err)
					}
				}
				return nil
			}}
		case c.Add != nil:
			l, _ := c.Add.Layer.Number()
			ch = sim.Change{Kind: c.Add.Kind, Namespace: c.Add.Namespace, Name: c.Add.Name, Add: &sim.NewResource{
				Layer: agentv1.Layer(l), APIVersion: c.Add.APIVersion, Body: c.Add.Body,
			}}
		case c.Remove != nil:
			ch = sim.Change{Kind: c.Remove.Kind, Namespace: c.Remove.Namespace, Name: c.Remove.Name, Remove: true}
		}
		out[c.Agent] = append(out[c.Agent], ch)
	}
	return out
}

// InjectSim injects s on a site's simulated agents and returns the frames
// to send (through sim.Runner.Apply). If an agent fails, those already
// injected are reverted and nothing is to be sent.
func InjectSim(s *Scenario, agents []*sim.Agent) ([]*agentv1.Frame, error) {
	byRole := map[string]*sim.Agent{}
	for _, a := range agents {
		byRole[role(a)] = a
	}
	changes := s.changes()
	var done []*sim.Agent
	var frames []*agentv1.Frame
	for _, r := range slices.Sorted(maps.Keys(changes)) {
		a := byRole[r]
		var err error
		var f *agentv1.Frame
		if a == nil {
			err = fmt.Errorf("the site has no %s agent", r)
		} else {
			f, err = a.Inject(s.ID, changes[r])
		}
		if err != nil {
			for _, d := range done {
				_, _ = d.Revert(s.ID) // just injected: can't fail
			}
			return nil, fmt.Errorf("injecting %s: %w", s.ID, err)
		}
		done, frames = append(done, a), append(frames, f)
	}
	return frames, nil
}

// RevertSim reverts s on every agent of a site it is injected on and
// returns the frames to send.
func RevertSim(s *Scenario, agents []*sim.Agent) ([]*agentv1.Frame, error) {
	var frames []*agentv1.Frame
	var errs []error
	for _, a := range agents {
		if !slices.Contains(a.Injected(), s.ID) {
			continue
		}
		f, err := a.Revert(s.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		frames = append(frames, f)
	}
	if len(frames) == 0 && len(errs) == 0 {
		return nil, fmt.Errorf("%w: %s is not injected here", sim.ErrInjection, s.ID)
	}
	return frames, errors.Join(errs...)
}

// setPath sets body's field at p to v, creating maps on the way; a nil v
// deletes it. A segment "key=value" picks the list element whose key is
// value, a number picks by index.
func setPath(body map[string]any, p desired.Path, v any) error {
	var cur any = body
	for i, seg := range p {
		last := i == len(p)-1
		switch node := cur.(type) {
		case map[string]any:
			if last {
				if v == nil {
					delete(node, seg)
				} else {
					node[seg] = v
				}
				return nil
			}
			next, ok := node[seg]
			if !ok || next == nil {
				next = map[string]any{}
				node[seg] = next
			}
			cur = next
		case []any:
			j := pick(node, seg)
			if j < 0 {
				return fmt.Errorf("no list element %q", seg)
			}
			if last {
				return fmt.Errorf("can't replace list element %q", seg)
			}
			cur = node[j]
		default:
			return fmt.Errorf("%q is not an object or list", strings.Join(p[:i], "."))
		}
	}
	return nil
}

// pick is the index of list's element seg selects, or -1.
func pick(list []any, seg string) int {
	if k, val, ok := strings.Cut(seg, "="); ok {
		return slices.IndexFunc(list, func(e any) bool {
			m, isMap := e.(map[string]any)
			return isMap && fmt.Sprint(m[k]) == val
		})
	}
	if n, err := strconv.Atoi(seg); err == nil && n >= 0 && n < len(list) {
		return n
	}
	return -1
}
