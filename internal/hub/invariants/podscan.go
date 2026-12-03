package invariants

import (
	"encoding/json"
	"unicode/utf8"
)

// decodePod decodes a Pod's body into podBody: scanPod when it can, and
// otherwise decode (json.Unmarshal), which also records a malformed body
// as unknown. Only json.Unmarshal ever calls a body malformed, so the
// verdicts are those of decoding every body with it.
func decodePod(obj Object, o *Outcome) (podBody, bool) {
	if p, ok := scanPod(obj.Body); ok {
		return p, true
	}
	return decode[podBody](obj, o)
}

// scanPod decodes raw into a podBody in one pass over the bytes, with no
// reflection: decoding every Pod with json.Unmarshal was most of the
// invariants' cost in a drift comparison (ADR-0026's 2 ms budget).
//
// It handles the bodies agents send and gives up (false) on anything it
// isn't sure json.Unmarshal would decode the same way: JSON it can't
// accept strictly, a value of the wrong type, a field given twice, a key
// that is escaped, isn't ASCII or names a field only loosely ("host_pid"),
// an escaped image or name, a string that isn't UTF-8, deep nesting.
// Giving up is never a verdict: decodePod falls back to json.Unmarshal.
// FuzzScanPod holds every true result to json.Unmarshal's.
//
// The limits it returns alias raw, which the caller must not modify (a
// View's objects are read-only).
func scanPod(raw []byte) (podBody, bool) {
	var p podBody
	s := podScanner{b: raw}
	s.space()
	var seen uint32
	for more := s.enterStruct(); more; more = s.more('}') {
		if s.field(&seen, "spec") < 0 {
			s.skip()
			continue
		}
		var seen uint32
		for more := s.enterStruct(); more; more = s.more('}') {
			switch s.field(&seen, "hostnetwork", "hostpid", "hostipc", "containers", "initcontainers") {
			case 0:
				s.boolean(&p.Spec.HostNetwork)
			case 1:
				s.boolean(&p.Spec.HostPID)
			case 2:
				s.boolean(&p.Spec.HostIPC)
			case 3:
				p.Spec.Containers = s.containers()
			case 4:
				p.Spec.InitContainers = s.containers()
			default:
				s.skip()
			}
		}
	}
	s.space()
	if s.bad || s.i != len(s.b) {
		return podBody{}, false
	}
	return p, true
}

// maxScanDepth is how deeply scanPod follows nested values before giving
// up; trimmed Pod bodies nest about five deep.
const maxScanDepth = 64

// podScanner reads JSON from b at i. Once bad, it stays bad and i is at
// the end, so every loop stops.
type podScanner struct {
	b     []byte
	i     int
	depth int
	bad   bool
}

func (s *podScanner) fail() {
	s.bad, s.i = true, len(s.b)
}

func (s *podScanner) peek() byte {
	if s.i < len(s.b) {
		return s.b[s.i]
	}
	return 0
}

func (s *podScanner) space() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

// literal consumes word if it comes next. What follows it is checked by
// whoever reads on (a comma, a closing bracket or the end).
func (s *podScanner) literal(word string) bool {
	if len(s.b)-s.i >= len(word) && string(s.b[s.i:s.i+len(word)]) == word {
		s.i += len(word)
		return true
	}
	return false
}

// enterStruct starts an object decoded into a struct, reporting whether
// it has a member to read; null leaves the struct as it is, as decoding
// does. Loop over the members with more('}').
func (s *podScanner) enterStruct() bool {
	if s.literal("null") {
		return false
	}
	if s.peek() != '{' {
		s.fail()
		return false
	}
	return s.enter('}')
}

// field reads a member's key and returns the index of the struct field
// it names, ignoring ASCII case as json.Unmarshal does, or -1 for none:
// the caller then reads (or skips) the value. names are the fields in
// lower case; seen marks those met already. It gives up on a field given
// twice (decoding would merge or overwrite) and on any key it might match
// differently from json.Unmarshal: escaped, not ASCII, or equal to a name
// once '_' and '-' are dropped.
func (s *podScanner) field(seen *uint32, names ...string) int {
	key, plain := s.key()
	if !plain {
		s.fail()
		return -1
	}
	for f, name := range names {
		if foldEqual(key, name) {
			if *seen&(1<<f) != 0 {
				s.fail()
				return -1
			}
			*seen |= 1 << f
			return f
		}
	}
	var buf [32]byte
	loose := buf[:0]
	for _, c := range key {
		switch {
		case c >= utf8.RuneSelf:
			s.fail()
			return -1
		case c == '_' || c == '-':
		case len(loose) == len(buf):
			return -1 // longer than any name
		default:
			loose = append(loose, lower(c))
		}
	}
	for _, name := range names {
		if string(loose) == name {
			s.fail()
			return -1
		}
	}
	return -1
}

// foldEqual reports whether key is name, a lower-case ASCII word, in any
// ASCII case.
func foldEqual(key []byte, name string) bool {
	if len(key) != len(name) {
		return false
	}
	for i, c := range key {
		if lower(c) != name[i] {
			return false
		}
	}
	return true
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// enter consumes the '{' or '[' at i and reports whether a member or
// element follows; end is the closing bracket.
func (s *podScanner) enter(end byte) bool {
	if s.depth++; s.depth > maxScanDepth {
		s.fail()
		return false
	}
	s.i++
	s.space()
	if s.peek() == end {
		s.i++
		s.depth--
		return false
	}
	return true
}

// more follows a member or element, reporting whether another follows;
// end is the closing bracket.
func (s *podScanner) more(end byte) bool {
	s.space()
	switch s.peek() {
	case ',':
		s.i++
		s.space()
		return !s.bad
	case end:
		s.i++
		s.depth--
		return false
	}
	s.fail()
	return false
}

// key reads a member's key and the colon after it. plain says it has no
// escapes.
func (s *podScanner) key() (key []byte, plain bool) {
	key, plain = s.str()
	s.space()
	if s.peek() != ':' {
		s.fail()
		return nil, false
	}
	s.i++
	s.space()
	return key, plain
}

// skip consumes any value.
func (s *podScanner) skip() {
	switch c := s.peek(); {
	case c == '{':
		for more := s.enter('}'); more; more = s.more('}') {
			s.key()
			s.skip()
		}
	case c == '[':
		for more := s.enter(']'); more; more = s.more(']') {
			s.skip()
		}
	case c == '"':
		s.str()
	case c == '-' || '0' <= c && c <= '9':
		s.number()
	case s.literal("true"), s.literal("false"), s.literal("null"):
	default:
		s.fail()
	}
}

// str consumes a string and returns what is between its quotes. plain
// says it has no escapes, so those bytes are the string. It gives up on
// bytes that aren't UTF-8 and on escaped surrogates, which decoding
// replaces.
func (s *podScanner) str() (inner []byte, plain bool) {
	b := s.b
	if s.peek() != '"' {
		s.fail()
		return nil, false
	}
	start, ascii := s.i+1, true
	plain = true
	for j := start; j < len(b); {
		c := b[j]
		if c >= 0x20 && c < utf8.RuneSelf && c != '"' && c != '\\' { // most bytes
			j++
			continue
		}
		switch {
		case c == '"':
			if inner = b[start:j]; !ascii && !utf8.Valid(inner) {
				s.fail()
				return nil, false
			}
			s.i = j + 1
			return inner, plain
		case c >= utf8.RuneSelf:
			ascii = false
			j++
		case c == '\\':
			n := escapeLen(b[j:])
			if n == 0 {
				s.fail()
				return nil, false
			}
			plain = false
			j += n
		default: // a control character
			s.fail()
			return nil, false
		}
	}
	s.fail()
	return nil, false
}

// escapeLen is the length of the escape at the start of b, or 0 for one
// scanPod doesn't accept: invalid, or an escaped surrogate (D800-DFFF).
func escapeLen(b []byte) int {
	if len(b) < 2 {
		return 0
	}
	switch b[1] {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return 2
	case 'u':
		if len(b) >= 6 && hex4(b[2:6]) && (lower(b[2]) != 'd' || b[3] < '8') {
			return 6
		}
	}
	return 0
}

func hex4(b []byte) bool {
	for _, c := range b {
		if c = lower(c); (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// number consumes a number: -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func (s *podScanner) number() {
	b, j := s.b, s.i
	digits := func() bool {
		k := j
		for j < len(b) && '0' <= b[j] && b[j] <= '9' {
			j++
		}
		return j > k
	}
	if j < len(b) && b[j] == '-' {
		j++
	}
	if j < len(b) && b[j] == '0' {
		j++
	} else if !digits() {
		s.fail()
		return
	}
	if j < len(b) && b[j] == '.' {
		if j++; !digits() {
			s.fail()
			return
		}
	}
	if j < len(b) && (b[j] == 'e' || b[j] == 'E') {
		if j++; j < len(b) && (b[j] == '+' || b[j] == '-') {
			j++
		}
		if !digits() {
			s.fail()
			return
		}
	}
	s.i = j
}

// boolean decodes a bool; null leaves it as it is.
func (s *podScanner) boolean(dst *bool) {
	switch {
	case s.literal("true"):
		*dst = true
	case s.literal("false"):
		*dst = false
	case s.literal("null"):
	default:
		s.fail()
	}
}

// text decodes a string with no escapes; null leaves it as it is.
func (s *podScanner) text(dst *string) {
	if s.literal("null") {
		return
	}
	if inner, plain := s.str(); plain {
		*dst = string(inner)
	} else {
		s.fail()
	}
}

func (s *podScanner) containers() []container {
	if s.literal("null") {
		return nil
	}
	if s.peek() != '[' {
		s.fail()
		return nil
	}
	list := []container{}
	for more := s.enter(']'); more; more = s.more(']') {
		list = append(list, s.container())
	}
	return list
}

// container decodes one container; null is the zero container.
func (s *podScanner) container() container {
	var c container
	var seen uint32
	for more := s.enterStruct(); more; more = s.more('}') {
		switch s.field(&seen, "name", "image", "securitycontext", "resources") {
		case 0:
			s.text(&c.Name)
		case 1:
			s.text(&c.Image)
		case 2:
			var seen uint32
			for more := s.enterStruct(); more; more = s.more('}') {
				if s.field(&seen, "privileged") == 0 {
					c.SecurityContext.Privileged = s.optBool()
				} else {
					s.skip()
				}
			}
		case 3:
			var seen uint32
			for more := s.enterStruct(); more; more = s.more('}') {
				if s.field(&seen, "limits") == 0 {
					c.Resources.Limits = s.limits()
				} else {
					s.skip()
				}
			}
		default:
			s.skip()
		}
	}
	return c
}

// optBool decodes a *bool: null is nil.
func (s *podScanner) optBool() *bool {
	if s.literal("null") {
		return nil
	}
	var v bool
	s.boolean(&v)
	return &v
}

// limits decodes a map of raw values, keyed exactly (map keys aren't
// matched ignoring case).
func (s *podScanner) limits() map[string]json.RawMessage {
	if s.literal("null") {
		return nil
	}
	if s.peek() != '{' {
		s.fail()
		return nil
	}
	m := map[string]json.RawMessage{}
	for more := s.enter('}'); more; more = s.more('}') {
		key, plain := s.key()
		start := s.i
		s.skip()
		if _, dup := m[string(key)]; dup || !plain {
			s.fail()
			break
		}
		m[string(key)] = json.RawMessage(s.b[start:s.i])
	}
	return m
}
