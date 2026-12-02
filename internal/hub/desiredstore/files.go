package desiredstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Limits bound a revision (ADR-0023). Zero fields take the defaults.
type Limits struct {
	FileBytes  int   // one file; default 8 MiB, as `bp desired validate`
	TotalBytes int64 // all files; default 32 MiB
	Files      int   // number of files; default 50,000
}

// DefaultLimits are the limits when none are set.
var DefaultLimits = Limits{FileBytes: 8 << 20, TotalBytes: 32 << 20, Files: 50_000}

func (l Limits) orDefaults() Limits {
	if l.FileBytes <= 0 {
		l.FileBytes = DefaultLimits.FileBytes
	}
	if l.TotalBytes <= 0 {
		l.TotalBytes = DefaultLimits.TotalBytes
	}
	if l.Files <= 0 {
		l.Files = DefaultLimits.Files
	}
	return l
}

// MaxMessage bounds a revision message, in bytes.
const MaxMessage = 4096

// pathRE is a relative path of plain segments ending in .yaml or .yml.
var pathRE = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*\.ya?ml$`)

// MaxPath bounds a file path, in bytes.
const MaxPath = 512

// CheckPath reports what is wrong with a file path, or "". Paths are
// relative, use '/', and have no empty, "." or ".." segments and no
// hidden (dot) segments.
func CheckPath(p string) string {
	switch {
	case len(p) > MaxPath:
		return fmt.Sprintf("paths are at most %d bytes", MaxPath)
	case !pathRE.MatchString(p):
		return "want a relative path of letters, digits and ._- segments ending in .yaml or .yml, with no hidden segments"
	}
	return ""
}

// checkFiles applies the limits and path rules and sorts files by path.
// The problems name the file.
func checkFiles(files []desired.SourceFile, l Limits) ([]desired.SourceFile, desired.ValidationErrors) {
	l = l.orDefaults()
	var probs desired.ValidationErrors
	if len(files) > l.Files {
		return nil, desired.ValidationErrors{{Msg: fmt.Sprintf("%d files; at most %d", len(files), l.Files)}}
	}
	if len(files) == 0 {
		return nil, desired.ValidationErrors{{Msg: "no files"}}
	}
	out := make([]desired.SourceFile, len(files))
	copy(out, files)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	var total int64
	for i, f := range out {
		if msg := CheckPath(f.Path); msg != "" {
			probs = append(probs, desired.ValidationError{File: printable(f.Path), Msg: msg})
		}
		if i > 0 && out[i-1].Path == f.Path {
			probs = append(probs, desired.ValidationError{File: printable(f.Path), Msg: "the same path twice"})
		}
		if len(f.Data) > l.FileBytes {
			probs = append(probs, desired.ValidationError{File: printable(f.Path), Msg: fmt.Sprintf("larger than %d bytes", l.FileBytes)})
		}
		if !utf8.Valid(f.Data) {
			probs = append(probs, desired.ValidationError{File: printable(f.Path), Msg: "not UTF-8 text"})
		}
		total += int64(len(f.Data))
	}
	if total > l.TotalBytes {
		probs = append(probs, desired.ValidationError{Msg: fmt.Sprintf("%d bytes in all; at most %d", total, l.TotalBytes)})
	}
	return out, probs
}

// printable quotes a path that isn't plain, so a hostile name can't
// forge output lines.
func printable(p string) string {
	if len(p) > MaxPath {
		p = p[:MaxPath] + "..."
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == utf8.RuneError }) {
		return fmt.Sprintf("%q", p)
	}
	return p
}

// TreeDigest is "sha256:" and the hex SHA-256 of files' paths and contents,
// in path order: equal for identical file trees (ADR-0023). files must be
// sorted by path.
func TreeDigest(files []desired.SourceFile) string {
	h := sha256.New()
	for _, f := range files {
		sum := sha256.Sum256(f.Data)
		h.Write([]byte(f.Path + "\x00" + hex.EncodeToString(sum[:]) + "\n")) // a hash never fails
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
