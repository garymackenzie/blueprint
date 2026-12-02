package desired

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var (
	dnsLabelRE  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	nameRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@+-]*$`) // packages, sysctls, units
	versionRE   = regexp.MustCompile(`^(>= ?)?[A-Za-z0-9][A-Za-z0-9._:~+-]*$`)
	k8sVerRE    = regexp.MustCompile(`^(>= ?)?v\d+\.\d+\.\d+(\+[a-z0-9]+)?$`)
	sha256RE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	fieldPathRE = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

// Allowed values (ADR-0020); firmware classes are the agent's (fwinv).
var (
	Distributions   = []string{"k3s", "rke2"}
	CNITypes        = []string{"calico", "canal", "cilium", "flannel"}
	FirmwareClasses = []string{"bios", "bmc", "cpld", "drive", "nic", "other", "psu", "storage-controller"}
	// Severities are an invariant's severities, most severe first (ADR-0025).
	Severities = []string{"critical", "high", "medium", "low"}
	// lockRoots are the top-level names a lock path may start with.
	lockRoots = []string{"labels", "firmware", "os", "kubernetes", "cni", "csi", "operators", "workloads", "invariants"}
)

type validator struct {
	src   *Source
	probs ValidationErrors
}

func (v *validator) add(p Path, format string, args ...any) {
	v.probs = append(v.probs, problemAt(v.src, p, format, args...))
}

// check adds msg at p unless ok.
func (v *validator) check(ok bool, p Path, format string, args ...any) {
	if !ok {
		v.add(p, format, args...)
	}
}

func (v *validator) oneOf(val string, allowed []string, p Path) {
	v.check(val == "" || slices.Contains(allowed, val), p, "want one of %s", strings.Join(allowed, ", "))
}

// entry checks a collection entry: a "remove" entry may set nothing
// else. It reports whether the entry's own fields need checking.
func (v *validator) entry(e any, remove bool, p Path) bool {
	if !remove {
		return true
	}
	raw, _ := json.Marshal(e)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	v.check(len(m) == 1, p, "an entry with remove: true sets nothing else")
	return false
}

// Validate checks one document on its own: its scope, labels, locks and
// the syntax of every section. Whether the merged result is complete
// (a chart has a version, say) is checked after merging.
func (d *Doc) Validate() ValidationErrors {
	v := &validator{src: d.Source}
	v.check(d.APIVersion == APIVersion, Path{"apiVersion"}, "want %q", APIVersion)
	v.check(dnsLabelRE.MatchString(d.Metadata.Fleet), Path{"metadata", "fleet"}, "want a DNS label")
	md := Path{"metadata"}
	switch d.Kind {
	case KindGlobal:
		v.check(d.Metadata.Name == "", md.Child("name"), "a Global document has no name")
	case KindGroup, KindSite, KindCluster:
		v.check(dnsLabelRE.MatchString(d.Metadata.Name), md.Child("name"), "want a DNS label")
	default:
		v.add(Path{"kind"}, "want Global, Group, Site or Cluster")
	}
	if d.Kind == KindCluster {
		v.check(dnsLabelRE.MatchString(d.Metadata.Site), md.Child("site"), "want the cluster's site, a DNS label")
	} else {
		v.check(d.Metadata.Site == "", md.Child("site"), "only a Cluster document names a site")
	}
	if d.Kind == KindGroup {
		if d.Selector == nil {
			v.add(Path{"selector"}, "a Group needs a selector")
		} else {
			v.probs = append(v.probs, d.Selector.validate(d.Source, Path{"selector"})...)
		}
	} else {
		v.check(d.Selector == nil, Path{"selector"}, "only a Group has a selector")
		v.check(d.Priority == 0, Path{"priority"}, "only a Group has a priority")
	}
	for _, k := range sortedKeys(d.Labels) {
		if msg := checkLabel(k, d.Labels[k]); msg != "" {
			v.add(Path{"labels", k}, "%s", msg)
		}
	}
	for i, l := range d.Locks {
		lp := Path{"locks", fmt.Sprint(i)}
		p, err := ParsePath(l)
		switch {
		case err != nil:
			v.add(lp, "%v", err)
		case !slices.Contains(lockRoots, p[0]):
			v.add(lp, "a lock starts with one of %s", strings.Join(lockRoots, ", "))
		case slices.Index(d.Locks, l) < i:
			v.add(lp, "duplicate lock")
		}
	}
	v.spec(&d.Spec)
	return v.probs
}

func (v *validator) spec(s *Spec) {
	for _, k := range sortedKeys(s.Firmware) {
		v.firmware(s.Firmware[k], Path{"firmware", k})
	}
	if s.OS != nil {
		v.os(s.OS)
	}
	if k := s.Kubernetes; k != nil {
		v.oneOf(k.Distribution, Distributions, Path{"kubernetes", "distribution"})
		v.check(k.Version == "" || k8sVerRE.MatchString(k.Version), Path{"kubernetes", "version"},
			`want a version like "v1.33.4+rke2r1" or ">= v1.33.0"`)
	}
	if c := s.CNI; c != nil {
		v.oneOf(c.Type, CNITypes, Path{"cni", "type"})
		v.check(c.Version == "" || versionRE.MatchString(c.Version), Path{"cni", "version"}, "want a version")
	}
	for _, k := range sortedKeys(s.CSI) {
		p, c := Path{"csi", k}, s.CSI[k]
		v.check(dnsLabelRE.MatchString(k), p, "want a DNS label")
		if v.entry(c, c.Remove, p) {
			v.check(c.Version == "" || versionRE.MatchString(c.Version), p.Child("version"), "want a version")
		}
	}
	v.apps(s.Operators, Path{"operators"})
	v.apps(s.Workloads, Path{"workloads"})
	for _, k := range sortedKeys(s.Invariants) {
		p := Path{"invariants", k}
		v.check(dnsLabelRE.MatchString(k), p, "invariant names are DNS labels")
		if v.entry(s.Invariants[k], s.Invariants[k].Remove, p) {
			v.oneOf(s.Invariants[k].Severity, Severities, p.Child("severity"))
		}
	}
}

func (v *validator) firmware(b *FirmwareBaseline, p Path) {
	vendor, model, ok := strings.Cut(p[1], "/")
	v.check(ok && strings.TrimSpace(vendor) != "" && strings.TrimSpace(model) != "", p, `key a baseline by "vendor/model", e.g. "HPE/ProLiant DL360 Gen11"`)
	if !v.entry(b, b.Remove, p) {
		return
	}
	for _, k := range sortedKeys(b.Components) {
		cp, c := p.Child("components").Child(k), b.Components[k]
		if !v.entry(c, c.Remove, cp) {
			continue
		}
		v.oneOf(c.Class, FirmwareClasses, cp.Child("class"))
		_, err := path.Match(c.Match, "")
		v.check(err == nil, cp.Child("match"), "malformed glob")
		v.check(c.Version == "" || len(c.Versions) == 0, cp, "set version or versions, not both")
	}
}

func (v *validator) os(o *OS) {
	p := Path{"os"}
	for _, k := range sortedKeys(o.Packages) {
		ep, e := p.Child("packages").Child(k), o.Packages[k]
		v.check(nameRE.MatchString(k), ep, "not a package name")
		if v.entry(e, e.Remove, ep) {
			v.oneOf(string(e.Ensure), []string{string(EnsurePresent), string(EnsureAbsent)}, ep.Child("ensure"))
			v.check(e.Version == "" || versionRE.MatchString(e.Version), ep.Child("version"), `want "VERSION" or ">= VERSION"`)
			v.check(e.Ensure != EnsureAbsent || e.Version == "", ep, "an absent package has no version")
		}
	}
	for _, k := range sortedKeys(o.Sysctls) {
		ep := p.Child("sysctls").Child(k)
		v.check(nameRE.MatchString(k), ep, "not a sysctl key")
		v.entry(o.Sysctls[k], o.Sysctls[k].Remove, ep)
	}
	for _, k := range sortedKeys(o.Units) {
		ep := p.Child("units").Child(k)
		v.check(nameRE.MatchString(k) && strings.Contains(k, "."), ep, `want a unit name with its type, e.g. "chronyd.service"`)
		v.entry(o.Units[k], o.Units[k].Remove, ep)
	}
	for _, k := range sortedKeys(o.Files) {
		ep, e := p.Child("files").Child(k), o.Files[k]
		v.check(path.IsAbs(k) && path.Clean(k) == k, ep, "want a clean absolute path")
		if v.entry(e, e.Remove, ep) {
			v.check(e.SHA256 == "" || sha256RE.MatchString(e.SHA256), ep.Child("sha256"), "want 64 lowercase hex digits")
		}
	}
}

func (v *validator) apps(a *Apps, p Path) {
	if a == nil {
		return
	}
	for _, k := range sortedKeys(a.Charts) {
		cp, c := p.Child("charts").Child(k), a.Charts[k]
		v.check(dnsLabelRE.MatchString(k), cp, "release names are DNS labels")
		if v.entry(c, c.Remove, cp) {
			v.check(c.Namespace == "" || dnsLabelRE.MatchString(c.Namespace), cp.Child("namespace"), "want a DNS label")
		}
	}
	for _, k := range sortedKeys(a.Manifests) {
		mp, m := p.Child("manifests").Child(k), a.Manifests[k]
		if !v.entry(m, m.Remove, mp) {
			continue // a manifest's apiVersion, kind and name are checked once merged
		}
		for i, f := range m.Ignore {
			v.check(fieldPathRE.MatchString(f), mp.Child("ignore").Child(fmt.Sprint(i)), `want a field path like "spec.replicas"`)
		}
	}
	for _, k := range sortedKeys(a.Namespaces) {
		np := p.Child("namespaces").Child(k)
		v.check(dnsLabelRE.MatchString(k), np, "want a DNS label")
		v.entry(a.Namespaces[k], a.Namespaces[k].Remove, np)
	}
}

// validate reports a selector's problems, at path p of the document.
func (s *Selector) validate(src *Source, p Path) ValidationErrors {
	var probs ValidationErrors
	if len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 {
		probs = append(probs, problemAt(src, p, "an empty selector matches nothing; use the Global document for every site"))
	}
	for _, k := range sortedKeys(s.MatchLabels) {
		if !labelKeyRE.MatchString(k) {
			probs = append(probs, problemAt(src, p.Child("matchLabels").Child(k), "label keys are 1-63 letters, digits and ._/-"))
		}
	}
	for i, r := range s.MatchExpressions {
		rp := p.Child("matchExpressions").Child(strconv.Itoa(i))
		switch {
		case !labelKeyRE.MatchString(r.Key):
			probs = append(probs, problemAt(src, rp.Child("key"), "label keys are 1-63 letters, digits and ._/-"))
		case r.Operator == OpIn || r.Operator == OpNotIn:
			if len(r.Values) == 0 {
				probs = append(probs, problemAt(src, rp.Child("values"), "%s needs values", r.Operator))
			}
		case r.Operator == OpExists || r.Operator == OpDoesNotExist:
			if len(r.Values) > 0 {
				probs = append(probs, problemAt(src, rp.Child("values"), "%s takes no values", r.Operator))
			}
		default:
			probs = append(probs, problemAt(src, rp.Child("operator"), "want In, NotIn, Exists or DoesNotExist"))
		}
	}
	return probs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Set is every document of one fleet's desired state: the content of one
// revision (#30).
type Set struct {
	Fleet string
	Docs  []Doc

	once sync.Once
	idx  *index
}

// NewSet validates docs, each on its own and together (one fleet, at
// most one Global, no two documents for the same scope), and returns them
// as a Set.
func NewSet(docs []Doc) (*Set, ValidationErrors) {
	var probs ValidationErrors
	s := &Set{Docs: docs}
	seen := map[string]*Doc{}
	for i := range docs {
		d := &docs[i]
		probs = append(probs, d.Validate()...)
		if s.Fleet == "" {
			s.Fleet = d.Metadata.Fleet
		} else if d.Metadata.Fleet != s.Fleet {
			probs = append(probs, problemAt(d.Source, Path{"metadata", "fleet"}, "every document must be for fleet %q", s.Fleet))
		}
		id := scopeName(d)
		if prev, dup := seen[id]; dup {
			probs = append(probs, problemAt(d.Source, Path{"metadata"}, "a second document for %s (the first is %s)", id, where(prev)))
		}
		seen[id] = d
	}
	return s, probs
}

// scopeName names a document's scope: "Global", "Group asia",
// "Site site-0042", "Cluster site-0042/edge-1".
func scopeName(d *Doc) string {
	switch d.Kind {
	case KindGlobal:
		return string(KindGlobal)
	case KindCluster:
		return fmt.Sprintf("%s %s/%s", d.Kind, d.Metadata.Site, d.Metadata.Name)
	default:
		return fmt.Sprintf("%s %s", d.Kind, d.Metadata.Name)
	}
}

// where is a document's file and line, or its scope when it has no source.
func where(d *Doc) string {
	if d.Source == nil {
		return scopeName(d)
	}
	pos := d.Source.At(nil)
	return fmt.Sprintf("%s:%d", d.Source.File, pos.Line)
}

// InvariantChecker knows the invariant library (#32, ADR-0025).
type InvariantChecker interface {
	// CheckInvariant reports whether name is a known rule and params, as
	// one document writes them, are well formed. Other scopes may add to
	// params, so a missing required param is not an error here.
	CheckInvariant(name string, params map[string]any) error
}

// CheckInvariants checks every document's invariants against the library:
// unknown rule names and malformed params, at the entry's position.
func (s *Set) CheckInvariants(c InvariantChecker) ValidationErrors {
	var probs ValidationErrors
	for i := range s.Docs {
		d := &s.Docs[i]
		for _, k := range sortedKeys(d.Invariants) {
			if inv := d.Invariants[k]; inv != nil && !inv.Remove {
				if err := c.CheckInvariant(k, inv.Params); err != nil {
					probs = append(probs, problemAt(d.Source, Path{"invariants", k}, "%v", err))
				}
			}
		}
	}
	return probs
}
