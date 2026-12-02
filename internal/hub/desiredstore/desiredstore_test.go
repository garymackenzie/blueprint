package desiredstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

func TestCheckFiles(t *testing.T) {
	t.Parallel()
	f := func(p, data string) desired.SourceFile { return desired.SourceFile{Path: p, Data: []byte(data)} }
	tests := []struct {
		name  string
		files []desired.SourceFile
		want  string // in the problems; "" for none
	}{
		{"ok", []desired.SourceFile{f("sites/b.yaml", "x"), f("a.yml", "y")}, ""},
		{"none", nil, "no files"},
		{"dot dot", []desired.SourceFile{f("a/../b.yaml", "")}, "want a relative path"},
		{"absolute", []desired.SourceFile{f("/etc/a.yaml", "")}, "want a relative path"},
		{"hidden", []desired.SourceFile{f("a/.b.yaml", "")}, "want a relative path"},
		{"backslash", []desired.SourceFile{f("a\\b.yaml", "")}, "want a relative path"},
		{"empty segment", []desired.SourceFile{f("a//b.yaml", "")}, "want a relative path"},
		{"long", []desired.SourceFile{f(strings.Repeat("a", MaxPath)+".yaml", "")}, "at most 512 bytes"},
		{"duplicate", []desired.SourceFile{f("a.yaml", ""), f("a.yaml", "")}, "the same path twice"},
		{"binary", []desired.SourceFile{{Path: "a.yaml", Data: []byte{0xc3}}}, "not UTF-8"},
		{"control in name", []desired.SourceFile{f("a\tb.yaml", "")}, `"a\tb.yaml"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, probs := checkFiles(tt.files, Limits{})
			if tt.want == "" {
				if probs.Err() != nil || got[0].Path != "a.yml" {
					t.Fatalf("checkFiles = %v, %v", got, probs)
				}
				return
			}
			if !strings.Contains(probs.Error(), tt.want) {
				t.Errorf("problems %q, want %q", probs.Error(), tt.want)
			}
		})
	}
}

func TestLimitsApply(t *testing.T) {
	t.Parallel()
	l := Limits{FileBytes: 4, TotalBytes: 6, Files: 2}
	for want, fs := range map[string][]desired.SourceFile{
		"larger than 4 bytes": {{Path: "a.yaml", Data: []byte("12345")}},
		"7 bytes in all":      {{Path: "a.yaml", Data: []byte("1234")}, {Path: "b.yaml", Data: []byte("123")}},
		"3 files; at most 2":  {{Path: "a.yaml"}, {Path: "b.yaml"}, {Path: "c.yaml"}},
	} {
		if _, probs := checkFiles(fs, l); !strings.Contains(probs.Error(), want) {
			t.Errorf("problems %q, want %q", probs.Error(), want)
		}
	}
	if d := (Limits{}).orDefaults(); d != DefaultLimits {
		t.Errorf("defaults = %+v", d)
	}
}

func TestTreeDigest(t *testing.T) {
	t.Parallel()
	a := []desired.SourceFile{{Path: "a.yaml", Data: []byte("x")}, {Path: "b.yaml", Data: []byte("y")}}
	renamed := []desired.SourceFile{{Path: "a.yaml", Data: []byte("x")}, {Path: "c.yaml", Data: []byte("y")}}
	edited := []desired.SourceFile{{Path: "a.yaml", Data: []byte("x")}, {Path: "b.yaml", Data: []byte("z")}}
	d := TreeDigest(a)
	if !strings.HasPrefix(d, "sha256:") || len(d) != 71 || d != TreeDigest(a) {
		t.Fatalf("TreeDigest = %q", d)
	}
	if d == TreeDigest(renamed) || d == TreeDigest(edited) {
		t.Error("a rename or an edit kept the tree digest")
	}
}

func TestCacheEvicts(t *testing.T) {
	t.Parallel()
	c := newSetCache(2)
	a, b, d := &desired.Set{Fleet: "a"}, &desired.Set{Fleet: "b"}, &desired.Set{Fleet: "d"}
	c.put(1, a)
	c.put(2, b)
	c.get(1)
	c.put(1, a)
	c.put(3, d)
	if c.get(1) != a || c.get(2) != nil || c.get(3) != d {
		t.Error("the least recently used entry should go")
	}
}

func TestParseID(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]ID{"42": 42, "r7": 7} {
		if got, err := ParseID(in); err != nil || got != want {
			t.Errorf("ParseID(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "0", "-1", "x", "r"} {
		if _, err := ParseID(in); !errors.Is(err, ErrBadID) {
			t.Errorf("ParseID(%q): %v", in, err)
		}
	}
	if ID(5).String() != "5" {
		t.Error("String")
	}
}

func TestErrorTexts(t *testing.T) {
	t.Parallel()
	for _, e := range []error{&ConflictError{Head: 3}, &NeedsAdminError{Scopes: []string{"Global"}}, &ProblemsError{Problems: desired.ValidationErrors{{Msg: "x"}}}} {
		if e.Error() == "" {
			t.Errorf("%T has no text", e)
		}
	}
	if !strings.Contains((&ConflictError{Head: 3}).Error(), "head is 3") {
		t.Error("conflict text")
	}
}
