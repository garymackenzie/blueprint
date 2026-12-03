// Package vercmp orders version strings the ways desired state asks for
// (render.Order): RPM, Kubernetes and semantic versions. The invariants
// and the drift engine share it.
//
// It is pure and deterministic and never calls a model (ADR-0003,
// CLAUDE.md invariant 1); depguard's deterministic-core rule covers it.
package vercmp

import "strings"

// RPM orders versions the way RPM does: an "epoch:" prefix first (none is
// 0), then runs of digits compare as numbers, runs of letters as text, a
// number is newer than letters, other characters only separate, and the
// version with something left over is newer. It returns -1, 0 or 1.
// Every string is a version in this order.
func RPM(a, b string) int {
	ea, ra := epoch(a)
	eb, rb := epoch(b)
	if c := compareDigits(ea, eb); c != 0 {
		return c
	}
	return rpmSegments(ra, rb)
}

// epoch splits "N:rest" into N and rest; without one the epoch is "0".
func epoch(v string) (string, string) {
	if i := strings.IndexByte(v, ':'); i > 0 && strings.IndexFunc(v[:i], notDigit) < 0 {
		return v[:i], v[i+1:]
	}
	return "0", v
}

func rpmSegments(a, b string) int {
	for {
		a, b = strings.TrimLeftFunc(a, notAlnum), strings.TrimLeftFunc(b, notAlnum)
		if a == "" || b == "" {
			break
		}
		numeric := isDigit(rune(a[0]))
		class := isLetter
		if numeric {
			class = isDigit
		}
		sa, ra := span(a, class)
		sb, rb := span(b, class)
		if sb == "" { // b has the other class here
			if numeric {
				return 1
			}
			return -1
		}
		c := strings.Compare(sa, sb)
		if numeric {
			c = compareDigits(sa, sb)
		}
		if c != 0 {
			return c
		}
		a, b = ra, rb
	}
	return cmpInt(len(a), len(b))
}

// compareDigits compares two runs of digits as numbers of any size.
func compareDigits(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return cmpInt(len(a), len(b))
	}
	return strings.Compare(a, b)
}

// Semver orders semantic versions (semver.org §11): major, minor and patch
// as numbers, a pre-release older than its release, pre-release
// identifiers compared one by one. Build metadata ("+...") is ignored. A
// leading "v" is allowed; missing minor or patch numbers are 0. ok is
// false when either isn't a semantic version.
func Semver(a, b string) (int, bool) {
	va, okA := parse(a)
	vb, okB := parse(b)
	if !okA || !okB {
		return 0, false
	}
	return va.compare(vb), true
}

// Kubernetes orders Kubernetes versions such as "v1.31.4+rke2r1": as
// semantic versions, then, for the same version, by the distribution's
// build suffix in RPM order ("+k3s1" before "+k3s2"). ok is false when
// either isn't a version.
func Kubernetes(a, b string) (int, bool) {
	va, okA := parse(a)
	vb, okB := parse(b)
	if !okA || !okB {
		return 0, false
	}
	if c := va.compare(vb); c != 0 {
		return c, true
	}
	return rpmSegments(va.build, vb.build), true
}

type version struct {
	core  [3]string // runs of digits
	pre   []string
	build string
}

func parse(s string) (version, bool) {
	var v version
	s = strings.TrimPrefix(s, "v")
	s, v.build, _ = strings.Cut(s, "+")
	s, pre, hasPre := strings.Cut(s, "-")
	if hasPre {
		v.pre = strings.Split(pre, ".")
		for _, id := range v.pre {
			if id == "" || strings.IndexFunc(id, func(r rune) bool { return !isDigit(r) && !isLetter(r) && r != '-' }) >= 0 {
				return v, false
			}
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return v, false
	}
	v.core = [3]string{"0", "0", "0"}
	for i, p := range parts {
		if p == "" || strings.IndexFunc(p, notDigit) >= 0 {
			return v, false
		}
		v.core[i] = p
	}
	return v, true
}

func (v version) compare(w version) int {
	for i := range v.core {
		if c := compareDigits(v.core[i], w.core[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(v.pre) == 0 && len(w.pre) == 0:
		return 0
	case len(v.pre) == 0:
		return 1 // a release is newer than its pre-releases
	case len(w.pre) == 0:
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(w.pre); i++ {
		if c := comparePre(v.pre[i], w.pre[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(v.pre), len(w.pre))
}

// comparePre compares pre-release identifiers: numbers as numbers, below
// any text, text in ASCII order.
func comparePre(a, b string) int {
	na, nb := strings.IndexFunc(a, notDigit) < 0, strings.IndexFunc(b, notDigit) < 0
	switch {
	case na && nb:
		return compareDigits(a, b)
	case na:
		return -1
	case nb:
		return 1
	}
	return strings.Compare(a, b)
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func isDigit(r rune) bool  { return r >= '0' && r <= '9' }
func isLetter(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }
func notDigit(r rune) bool { return !isDigit(r) }
func notAlnum(r rune) bool { return !isDigit(r) && !isLetter(r) }

// span splits s after its leading run of characters in class.
func span(s string, class func(rune) bool) (string, string) {
	i := strings.IndexFunc(s, func(r rune) bool { return !class(r) })
	if i < 0 {
		return s, ""
	}
	return s[:i], s[i:]
}
