package drift

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// lookup returns the value at p in a reported body, finding what
// render.Field finds in the decoded body: a map key, or, on a list, the
// first object whose "name" is the string after "name=". It scans the
// bytes and decodes nothing, so comparing a few fields of a large object
// stays cheap (ADR-0026's scale target); FuzzLookup holds it to
// render.Field. On bytes that aren't JSON it finds something or nothing,
// but never panics and always ends.
func lookup(raw []byte, p desired.Path) (json.RawMessage, bool) {
	cur := bytes.TrimLeft(raw, " \t\r\n")
	for _, seg := range p {
		var ok bool
		switch {
		case len(cur) == 0:
		case cur[0] == '{':
			cur, ok = member(cur, seg)
		case cur[0] == '[':
			var name string
			if name, ok = strings.CutPrefix(seg, "name="); ok {
				cur, ok = named(cur, name)
			}
		}
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// skipSpace is the index of the first non-space byte of b from i.
func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

// stringEnd is the index just past the string starting at b[i].
func stringEnd(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ { // a plain loop beats IndexByte on short strings
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(b)
}

// valueEnd is the index just past the value starting at b[i].
func valueEnd(b []byte, i int) int {
	if i >= len(b) {
		return len(b)
	}
	switch b[i] {
	case '"':
		return stringEnd(b, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				j = stringEnd(b, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
		}
		return len(b)
	}
	j := i
	for j < len(b) && !strings.ContainsRune(",}] \t\r\n", rune(b[j])) {
		j++
	}
	return j
}

// isString reports whether the JSON string raw decodes to s.
func isString(raw []byte, s string) bool {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return false
	}
	if inner := raw[1 : len(raw)-1]; bytes.IndexByte(inner, '\\') < 0 {
		if len(inner) != len(s) {
			return false
		}
		if utf8.Valid(inner) {
			return string(inner) == s // no copy
		}
	}
	return decodeString(raw) == s
}

// member is the value of key in the object obj. A repeated key gives
// the first, where decoding keeps the last: stored bodies have none
// (jsonb keeps one of each), so the scan stops at the first match.
func member(obj []byte, key string) ([]byte, bool) {
	var found []byte
	eachMember(obj, func(k, v []byte) bool {
		if isString(k, key) {
			found = v
			return false
		}
		return true
	})
	return found, found != nil
}

// eachMember calls fn with each member of the object obj, its key still
// quoted, until fn returns false.
func eachMember(obj []byte, fn func(key, value []byte) bool) {
	i := skipSpace(obj, 1)
	for i < len(obj) && obj[i] == '"' {
		k := obj[i:stringEnd(obj, i)]
		i = skipSpace(obj, skipSpace(obj, i+len(k))+1) // past the colon
		end := valueEnd(obj, i)
		if end <= i {
			return // not JSON
		}
		if !fn(k, obj[i:end]) {
			return
		}
		if i = skipSpace(obj, end); i < len(obj) && obj[i] == ',' {
			i = skipSpace(obj, i+1)
		}
	}
}

// named is the first object in list whose "name" is name.
func named(list []byte, name string) ([]byte, bool) {
	i := skipSpace(list, 1)
	for i < len(list) && list[i] != ']' {
		end := valueEnd(list, i)
		if end <= i {
			return nil, false // not JSON
		}
		if v := list[i:end]; v[0] == '{' {
			if n, ok := member(v, "name"); ok && isString(n, name) {
				return v, true
			}
		}
		if i = skipSpace(list, end); i < len(list) && list[i] == ',' {
			i = skipSpace(list, i+1)
		}
	}
	return nil, false
}

// decodeValid decodes the value at b[i] of valid JSON and returns the
// index past it.
func decodeValid(b []byte, i int) (any, int) {
	switch b[i] {
	case '{':
		m := map[string]any{}
		i = skipSpace(b, i+1)
		for b[i] == '"' {
			end := stringEnd(b, i)
			k := decodeString(b[i:end])
			var v any
			v, i = decodeValid(b, skipSpace(b, skipSpace(b, end)+1))
			m[k] = v // the last of repeated keys, as decoding keeps
			if i = skipSpace(b, i); b[i] == ',' {
				i = skipSpace(b, i+1)
			}
		}
		return m, i + 1
	case '[':
		list := []any{}
		i = skipSpace(b, i+1)
		for b[i] != ']' {
			var v any
			v, i = decodeValid(b, i)
			list = append(list, v)
			if i = skipSpace(b, i); b[i] == ',' {
				i = skipSpace(b, i+1)
			}
		}
		return list, i + 1
	case '"':
		end := stringEnd(b, i)
		return decodeString(b[i:end]), end
	case 't':
		return true, i + 4
	case 'f':
		return false, i + 5
	case 'n':
		return nil, i + 4
	}
	end := valueEnd(b, i)
	return json.Number(b[i:end]), end
}

// decodeString decodes a valid JSON string.
func decodeString(raw []byte) string {
	inner := raw[1 : len(raw)-1]
	if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
		return string(inner)
	}
	var s string // escapes, or bytes decoding replaces
	_ = json.Unmarshal(raw, &s)
	return s
}

// nonEmptyList reports whether raw is a list with at least one item.
func nonEmptyList(raw []byte) bool {
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	i := skipSpace(raw, 1)
	return i < len(raw) && raw[i] != ']'
}
