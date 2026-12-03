package drift

import (
	"encoding/json"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/hub/vercmp"
)

// decodeJSON decodes one JSON value keeping numbers exact (json.Number),
// so 3 and 3.0 compare equal without float rounding: what a json.Decoder
// with UseNumber gives, without reflection (decodeValid). TestDecodeJSON
// and FuzzDecodeJSON hold the two equal.
func decodeJSON(data []byte) (any, bool) {
	if !json.Valid(data) {
		return nil, false
	}
	v, _ := decodeValid(data, skipSpace(data, 0))
	return v, true
}

// sameScalar reports whether want and got are the same string, or the
// same number written the same way.
func sameScalar(want, got any) bool {
	switch w := want.(type) {
	case string:
		g, ok := got.(string)
		return ok && w == g
	case json.Number:
		g, ok := got.(json.Number)
		return ok && w == g
	}
	return false
}

// field is one expected field of an item, ready to compare.
type field struct {
	render.Expect
	want     any
	quantity bool // compare Kubernetes quantities by value
}

// matches reports whether the reported value got satisfies the field. A
// value of the wrong type never matches.
func (f field) matches(got any) bool {
	switch f.Op {
	case render.OpEqual:
		return f.equal(f.want, got)
	case render.OpVersion:
		want, ok := f.want.(string)
		if !ok {
			return false
		}
		if list, isList := got.([]any); isList {
			for _, v := range list {
				if s, isString := v.(string); isString && satisfies(f.Order, want, s) {
					return true
				}
			}
			return false
		}
		s, ok := got.(string)
		return ok && satisfies(f.Order, want, s)
	case render.OpOneOf:
		options, _ := f.want.([]any)
		for _, w := range options {
			if f.equal(w, got) {
				return true
			}
		}
		return false
	case render.OpContainsAll:
		return f.containsAll(got)
	case render.OpImageTag:
		want, okW := f.want.(string)
		image, okG := got.(string)
		return okW && okG && sameTag(imageTag(image), want)
	}
	return false
}

// equal compares a wanted value with a reported one: maps as "every key
// wanted is there and equal" (the open world, ADR-0020 §8, which also
// lets a server-defaulted key such as a port's protocol be), lists item
// by item with the same length and order, numbers by value, quantities by
// parsed value when the field holds them.
func (f field) equal(want, got any) bool {
	if sameScalar(want, got) {
		return true // the common case, and no parsing
	}
	if f.quantity {
		if a, ok := parseQuantity(want); ok {
			b, ok := parseQuantity(got)
			return ok && a.Cmp(b) == 0
		}
	}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		return ok && f.subset(w, g)
	case []any:
		g, ok := got.([]any)
		return ok && f.sameItems(w, g)
	case json.Number:
		g, ok := got.(json.Number)
		if !ok {
			return false
		}
		a, okA := parseQuantity(w)
		b, okB := parseQuantity(g)
		if okA && okB {
			return a.Cmp(b) == 0
		}
		return w == g
	case string, bool, nil:
		return want == got
	}
	return false
}

// subset: every key of want is in got with an equal value.
func (f field) subset(want, got map[string]any) bool {
	for k, wv := range want {
		gv, found := got[k]
		if !found || !f.equal(wv, gv) {
			return false
		}
	}
	return true
}

// sameItems: the lists have the same length and equal items in order.
func (f field) sameItems(want, got []any) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if !f.equal(want[i], got[i]) {
			return false
		}
	}
	return true
}

// containsAll: every wanted entry is in the reported list, or among the
// whitespace-separated words of a reported string (a kernel command line).
func (f field) containsAll(got any) bool {
	wanted, ok := f.want.([]any)
	if !ok {
		return false
	}
	var have []any
	switch g := got.(type) {
	case []any:
		have = g
	case string:
		for _, w := range strings.Fields(g) {
			have = append(have, w)
		}
	default:
		return false
	}
	for _, w := range wanted {
		found := false
		for _, h := range have {
			if f.equal(w, h) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// imageTag is an image reference's tag: after the last ':' of the part
// after the last '/', before any "@digest"; empty without one.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	last := image[strings.LastIndexByte(image, '/')+1:]
	_, tag, _ := strings.Cut(last, ":")
	return tag
}

// sameTag compares image tags, a leading "v" before a digit aside:
// projects tag v1.18.2 and desired state says version 1.18.2.
func sameTag(a, b string) bool {
	trim := func(t string) string {
		if len(t) > 1 && t[0] == 'v' && t[1] >= '0' && t[1] <= '9' {
			return t[1:]
		}
		return t
	}
	return a != "" && trim(a) == trim(b)
}

// satisfies reports whether version v meets constraint c, written as an
// exact version or ">= version", in order o (render.OpVersion).
func satisfies(o render.Order, c, v string) bool {
	c = strings.TrimSpace(c)
	if minimum, ok := strings.CutPrefix(c, ">="); ok {
		cmp, valid := compare(o, v, strings.TrimSpace(minimum))
		return valid && cmp >= 0
	}
	switch o {
	case render.OrderRPM:
		return exactRPM(c, v)
	case render.OrderKubernetes:
		// An exact version without a build suffix matches any build of it.
		if !strings.Contains(c, "+") {
			v, _, _ = strings.Cut(v, "+")
		}
	case render.OrderSemver: // build metadata is ignored anyway
	}
	cmp, valid := compare(o, v, c)
	return valid && cmp == 0
}

// compare orders a and b in o; valid is false when they aren't versions
// in that order.
func compare(o render.Order, a, b string) (int, bool) {
	switch o {
	case render.OrderRPM:
		return vercmp.RPM(a, b), true
	case render.OrderKubernetes:
		return vercmp.Kubernetes(a, b)
	case render.OrderSemver:
		return vercmp.Semver(a, b)
	}
	return 0, false
}

// exactRPM: an installed "[epoch:]version-release.arch" matches a wanted
// version, version-release or version-release.arch, with or without the
// epoch.
func exactRPM(want, got string) bool {
	if !strings.Contains(want, ":") {
		if i := strings.IndexByte(got, ':'); i >= 0 {
			got = got[i+1:]
		}
	}
	return got == want || strings.HasPrefix(got, want+"-") ||
		strings.Contains(want, "-") && strings.HasPrefix(got, want+".")
}
