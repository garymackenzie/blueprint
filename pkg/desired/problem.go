package desired

import (
	"fmt"
	"strings"
)

// Pos is a position in a source file (1-based; 0 when unknown).
type Pos struct {
	Line, Col int
}

// Source is where a document came from: its file and the position of each
// field and map key in it, by path text.
type Source struct {
	File string
	pos  map[string]Pos
}

// At is the position of p, or of its nearest ancestor that has one.
func (s *Source) At(p Path) Pos {
	if s == nil {
		return Pos{}
	}
	for n := len(p); n >= 0; n-- {
		if pos, ok := s.pos[p[:n].String()]; ok {
			return pos
		}
	}
	return Pos{}
}

// ValidationError is one problem in a document, located as precisely as
// possible.
type ValidationError struct {
	File string
	Pos
	Path Path
	Msg  string
}

func (p ValidationError) Error() string {
	var b strings.Builder
	if p.File != "" {
		b.WriteString(p.File + ":")
		if p.Line > 0 {
			fmt.Fprintf(&b, "%d:%d:", p.Line, p.Col)
		}
		b.WriteString(" ")
	}
	if len(p.Path) > 0 {
		b.WriteString(p.Path.String() + ": ")
	}
	b.WriteString(p.Msg)
	return b.String()
}

// ValidationErrors is a list of problems.
type ValidationErrors []ValidationError

func (ps ValidationErrors) Error() string {
	lines := make([]string, len(ps))
	for i, p := range ps {
		lines[i] = p.Error()
	}
	return strings.Join(lines, "\n")
}

// Err is ps as an error, or nil when there are none.
func (ps ValidationErrors) Err() error {
	if len(ps) == 0 {
		return nil
	}
	return ps
}

// problemAt is a problem at p in the document from src (nil src: no file).
func problemAt(src *Source, p Path, format string, args ...any) ValidationError {
	pr := ValidationError{Path: p, Msg: fmt.Sprintf(format, args...), Pos: src.At(p)}
	if src != nil {
		pr.File = src.File
	}
	return pr
}
