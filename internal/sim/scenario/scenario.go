// Package scenario is the seeded drift scenario catalogue (#37, ADR-0028):
// known faults, one or more per layer, that can be switched on in a
// simulated or real dev site and switched off again, each with the exact
// drift report entries it must produce.
//
// It holds the scenario types, a strict loader, site selection, the
// simulator applier and the report matcher. It imports no hub code: the
// matcher decodes a report's JSON (the API contract) into its own types,
// so bp-sim can use the package and P3's planner suite can import it.
// Nothing here calls a model (CLAUDE.md invariant 1), and injected values
// are compared as data, never interpreted (invariant 7).
package scenario

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// APIVersion is the catalogue format's version. P3 builds on the format,
// so an incompatible change needs a new version.
const APIVersion = "scenarios.blueprint.dev/v1alpha1"

// Document kinds.
const (
	KindScenario = "DriftScenario"
	KindClean    = "CleanFleet"
)

// Layer is a drift layer by its desired-state section name, as the hub's
// API names it (?layer=).
type Layer string

// layers maps names to the report's layer numbers (desired.Layer).
var layers = map[Layer]desired.Layer{
	"firmware": desired.LayerFirmware, "os": desired.LayerOS, "kubernetes": desired.LayerKubernetes,
	"cni-csi": desired.LayerCNICSI, "operators": desired.LayerOperators, "workloads": desired.LayerWorkloads,
}

// Number is the layer's number in a report, false if l isn't a layer.
func (l Layer) Number() (desired.Layer, bool) {
	n, ok := layers[l]
	return n, ok
}

// Scenario is one seeded fault.
type Scenario struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Title      string `json:"title"`
	// Layer is the layer the fault belongs to, for the catalogue.
	Layer Layer  `json:"layer"`
	Notes string `json:"notes,omitempty"`
	// Sites says which simulated sites it is injected on.
	Sites Sites `json:"sites"`
	// Inject is how it is injected on a simulated site.
	Inject Inject `json:"inject"`
	// Expect is what a simulated site's report must then show.
	Expect Expect `json:"expect"`
	// Real is how it is injected on a real k3d site of the dev fleet, if
	// it can be.
	Real *Real `json:"real,omitempty"`
}

// Sites picks sites by their labels.
type Sites struct {
	Profile  map[string]string `json:"profile"`
	MinNodes int               `json:"minNodes,omitempty"`
	// Count is how many sites, all of the same profile, so their drift
	// can be compared (default 2).
	Count int `json:"count,omitempty"`
}

// Inject is a scenario's changes to simulated agents.
type Inject struct {
	Sim []SimChange `json:"sim"`
}

// SimChange is one change to one simulated agent: exactly one of Edit,
// Add and Remove.
type SimChange struct {
	// Agent is "cluster" or "node-N".
	Agent  string `json:"agent"`
	Edit   *Edit  `json:"edit,omitempty"`
	Add    *Add   `json:"add,omitempty"`
	Remove *Ref   `json:"remove,omitempty"`
}

// Ref names a reported resource.
type Ref struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// Edit sets fields of a reported resource's body: path (a desired-state
// style path, "spec.template.spec.containers[name=pos].image") to value;
// a null value deletes the field.
type Edit struct {
	Ref
	Set map[string]any `json:"set"`
}

// Add reports a new resource, under the layer and API version the agent
// would report it.
type Add struct {
	Ref
	Layer      Layer          `json:"layer"`
	APIVersion string         `json:"apiVersion"`
	Body       map[string]any `json:"body"`
}

// Real is a scenario's variant for a real k3d site (labelled
// source=real), which runs only the cluster agent.
type Real struct {
	Steps  []RealStep `json:"steps"`
	Expect Expect     `json:"expect"`
}

// RealStep is one kubectl command and its inverse, as argument lists:
// never a shell string. The runner adds --context, so steps can't.
type RealStep struct {
	Run    []string `json:"run"`
	Revert []string `json:"revert"`
}

// Expect is what a site's report must show besides its clean unknowns.
type Expect struct {
	// Entries is the exact set of drifted, missing and unexpected entries.
	Entries []Entry `json:"entries"`
	// Invariants lists the rules that must fail; every other must not.
	Invariants []string `json:"invariants"`
}

// Entry is one expected report entry. Expected, Actual, From and Reason
// are compared when set.
type Entry struct {
	Layer Layer  `json:"layer"`
	State string `json:"state"`
	// Agent is "cluster", "node-N", "" (an entry about no agent: the
	// target has none of that mode) or, in the clean list, "each-node".
	Agent     string          `json:"agent"`
	Kind      string          `json:"kind,omitempty"`
	Namespace string          `json:"namespace,omitempty"`
	Name      string          `json:"name,omitempty"`
	Path      string          `json:"path,omitempty"`
	Expected  json.RawMessage `json:"expected,omitempty"`
	Actual    json.RawMessage `json:"actual,omitempty"`
	From      string          `json:"from,omitempty"`
	Reason    string          `json:"reason,omitempty"`
}

// Clean is what a clean fleet's reports show: no drift, no failing
// invariant, and only these unknowns, so a gap in what agents report
// can't hide (ADR-0028 §5).
type Clean struct {
	APIVersion string        `json:"apiVersion"`
	Kind       string        `json:"kind"`
	Unknowns   []UnknownRule `json:"unknowns"`
}

// UnknownRule is the unknowns of sites whose labels match Sites.
type UnknownRule struct {
	Sites   map[string]string `json:"sites"`
	Entries []Entry           `json:"entries"`
	// Invariants lists the rules whose result is unknown there.
	Invariants []string `json:"invariants"`
}

// Catalog is a loaded set of scenarios, by ID, and the clean list.
type Catalog struct {
	Scenarios []*Scenario
	Clean     *Clean
}

// Get returns the scenario with id.
func (c *Catalog) Get(id string) (*Scenario, bool) {
	i := slices.IndexFunc(c.Scenarios, func(s *Scenario) bool { return s.ID == id })
	if i < 0 {
		return nil, false
	}
	return c.Scenarios[i], true
}

// ErrInvalid means a catalogue file is malformed.
var ErrInvalid = errors.New("invalid scenario")

// Load reads every *.yaml file in fsys's root: scenarios, each in a file
// named after its ID, and one clean list. Unknown keys are errors, so a
// key a later issue adds can't be written before the code checks it.
func Load(fsys fs.FS) (*Catalog, error) {
	files, err := fs.Glob(fsys, "*.yaml")
	if err != nil {
		return nil, fmt.Errorf("listing scenarios: %w", err)
	}
	c := &Catalog{}
	for _, f := range files {
		data, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", f, err)
		}
		if err := c.add(f, data); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
	}
	if c.Clean == nil {
		c.Clean = &Clean{APIVersion: APIVersion, Kind: KindClean}
	}
	return c, nil
}

// add decodes and validates one file.
func (c *Catalog) add(file string, data []byte) error {
	var head struct{ Kind string }
	if err := yaml.Unmarshal(data, &head); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	switch head.Kind {
	case KindScenario:
		s := &Scenario{}
		if err := yaml.UnmarshalStrict(data, s); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if s.ID+".yaml" != path.Base(file) {
			return fmt.Errorf("%w: id %q must match the file name", ErrInvalid, s.ID)
		}
		if err := s.Validate(); err != nil {
			return err
		}
		c.Scenarios = append(c.Scenarios, s)
	case KindClean:
		if c.Clean != nil {
			return fmt.Errorf("%w: a second %s", ErrInvalid, KindClean)
		}
		c.Clean = &Clean{}
		if err := yaml.UnmarshalStrict(data, c.Clean); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return c.Clean.validate()
	default:
		return fmt.Errorf("%w: kind %q, want %s or %s", ErrInvalid, head.Kind, KindScenario, KindClean)
	}
	return nil
}

var (
	idRE    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	nodeRE  = regexp.MustCompile(`^node-([1-9][0-9]*)$`)
	states  = []string{"drifted", "missing", "unexpected"}
	argvBad = []string{"--context", "--kubeconfig", "--server", "--token", "--as"}
)

// Validate checks a scenario beyond its types.
func (s *Scenario) Validate() error {
	var errs []string
	bad := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }
	if s.APIVersion != APIVersion || s.Kind != KindScenario {
		bad("apiVersion/kind %s/%s, want %s/%s", s.APIVersion, s.Kind, APIVersion, KindScenario)
	}
	if !idRE.MatchString(s.ID) {
		bad("id %q is not lowercase words joined by '-'", s.ID)
	}
	if s.Title == "" {
		bad("no title")
	}
	if _, ok := s.Layer.Number(); !ok {
		bad("layer %q is not a layer", s.Layer)
	}
	if len(s.Sites.Profile) == 0 || s.Sites.MinNodes < 0 || s.Sites.Count < 0 {
		bad("sites need a profile, and minNodes and count of at least 0")
	}
	if len(s.Inject.Sim) == 0 {
		bad("inject.sim is empty")
	}
	for i, c := range s.Inject.Sim {
		if n := c.node(); n > max(s.Sites.MinNodes, 1) {
			bad("inject.sim[%d]: %s on sites of minNodes %d", i, c.Agent, s.Sites.MinNodes)
		}
		if err := c.validate(); err != nil {
			bad("inject.sim[%d]: %v", i, err)
		}
	}
	errs = append(errs, s.Expect.check("expect", states, false)...)
	if s.Real != nil {
		errs = append(errs, s.Real.validate()...)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w %s: %s", ErrInvalid, s.ID, strings.Join(errs, "; "))
	}
	return nil
}

func (r *Real) validate() []string {
	var errs []string
	if len(r.Steps) == 0 {
		errs = append(errs, "real.steps is empty")
	}
	for i, st := range r.Steps {
		for _, argv := range [][]string{st.Run, st.Revert} {
			if len(argv) < 2 || argv[0] != "kubectl" || slices.ContainsFunc(argv, func(a string) bool {
				return slices.ContainsFunc(argvBad, func(b string) bool { return a == b || strings.HasPrefix(a, b+"=") })
			}) {
				errs = append(errs, fmt.Sprintf("real.steps[%d]: want kubectl argument lists without %v", i, argvBad))
			}
		}
	}
	return append(errs, r.Expect.check("real.expect", states, false)...)
}

// Count is how many sites the scenario runs on.
func (s *Scenario) Count() int {
	if s.Sites.Count == 0 {
		return 2
	}
	return s.Sites.Count
}

// node is the N of a node-N agent, 0 for the cluster agent.
func (c SimChange) node() int {
	if m := nodeRE.FindStringSubmatch(c.Agent); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func (c SimChange) validate() error {
	if c.Agent != "cluster" && c.node() == 0 {
		return fmt.Errorf("agent %q, want cluster or node-N", c.Agent)
	}
	var ref Ref
	n := 0
	if c.Edit != nil {
		n, ref = n+1, c.Edit.Ref
		if len(c.Edit.Set) == 0 {
			return errors.New("edit sets nothing")
		}
		for p := range c.Edit.Set {
			if _, err := desired.ParsePath(p); err != nil {
				return err
			}
		}
	}
	if c.Add != nil {
		n, ref = n+1, c.Add.Ref
		if _, ok := c.Add.Layer.Number(); !ok || c.Add.APIVersion == "" {
			return errors.New("add needs a layer and apiVersion")
		}
	}
	if c.Remove != nil {
		n, ref = n+1, *c.Remove
	}
	if n != 1 {
		return errors.New("want exactly one of edit, add and remove")
	}
	if ref.Kind == "" || ref.Name == "" {
		return errors.New("no kind or name")
	}
	return nil
}

// check validates expected entries of the given states.
func (e Expect) check(where string, allowed []string, eachNode bool) []string {
	var errs []string
	if !eachNode && len(e.Entries) == 0 && len(e.Invariants) == 0 {
		errs = append(errs, where+": expects nothing, so it can't be detected")
	}
	for i, en := range e.Entries {
		if _, ok := en.Layer.Number(); !ok {
			errs = append(errs, fmt.Sprintf("%s.entries[%d]: layer %q", where, i, en.Layer))
		}
		if !slices.Contains(allowed, en.State) {
			errs = append(errs, fmt.Sprintf("%s.entries[%d]: state %q, want one of %v", where, i, en.State, allowed))
		}
		if !validAgent(en.Agent, eachNode) {
			errs = append(errs, fmt.Sprintf("%s.entries[%d]: agent %q", where, i, en.Agent))
		}
	}
	return errs
}

// validAgent: cluster or node-N, and in the clean list each-node or none.
func validAgent(a string, clean bool) bool {
	return a == "cluster" || nodeRE.MatchString(a) || clean && (a == "each-node" || a == "")
}

func (c *Clean) validate() error {
	var errs []string
	if c.APIVersion != APIVersion || c.Kind != KindClean {
		errs = append(errs, fmt.Sprintf("apiVersion/kind %s/%s", c.APIVersion, c.Kind))
	}
	for i, r := range c.Unknowns {
		if len(r.Sites) == 0 {
			errs = append(errs, fmt.Sprintf("unknowns[%d]: no sites", i))
		}
		errs = append(errs, Expect{Entries: r.Entries}.check(fmt.Sprintf("unknowns[%d]", i), []string{"unknown"}, true)...)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w %s: %s", ErrInvalid, KindClean, strings.Join(errs, "; "))
	}
	return nil
}
