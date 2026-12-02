package desired

import (
	"fmt"
	"strings"
)

// add records a problem with the merged state at p, located in the most
// specific document that set p or a value under it (else p's nearest
// ancestor).
func (r *resolver) add(p Path, format string, args ...any) {
	text := p.String()
	var doc *Doc
	for k, d := range r.explain {
		under := k == text || strings.HasPrefix(k, text+".") || strings.HasPrefix(k, text+"[")
		if under && (doc == nil || r.rank[d] > r.rank[doc]) {
			doc = d
		}
	}
	for n := len(p) - 1; doc == nil && n >= 0; n-- {
		doc = r.explain[p[:n].String()]
	}
	var src *Source
	if doc != nil {
		src = doc.Source
	}
	r.probs = append(r.probs, problemAt(src, p, format, args...))
}

// complete checks what only the merged state can show: an entry has what
// it needs once every scope has had its say.
func (r *resolver) complete(s *Spec) {
	r.completeFirmware(s.Firmware)
	if s.OS != nil {
		r.completeOS(s.OS)
	}
	if k := s.Kubernetes; k != nil && k.Distribution == "" {
		r.add(Path{"kubernetes"}, "needs a distribution")
	}
	if c := s.CNI; c != nil && c.Type == "" {
		r.add(Path{"cni"}, "needs a type")
	}
	objects := map[string]Path{}
	r.apps(s.Operators, Path{"operators"}, objects)
	r.apps(s.Workloads, Path{"workloads"}, objects)
}

func (r *resolver) completeFirmware(fw map[string]*FirmwareBaseline) {
	for _, k := range sortedKeys(fw) {
		for _, c := range sortedKeys(fw[k].Components) {
			p, fc := Path{"firmware", k, "components", c}, fw[k].Components[c]
			switch {
			case fc.Class == "":
				r.add(p, "needs a class")
			case fc.Version == "" && len(fc.Versions) == 0:
				r.add(p, "needs a version or versions")
			case fc.Version != "" && len(fc.Versions) > 0:
				r.add(p, "has both version and versions after merging; remove the entry and add one with only one of them")
			}
		}
	}
}

func (r *resolver) completeOS(o *OS) {
	for _, k := range sortedKeys(o.Packages) {
		if pk := o.Packages[k]; pk.Ensure == EnsureAbsent && pk.Version != "" {
			r.add(Path{"os", "packages", k}, "an absent package has no version")
		}
	}
	for _, k := range sortedKeys(o.Sysctls) {
		if o.Sysctls[k].Value == "" {
			r.add(Path{"os", "sysctls", k}, "needs a value")
		}
	}
	for _, k := range sortedKeys(o.Units) {
		if u := o.Units[k]; u.Enabled == nil && u.Active == nil {
			r.add(Path{"os", "units", k}, "needs enabled or active")
		}
	}
	for _, k := range sortedKeys(o.Files) {
		if o.Files[k].SHA256 == "" {
			r.add(Path{"os", "files", k}, "needs a sha256")
		}
	}
}

func (r *resolver) apps(a *Apps, p Path, objects map[string]Path) {
	if a == nil {
		return
	}
	for _, k := range sortedKeys(a.Charts) {
		if c := a.Charts[k]; c.Repo == "" || c.Chart == "" || c.Version == "" {
			r.add(p.Child("charts").Child(k), "a chart needs repo, chart and version")
		}
	}
	for _, k := range sortedKeys(a.Manifests) {
		mp, m := p.Child("manifests").Child(k), a.Manifests[k].Manifest
		if !manifestComplete(m) {
			r.add(mp, "needs a manifest with apiVersion, kind and metadata.name")
			continue
		}
		id := objectID(m)
		if prev, dup := objects[id]; dup {
			r.add(mp, "describes the same object as %s (%s)", prev, id)
			continue
		}
		objects[id] = mp
	}
}

// objectID is a manifest's identity as the drift engine matches it: API
// group, kind, namespace and name, not the version (ADR-0020).
func objectID(m map[string]any) string {
	av, _ := m["apiVersion"].(string)
	group := ""
	if g, _, ok := strings.Cut(av, "/"); ok {
		group = g
	}
	kind, _ := m["kind"].(string)
	meta, _ := m["metadata"].(map[string]any)
	ns, _ := meta["namespace"].(string)
	name, _ := meta["name"].(string)
	return fmt.Sprintf("%s/%s/%s/%s", group, kind, ns, name)
}

func manifestComplete(m map[string]any) bool {
	av, _ := m["apiVersion"].(string)
	kind, _ := m["kind"].(string)
	meta, _ := m["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	return av != "" && kind != "" && name != ""
}
