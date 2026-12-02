package desired

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"sort"
)

// SourceFile is one desired-state file: its path in the fleet's tree and its
// YAML.
type SourceFile struct {
	Path string
	Data []byte
}

// ParseFiles parses files and validates them as one fleet's Set, with
// every problem located in its file (ADR-0021). Files are parsed in the
// order given.
func ParseFiles(files []SourceFile) (*Set, ValidationErrors) {
	var docs []Doc
	var probs ValidationErrors
	for _, f := range files {
		ds, ps := Parse(f.Path, f.Data)
		docs, probs = append(docs, ds...), append(probs, ps...)
	}
	s, ps := NewSet(docs)
	return s, append(probs, ps...)
}

// kindRank orders scopes most general first.
var kindRank = map[Kind]int{KindGlobal: 0, KindGroup: 1, KindSite: 2, KindCluster: 3}

// sortedDocs returns the set's documents in scope order: Global, Groups,
// Sites, then Clusters, each by site and name.
func (s *Set) sortedDocs() []*Doc {
	if s == nil {
		return nil
	}
	out := make([]*Doc, len(s.Docs))
	for i := range s.Docs {
		out[i] = &s.Docs[i]
	}
	sortDocs(out)
	return out
}

func sortDocs(out []*Doc) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if kindRank[a.Kind] != kindRank[b.Kind] {
			return kindRank[a.Kind] < kindRank[b.Kind]
		}
		if a.Metadata.Site != b.Metadata.Site {
			return a.Metadata.Site < b.Metadata.Site
		}
		return a.Metadata.Name < b.Metadata.Name
	})
}

// docValue is a whole document as plain JSON values: maps, slices,
// strings, json.Number, booleans and nil. Encoding it sorts map keys.
func docValue(d *Doc) map[string]any {
	raw, _ := json.Marshal(d) // plain data: can't fail
	m := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&m)
	return m
}

// Canonical is the set's canonical JSON form (ADR-0021, ADR-0023): its
// documents in scope order, each with sorted keys and without source
// files or positions. Sets that mean the same give the same bytes,
// however their files were laid out or commented.
func (s *Set) Canonical() []byte {
	docs := make([]map[string]any, 0, len(s.Docs))
	for _, d := range s.sortedDocs() {
		docs = append(docs, docValue(d))
	}
	raw, _ := json.Marshal(map[string]any{"fleet": s.Fleet, "docs": docs})
	return raw
}

// Digest is "sha256:" and the hex SHA-256 of the canonical form.
func (s *Set) Digest() string {
	sum := sha256.Sum256(s.Canonical())
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ChangeOp is what a Change does.
type ChangeOp string

// The kinds of change.
const (
	OpAdd    ChangeOp = "add"
	OpRemove ChangeOp = "remove"
	OpChange ChangeOp = "change"
)

// Change is one difference between two sets: a value added, removed or
// changed in one scope's document, or (Path empty) a whole document added
// or removed.
type Change struct {
	Scope string          `json:"scope"` // "Global", "Group asia", ...
	Op    ChangeOp        `json:"op"`
	Path  Path            `json:"path,omitempty"`
	Old   json.RawMessage `json:"old,omitempty"`
	New   json.RawMessage `json:"new,omitempty"`
	// File and Line locate the change in the newer set, or in the older
	// one for a removal, when it was parsed from files.
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
}

// Diff lists what changed from a to b, by scope in scope order, then by
// path. Either set may be nil (empty). Lists are compared whole, as the
// merge replaces them.
func Diff(a, b *Set) []Change {
	before := map[string]*Doc{}
	for _, d := range a.sortedDocs() {
		before[scopeName(d)] = d
	}
	var out []Change
	seen := map[string]bool{}
	for _, d := range b.sortedDocs() {
		name := scopeName(d)
		seen[name] = true
		old, ok := before[name]
		if !ok {
			out = append(out, docChange(name, OpAdd, d))
			continue
		}
		out = append(out, diffDocs(name, old, d)...)
	}
	for _, d := range a.sortedDocs() {
		if name := scopeName(d); !seen[name] {
			out = append(out, docChange(name, OpRemove, d))
		}
	}
	order := scopeOrder(a, b) // a removed scope sorts where it was
	sort.SliceStable(out, func(i, j int) bool { return order[out[i].Scope] < order[out[j].Scope] })
	return out
}

func docChange(scope string, op ChangeOp, d *Doc) Change {
	raw, _ := json.Marshal(docValue(d))
	c := Change{Scope: scope, Op: op}
	if op == OpAdd {
		c.New = raw
	} else {
		c.Old = raw
	}
	c.File, c.Line = locate(d, nil)
	return c
}

func locate(d *Doc, p Path) (string, int) {
	if d.Source == nil {
		return "", 0
	}
	return d.Source.File, d.Source.At(p).Line
}

// diffDocs compares two documents for the same scope leaf by leaf.
func diffDocs(scope string, a, b *Doc) []Change {
	av, bv := flatten(docValue(a), nil, map[string]flat{}), flatten(docValue(b), nil, map[string]flat{})
	keys := make([]string, 0, len(av)+len(bv))
	for k := range av {
		keys = append(keys, k)
	}
	for k := range bv {
		if _, ok := av[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var out []Change
	for _, k := range keys {
		x, inA := av[k]
		y, inB := bv[k]
		switch {
		case !inA:
			c := Change{Scope: scope, Op: OpAdd, Path: y.path, New: y.raw}
			c.File, c.Line = locate(b, y.path)
			out = append(out, c)
		case !inB:
			c := Change{Scope: scope, Op: OpRemove, Path: x.path, Old: x.raw}
			c.File, c.Line = locate(a, x.path)
			out = append(out, c)
		case !reflect.DeepEqual(x.value, y.value):
			c := Change{Scope: scope, Op: OpChange, Path: y.path, Old: x.raw, New: y.raw}
			c.File, c.Line = locate(b, y.path)
			out = append(out, c)
		}
	}
	return out
}

type flat struct {
	path  Path
	value any
	raw   json.RawMessage
}

// flatten lists a value's leaves by path text: non-empty maps are walked,
// anything else (including lists and empty maps) is a leaf.
func flatten(v map[string]any, p Path, out map[string]flat) map[string]flat {
	for k, child := range v {
		cp := p.Child(k)
		if m, ok := child.(map[string]any); ok && len(m) > 0 {
			flatten(m, cp, out)
			continue
		}
		raw, _ := json.Marshal(child)
		out[cp.String()] = flat{path: cp, value: child, raw: raw}
	}
	return out
}
