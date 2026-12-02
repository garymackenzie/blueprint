package desired

import (
	"errors"
	"fmt"
	"strings"
)

// Path is a location in a document: field names and map keys, e.g.
// os, sysctls, net.ipv4.ip_forward. Its text form (String, ParsePath) puts
// a segment in brackets unless it is only letters, digits, '_' and '-':
// "os.sysctls[net.ipv4.ip_forward]".
type Path []string

// ErrPath means a path's text form is malformed.
var ErrPath = errors.New("malformed path")

func plainSegment(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// String is the path's text form.
func (p Path) String() string {
	var b strings.Builder
	for i, s := range p {
		switch {
		case !plainSegment(s):
			b.WriteString("[" + s + "]")
		case i > 0:
			b.WriteString("." + s)
		default:
			b.WriteString(s)
		}
	}
	return b.String()
}

// MarshalText encodes p as its text form, so JSON shows
// "os.sysctls[vm.swappiness]".
func (p Path) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

// UnmarshalText parses p's text form.
func (p *Path) UnmarshalText(b []byte) error {
	q, err := ParsePath(string(b))
	if err != nil {
		return err
	}
	*p = q
	return nil
}

// Child returns p extended by seg, without sharing p's backing array.
func (p Path) Child(seg string) Path {
	out := make(Path, len(p), len(p)+1)
	copy(out, p)
	return append(out, seg)
}

// HasPrefix reports whether q is p or an ancestor of p.
func (p Path) HasPrefix(q Path) bool {
	if len(q) > len(p) {
		return false
	}
	for i := range q {
		if p[i] != q[i] {
			return false
		}
	}
	return true
}

// ParsePath parses a path's text form.
func ParsePath(s string) (Path, error) {
	var p Path
	for i := 0; i < len(s); {
		switch {
		case s[i] == '[':
			end := strings.IndexByte(s[i:], ']')
			if end <= 1 {
				return nil, fmt.Errorf("%w %q: unclosed or empty [ ]", ErrPath, s)
			}
			p = append(p, s[i+1:i+end])
			i += end + 1
		case s[i] == '.' && len(p) > 0 && i+1 < len(s) && s[i+1] != '[' && s[i+1] != '.':
			i++
		case s[i] == '.':
			return nil, fmt.Errorf("%w %q: misplaced '.'", ErrPath, s)
		default:
			j := i
			for j < len(s) && s[j] != '.' && s[j] != '[' {
				j++
			}
			if seg := s[i:j]; !plainSegment(seg) {
				return nil, fmt.Errorf("%w %q: put %q in [ ]", ErrPath, s, seg)
			}
			if len(p) > 0 && (i == 0 || s[i-1] != '.') {
				return nil, fmt.Errorf("%w %q: missing '.' before %q", ErrPath, s, s[i:j])
			}
			p = append(p, s[i:j])
			i = j
		}
	}
	if len(p) == 0 {
		return nil, fmt.Errorf("%w: empty", ErrPath)
	}
	return p, nil
}
