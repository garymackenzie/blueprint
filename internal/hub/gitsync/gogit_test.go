package gitsync

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

func TestMain(m *testing.M) {
	// Serve file:// repositories in-process (go-git's own server), so the
	// tests need no git binary.
	client.InstallProtocol("file", server.NewClient(server.NewFilesystemLoader(osfs.New("/"))))
	os.Exit(m.Run())
}

// bareRepo makes an empty bare repository and returns its URL and a handle
// for writing commits into it "by hand", as a person would push them.
func bareRepo(t *testing.T) (string, *git.Repository) {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + dir, repo
}

// entry is a file to commit; mode zero means a regular file.
type entry struct {
	data string
	mode filemode.FileMode
}

// humanCommit writes a commit with exactly these paths onto branch main
// (on top of its current tip) and returns it.
func humanCommit(t *testing.T, repo *git.Repository, msg string, files map[string]entry) string {
	t.Helper()
	st := repo.Storer
	var parents []plumbing.Hash
	if ref, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true); err == nil {
		parents = []plumbing.Hash{ref.Hash()}
	}
	var sf []desired.SourceFile
	special := map[string]filemode.FileMode{}
	for p, e := range files {
		sf = append(sf, desired.SourceFile{Path: p, Data: []byte(e.data)})
		if e.mode != 0 {
			special[p] = e.mode
		}
	}
	root, err := buildTree(st, sf)
	if err != nil {
		t.Fatal(err)
	}
	if len(special) > 0 {
		root = setModes(t, repo, root, "", special)
	}
	when := time.Unix(1_800_000_000+int64(len(parents)), 0).UTC()
	c := &object.Commit{
		Author:    object.Signature{Name: "Hana", Email: "hana@example.com", When: when},
		Committer: object.Signature{Name: "Forge", Email: "forge@example.com", When: when}, Message: msg, TreeHash: root, ParentHashes: parents,
	}
	h, err := store(st, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), h)); err != nil {
		t.Fatal(err)
	}
	return h.String()
}

// setModes rewrites the modes of some entries (symlinks, submodules).
func setModes(t *testing.T, repo *git.Repository, h plumbing.Hash, dir string, modes map[string]filemode.FileMode) plumbing.Hash {
	t.Helper()
	tree, err := object.GetTree(repo.Storer, h)
	if err != nil {
		t.Fatal(err)
	}
	out := &object.Tree{}
	for _, e := range tree.Entries {
		p := strings.TrimPrefix(dir+"/"+e.Name, "/")
		if e.Mode == filemode.Dir {
			e.Hash = setModes(t, repo, e.Hash, p, modes)
		} else if m, ok := modes[p]; ok {
			e.Mode = m
		}
		out.Entries = append(out.Entries, e)
	}
	nh, err := store(repo.Storer, out)
	if err != nil {
		t.Fatal(err)
	}
	return nh
}

func remote(t *testing.T, url, path string) *GoGit {
	t.Helper()
	cfg := FleetConfig{Fleet: "retail", URL: url, Branch: "main", Path: path, Direction: Both, Committer: Person{Name: "Blueprint", Email: "bp@hub"}}
	g, err := NewGoGit(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func sf(kv ...string) []desired.SourceFile {
	var out []desired.SourceFile
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, desired.SourceFile{Path: kv[i], Data: []byte(kv[i+1])})
	}
	return out
}

func TestPushAndRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url, bare := bareRepo(t)
	g := remote(t, url, "fleets/retail")

	if tip, err := g.Tip(ctx); err != nil || tip != "" {
		t.Fatalf("empty repository: %q %v", tip, err)
	}
	when := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	first, err := g.Push(ctx, "", sf("global.yaml", "a: 1\n", "sites/s1.yaml", "b: 2\n"),
		ExportCommit{Message: "first\n\nBlueprint-Revision: 1\n", Author: Person{Name: "ana", Email: "ana@bp"}, When: when})
	if err != nil {
		t.Fatal(err)
	}
	// A person adds files elsewhere in the repository.
	ref, _ := bare.Reference(plumbing.NewBranchReferenceName("main"), true)
	if ref.Hash().String() != first {
		t.Fatalf("branch at %s, pushed %s", ref.Hash(), first)
	}
	c, _ := bare.CommitObject(ref.Hash())
	tree, _ := c.Tree()
	var paths []string
	_ = tree.Files().ForEach(func(f *object.File) error { paths = append(paths, f.Name); return nil })
	if !cmp.Equal(paths, []string{"fleets/retail/global.yaml", "fleets/retail/sites/s1.yaml"}) {
		t.Errorf("paths %q", paths)
	}

	g2 := remote(t, url, "fleets/retail") // another replica
	tip, err := g2.Tip(ctx)
	if err != nil || tip != first {
		t.Fatalf("tip %q %v", tip, err)
	}
	files, err := g2.Files(ctx, tip)
	if err != nil || !cmp.Equal(files, sf("global.yaml", "a: 1\n", "sites/s1.yaml", "b: 2\n")) {
		t.Fatalf("files %v %v", files, err)
	}
	info, err := g2.Commit(ctx, tip)
	if err != nil || info.Author.Name != "ana" || info.Committer.Name != "Blueprint" || info.Trailer("Blueprint-Revision") != "1" || !info.When.Equal(when) {
		t.Fatalf("commit %+v %v", info, err)
	}

	// The second push replaces the fleet's files and keeps everything else.
	second, err := g.Push(ctx, first, sf("global.yaml", "a: 2\n"), ExportCommit{Message: "second", Author: Person{Name: "ana"}, When: when})
	if err != nil {
		t.Fatal(err)
	}
	if files, _ = g2.Files(ctx, second); files != nil {
		t.Error("read a commit this replica hasn't fetched")
	}
	if tip, _ = g2.Tip(ctx); tip != second {
		t.Fatalf("tip %s, want %s", tip, second)
	}
	if files, err = g2.Files(ctx, second); err != nil || !cmp.Equal(files, sf("global.yaml", "a: 2\n")) {
		t.Errorf("after the second push: %v %v", files, err)
	}
	log, err := g2.FirstParents(ctx, second, "", 10)
	if err != nil || len(log) != 2 || log[0].SHA != second || log[1].SHA != first {
		t.Errorf("first parents %+v %v", log, err)
	}
	if log, _ = g2.FirstParents(ctx, second, first, 10); len(log) != 1 {
		t.Errorf("first parents to %s: %d", first, len(log))
	}

	// Pushing on an old parent is refused, never forced.
	if _, err = g.Push(ctx, first, sf("global.yaml", "a: 3\n"), ExportCommit{Message: "stale", When: when}); !errors.Is(err, ErrRemoteMoved) {
		t.Errorf("stale push: %v", err)
	}
}

func TestPushKeepsOtherFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url, bare := bareRepo(t)
	human := humanCommit(t, bare, "readme", map[string]entry{"README.md": {data: "hi"}, "fleets/lab/global.yaml": {data: "lab"}, "fleets/retail/old.yaml": {data: "old"}})
	g := remote(t, url, "fleets/retail")
	tip, _ := g.Tip(ctx)
	if tip != human {
		t.Fatalf("tip %s", tip)
	}
	next, err := g.Push(ctx, tip, sf("global.yaml", "new"), ExportCommit{Message: "m", When: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := bare.CommitObject(plumbing.NewHash(next))
	tree, _ := c.Tree()
	var paths []string
	_ = tree.Files().ForEach(func(f *object.File) error { paths = append(paths, f.Name); return nil })
	if !cmp.Equal(paths, []string{"README.md", "fleets/lab/global.yaml", "fleets/retail/global.yaml"}) {
		t.Errorf("paths %q", paths)
	}
	if c.ParentHashes[0].String() != human {
		t.Error("not built on the branch tip")
	}
}

func TestFilesUntrusted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name  string
		files map[string]entry
		want  string // a problem; "" for success
		paths []string
	}{
		{"skips hidden and other files", map[string]entry{
			"f/global.yaml": {data: "g"}, "f/.github/ci.yaml": {data: "x"}, "f/README.md": {data: "r"}, "f/sites/a.yml": {data: "a"}, "other/x.yaml": {data: "o"},
		}, "", []string{"global.yaml", "sites/a.yml"}},
		{"symlink", map[string]entry{"f/global.yaml": {data: "g"}, "f/link.yaml": {data: "/etc/passwd", mode: filemode.Symlink}}, "link.yaml: symlinks and submodules are not allowed", nil},
		{"symlink to a directory", map[string]entry{"f/global.yaml": {data: "g"}, "f/sites": {data: "/", mode: filemode.Symlink}}, "sites: symlinks", nil},
		{"submodule", map[string]entry{"f/global.yaml": {data: "g"}, "f/sub": {data: "x", mode: filemode.Submodule}}, "sub: symlinks and submodules", nil},
		{"odd names", map[string]entry{"f/a b.yaml": {data: "g"}}, "a b.yaml: want a relative path", nil},
		{"no fleet directory", map[string]entry{"other/global.yaml": {data: "g"}}, "the commit has no f directory", nil},
		{"too big", map[string]entry{"f/global.yaml": {data: strings.Repeat("#", limits.FileBytes+1)}}, "larger than", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			url, bare := bareRepo(t)
			sha := humanCommit(t, bare, "m", tt.files)
			g := remote(t, url, "f")
			if _, err := g.Tip(ctx); err != nil {
				t.Fatal(err)
			}
			files, err := g.Files(ctx, sha)
			if tt.want == "" {
				var got []string
				for _, f := range files {
					got = append(got, f.Path)
				}
				if err != nil || !cmp.Equal(got, tt.paths) {
					t.Fatalf("files %q, %v", got, err)
				}
				return
			}
			var pe *desiredstore.ProblemsError
			if !errors.Is(err, ErrUnsafeTree) || !errors.As(err, &pe) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSignedCommits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key, err := openpgp.NewEntity("Blueprint", "", "bp@hub", nil)
	if err != nil {
		t.Fatal(err)
	}
	var priv, pub bytes.Buffer
	w, _ := armorWriter(&priv, "PGP PRIVATE KEY BLOCK")
	if err = key.SerializePrivate(w, nil); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	w, _ = armorWriter(&pub, "PGP PUBLIC KEY BLOCK")
	if err = key.Serialize(w); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	keyFile := filepath.Join(t.TempDir(), "key.asc")
	if err = os.WriteFile(keyFile, priv.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	url, bare := bareRepo(t)
	g, err := NewGoGit(FleetConfig{Fleet: "retail", URL: url, Branch: "main", SigningKeyFile: keyFile, Committer: Person{Name: "Blueprint"}})
	if err != nil {
		t.Fatal(err)
	}
	sha, err := g.Push(ctx, "", sf("global.yaml", "g"), ExportCommit{Message: "signed", When: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := bare.CommitObject(plumbing.NewHash(sha))
	if _, err = c.Verify(pub.String()); err != nil {
		t.Errorf("signature: %v", err)
	}

	if err = os.WriteFile(keyFile, pub.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = NewGoGit(FleetConfig{URL: url, SigningKeyFile: keyFile}); !errors.Is(err, ErrConfig) {
		t.Errorf("a public key as the signing key: %v", err)
	}
	if _, err = NewGoGit(FleetConfig{URL: url, SigningKeyFile: keyFile + ".missing"}); err == nil {
		t.Error("a missing key file was accepted")
	}
}

func TestAuthReadsTokenEachTime(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "token")
	g := &GoGit{cfg: FleetConfig{Username: "x-access-token", TokenFile: tokenFile}}
	if _, err := g.auth(); err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), tokenFile) {
		t.Errorf("missing token file: %v", err)
	}
	for _, tok := range []string{"s3cret", "rotated"} {
		if err := os.WriteFile(tokenFile, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		a, err := g.auth()
		if err != nil || !strings.Contains(a.String(), "x-access-token") || strings.Contains(a.String(), tok) {
			t.Errorf("auth %v %v", a, err)
		}
	}
	if a, err := (&GoGit{}).auth(); a != nil || err != nil {
		t.Errorf("no token file: %v %v", a, err)
	}
}

func armorWriter(w io.Writer, blockType string) (io.WriteCloser, error) {
	return armor.Encode(w, blockType, nil)
}

func TestTrailer(t *testing.T) {
	t.Parallel()
	c := Commit{Message: "Subject\n\nBody: not a trailer here\n\nBlueprint-Revision: 12\nBlueprint-Tree: sha256:ab\n"}
	if c.Trailer("Blueprint-Revision") != "12" || c.Trailer("Blueprint-Tree") != "sha256:ab" || c.Trailer("Body") != "" {
		t.Errorf("trailers of %q", c.Message)
	}
	if (Commit{Message: "one line"}).Trailer("x") != "" {
		t.Error("a trailer in a one-line message")
	}
}
