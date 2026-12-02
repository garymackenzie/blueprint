package gitsync

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Commit is a Git commit as sync needs it.
type Commit struct {
	SHA       string
	Message   string
	Author    Person
	Committer Person
	When      time.Time
	Parents   []string
}

// Trailer returns the value of a "Key: value" line in the message's last
// paragraph, or "".
func (c Commit) Trailer(key string) string {
	msg := strings.TrimRight(c.Message, "\n")
	last := msg[strings.LastIndex(msg, "\n\n")+1:]
	for _, line := range strings.Split(last, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ExportCommit is a commit to make for a revision.
type ExportCommit struct {
	Message string
	Author  Person
	When    time.Time
}

// Errors from a Remote.
var (
	// ErrRemoteMoved means the branch is no longer at the commit a push
	// was built on.
	ErrRemoteMoved = errors.New("the Git branch moved")
	// ErrUnsafeTree means the commit has entries sync refuses to read
	// (symlinks, submodules) or files past the limits.
	ErrUnsafeTree = errors.New("unsafe repository content")
)

// Remote is a fleet's branch in a Git repository.
type Remote interface {
	// Tip fetches the branch and returns its commit, or "" when the
	// branch or repository is empty.
	Tip(ctx context.Context) (string, error)
	// Commit describes a fetched commit.
	Commit(ctx context.Context, sha string) (Commit, error)
	// FirstParents lists commits from tip back along first parents, up to
	// but not including stop, at most max, newest first.
	FirstParents(ctx context.Context, tip, stop string, max int) ([]Commit, error)
	// Files are the desired-state files under the fleet's path at sha,
	// with paths relative to it. Problems are a *desiredstore.ProblemsError
	// that is also ErrUnsafeTree.
	Files(ctx context.Context, sha string) ([]desired.SourceFile, error)
	// Push makes a commit on parent ("" for a new branch) whose files under
	// the fleet's path are exactly files, and pushes it without forcing.
	// It returns the new commit, or ErrRemoteMoved.
	Push(ctx context.Context, parent string, files []desired.SourceFile, c ExportCommit) (string, error)
}

// GoGit is a Remote backed by go-git, with objects kept in memory: nothing
// is checked out or written to disk.
type GoGit struct {
	cfg FleetConfig

	mu     sync.Mutex
	repo   *git.Repository
	signer *openpgp.Entity
}

// NewGoGit returns the fleet's Remote.
func NewGoGit(cfg FleetConfig) (*GoGit, error) {
	repo, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		return nil, fmt.Errorf("creating repository: %w", err)
	}
	if _, err = repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{cfg.URL}}); err != nil {
		return nil, fmt.Errorf("adding remote: %w", err)
	}
	g := &GoGit{cfg: cfg, repo: repo}
	if cfg.SigningKeyFile != "" {
		key, err := readSecret(cfg.SigningKeyFile)
		if err != nil {
			return nil, err
		}
		ring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(key))
		if err != nil || len(ring) == 0 || ring[0].PrivateKey == nil || ring[0].PrivateKey.Encrypted {
			return nil, fmt.Errorf("%w: %s must hold an unencrypted armored OpenPGP private key", ErrConfig, cfg.SigningKeyFile)
		}
		g.signer = ring[0]
	}
	return g, nil
}

// auth reads the token for each connection, so a rotated Secret is used.
func (g *GoGit) auth() (transport.AuthMethod, error) {
	token, err := readSecret(g.cfg.TokenFile)
	if err != nil || token == "" {
		return nil, err
	}
	return &githttp.BasicAuth{Username: g.cfg.Username, Password: token}, nil
}

func (g *GoGit) remoteRef() plumbing.ReferenceName {
	return plumbing.NewRemoteReferenceName("origin", g.cfg.Branch)
}

// Tip implements Remote.
func (g *GoGit) Tip(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fetch(ctx)
}

func (g *GoGit) fetch(ctx context.Context) (string, error) {
	auth, err := g.auth()
	if err != nil {
		return "", err
	}
	spec := gitconfig.RefSpec(fmt.Sprintf("+refs/heads/%s:%s", g.cfg.Branch, g.remoteRef()))
	err = g.repo.FetchContext(ctx, &git.FetchOptions{RemoteName: "origin", RefSpecs: []gitconfig.RefSpec{spec}, Auth: auth, Tags: git.NoTags})
	var noMatch git.NoMatchingRefSpecError
	switch {
	case errors.Is(err, transport.ErrEmptyRemoteRepository), errors.As(err, &noMatch):
		// No branch yet: forget any we knew.
		_ = g.repo.Storer.RemoveReference(g.remoteRef())
		return "", nil
	case err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate):
		return "", fmt.Errorf("fetching %s from %s: %w", g.cfg.Branch, g.cfg.URL, err)
	}
	ref, err := g.repo.Reference(g.remoteRef(), true)
	if err != nil {
		return "", fmt.Errorf("reading the fetched branch: %w", err)
	}
	return ref.Hash().String(), nil
}

func person(s object.Signature) Person { return Person{Name: s.Name, Email: s.Email} }

// Commit implements Remote.
func (g *GoGit) Commit(_ context.Context, sha string) (Commit, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, err := g.repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		return Commit{}, fmt.Errorf("reading commit %s: %w", sha, err)
	}
	return toCommit(c), nil
}

func toCommit(c *object.Commit) Commit {
	out := Commit{SHA: c.Hash.String(), Message: c.Message, Author: person(c.Author), Committer: person(c.Committer), When: c.Committer.When}
	for _, p := range c.ParentHashes {
		out.Parents = append(out.Parents, p.String())
	}
	return out
}

// FirstParents implements Remote.
func (g *GoGit) FirstParents(_ context.Context, tip, stop string, max int) ([]Commit, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []Commit
	h := plumbing.NewHash(tip)
	for len(out) < max && !h.IsZero() && h.String() != stop {
		c, err := g.repo.CommitObject(h)
		if err != nil {
			return nil, fmt.Errorf("reading commit %s: %w", h, err)
		}
		out = append(out, toCommit(c))
		h = plumbing.ZeroHash
		if len(c.ParentHashes) > 0 {
			h = c.ParentHashes[0]
		}
	}
	return out, nil
}

// Files implements Remote.
func (g *GoGit) Files(_ context.Context, sha string) ([]desired.SourceFile, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, err := g.repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		return nil, fmt.Errorf("reading commit %s: %w", sha, err)
	}
	tree, err := c.Tree()
	if err != nil {
		return nil, fmt.Errorf("reading commit %s: %w", sha, err)
	}
	if g.cfg.Path != "" {
		if tree, err = tree.Tree(g.cfg.Path); errors.Is(err, object.ErrDirectoryNotFound) {
			return nil, unsafeTree(desired.ValidationError{Msg: fmt.Sprintf("the commit has no %s directory", g.cfg.Path)})
		} else if err != nil {
			return nil, fmt.Errorf("reading %s in commit %s: %w", g.cfg.Path, sha, err)
		}
	}
	return readTree(g.repo.Storer, tree)
}

func unsafeTree(probs ...desired.ValidationError) error {
	return fmt.Errorf("%w: %w", ErrUnsafeTree, &desiredstore.ProblemsError{Problems: probs})
}

// hidden reports whether a path has a segment starting with '.'.
func hidden(p string) bool {
	return strings.HasPrefix(p, ".") || strings.Contains(p, "/.")
}

// readTree reads the YAML files of a tree, as untrusted input: hidden
// directories and other files are skipped; symlinks and submodules are
// refused; sizes are checked before contents are read.
func readTree(st storer.EncodedObjectStorer, tree *object.Tree) ([]desired.SourceFile, error) {
	var out []desired.SourceFile
	var probs desired.ValidationErrors
	var total int64
	w := object.NewTreeWalker(tree, true, nil)
	defer w.Close()
	for {
		name, entry, err := w.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("walking the tree: %w", err)
		}
		if hidden(name) {
			continue // .github/, .gitlab-ci.yml and the like are not desired state
		}
		switch entry.Mode {
		case filemode.Dir:
			continue
		case filemode.Regular, filemode.Executable, filemode.Deprecated:
		default: // symlinks, submodules
			probs = append(probs, desired.ValidationError{File: printable(name), Msg: "symlinks and submodules are not allowed under the fleet's path"})
			continue
		}
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		if len(out) >= limits.Files {
			return nil, unsafeTree(desired.ValidationError{Msg: fmt.Sprintf("more than %d files", limits.Files)})
		}
		if msg := desiredstore.CheckPath(name); msg != "" {
			probs = append(probs, desired.ValidationError{File: printable(name), Msg: msg})
			continue
		}
		size, data, err := readBlob(st, entry.Hash)
		if err != nil {
			return nil, err
		}
		if size > int64(limits.FileBytes) {
			probs = append(probs, desired.ValidationError{File: name, Msg: fmt.Sprintf("larger than %d bytes", limits.FileBytes)})
			continue
		}
		if total += size; total > limits.TotalBytes {
			return nil, unsafeTree(desired.ValidationError{Msg: fmt.Sprintf("more than %d bytes in all", limits.TotalBytes)})
		}
		out = append(out, desired.SourceFile{Path: name, Data: data})
	}
	if len(probs) > 0 {
		return nil, unsafeTree(probs...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// readBlob reads a blob's size and, within the limit, its contents.
func readBlob(st storer.EncodedObjectStorer, h plumbing.Hash) (int64, []byte, error) {
	obj, err := st.EncodedObject(plumbing.BlobObject, h)
	if err != nil {
		return 0, nil, fmt.Errorf("reading blob %s: %w", h, err)
	}
	if obj.Size() > int64(limits.FileBytes) {
		return obj.Size(), nil, nil
	}
	rd, err := obj.Reader()
	if err != nil {
		return 0, nil, fmt.Errorf("reading blob %s: %w", h, err)
	}
	defer func() { _ = rd.Close() }()
	data, err := io.ReadAll(io.LimitReader(rd, int64(limits.FileBytes)+1))
	if err != nil {
		return 0, nil, fmt.Errorf("reading blob %s: %w", h, err)
	}
	return int64(len(data)), data, nil
}

// printable quotes a name with control characters.
func printable(p string) string {
	if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Sprintf("%q", p)
	}
	return p
}

// Push implements Remote.
func (g *GoGit) Push(ctx context.Context, parent string, files []desired.SourceFile, c ExportCommit) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	tip, err := g.fetch(ctx)
	if err != nil {
		return "", err
	}
	if tip != parent {
		return "", ErrRemoteMoved
	}
	st := g.repo.Storer
	var base *object.Tree
	var parents []plumbing.Hash
	if parent != "" {
		pc, cErr := g.repo.CommitObject(plumbing.NewHash(parent))
		if cErr != nil {
			return "", fmt.Errorf("reading commit %s: %w", parent, cErr)
		}
		if base, err = pc.Tree(); err != nil {
			return "", fmt.Errorf("reading commit %s: %w", parent, err)
		}
		parents = []plumbing.Hash{pc.Hash}
	}
	fleetTree, err := buildTree(st, files)
	if err != nil {
		return "", err
	}
	root, err := splice(st, base, splitPath(g.cfg.Path), fleetTree)
	if err != nil {
		return "", err
	}
	commit := &object.Commit{
		// People have no e-mail address in Blueprint: they sign as the hub.
		Author:       object.Signature{Name: c.Author.Name, Email: cmp.Or(c.Author.Email, g.cfg.Committer.Email), When: c.When},
		Committer:    object.Signature{Name: g.cfg.Committer.Name, Email: g.cfg.Committer.Email, When: c.When},
		Message:      c.Message,
		TreeHash:     root,
		ParentHashes: parents,
	}
	if g.signer != nil {
		if commit.PGPSignature, err = sign(st, commit, g.signer); err != nil {
			return "", err
		}
	}
	hash, err := store(st, commit)
	if err != nil {
		return "", err
	}
	local := plumbing.NewBranchReferenceName("blueprint-export")
	if err = st.SetReference(plumbing.NewHashReference(local, hash)); err != nil {
		return "", fmt.Errorf("recording the commit: %w", err)
	}
	auth, err := g.auth()
	if err != nil {
		return "", err
	}
	spec := gitconfig.RefSpec(fmt.Sprintf("%s:refs/heads/%s", local, g.cfg.Branch))
	err = g.repo.PushContext(ctx, &git.PushOptions{RemoteName: "origin", RefSpecs: []gitconfig.RefSpec{spec}, Auth: auth})
	switch {
	case errors.Is(err, git.ErrForceNeeded), err != nil && strings.Contains(err.Error(), "non-fast-forward"):
		return "", ErrRemoteMoved
	case err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate):
		return "", fmt.Errorf("pushing to %s: %w", g.cfg.URL, err)
	}
	if err = st.SetReference(plumbing.NewHashReference(g.remoteRef(), hash)); err != nil {
		return "", fmt.Errorf("recording the pushed branch: %w", err)
	}
	return hash.String(), nil
}

func splitPath(p string) []string {
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

type encodable interface {
	Encode(plumbing.EncodedObject) error
}

func store(st storer.EncodedObjectStorer, o encodable) (plumbing.Hash, error) {
	obj := st.NewEncodedObject()
	if err := o.Encode(obj); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("encoding object: %w", err)
	}
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("storing object: %w", err)
	}
	return h, nil
}

// buildTree stores files (relative, '/'-separated paths) as a tree.
func buildTree(st storer.EncodedObjectStorer, files []desired.SourceFile) (plumbing.Hash, error) {
	type dir struct {
		files map[string]plumbing.Hash
		dirs  map[string]*dir
	}
	newDir := func() *dir { return &dir{files: map[string]plumbing.Hash{}, dirs: map[string]*dir{}} }
	root := newDir()
	for _, f := range files {
		blob := st.NewEncodedObject()
		blob.SetType(plumbing.BlobObject)
		w, err := blob.Writer()
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("storing %s: %w", f.Path, err)
		}
		if _, err = w.Write(f.Data); err != nil {
			return plumbing.ZeroHash, fmt.Errorf("storing %s: %w", f.Path, err)
		}
		if err = w.Close(); err != nil {
			return plumbing.ZeroHash, fmt.Errorf("storing %s: %w", f.Path, err)
		}
		h, err := st.SetEncodedObject(blob)
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("storing %s: %w", f.Path, err)
		}
		parts := strings.Split(f.Path, "/")
		d := root
		for _, p := range parts[:len(parts)-1] {
			if d.dirs[p] == nil {
				d.dirs[p] = newDir()
			}
			d = d.dirs[p]
		}
		d.files[parts[len(parts)-1]] = h
	}
	var write func(d *dir) (plumbing.Hash, error)
	write = func(d *dir) (plumbing.Hash, error) {
		t := &object.Tree{}
		for name, h := range d.files {
			t.Entries = append(t.Entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: h})
		}
		for name, sub := range d.dirs {
			h, err := write(sub)
			if err != nil {
				return plumbing.ZeroHash, err
			}
			t.Entries = append(t.Entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: h})
		}
		sortEntries(t.Entries)
		return store(st, t)
	}
	return write(root)
}

// sortEntries orders tree entries as Git does: by name, with directories
// compared as if they ended in '/'.
func sortEntries(es []object.TreeEntry) {
	key := func(e object.TreeEntry) string {
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	sort.Slice(es, func(i, j int) bool { return key(es[i]) < key(es[j]) })
}

// splice returns base with the subtree at dirs replaced by sub; the rest
// of the repository is kept.
func splice(st storer.EncodedObjectStorer, base *object.Tree, dirs []string, sub plumbing.Hash) (plumbing.Hash, error) {
	if len(dirs) == 0 {
		return sub, nil
	}
	t := &object.Tree{}
	var child *object.Tree
	if base != nil {
		for _, e := range base.Entries {
			if e.Name == dirs[0] {
				if e.Mode == filemode.Dir {
					var err error
					if child, err = object.GetTree(st, e.Hash); err != nil {
						return plumbing.ZeroHash, fmt.Errorf("reading %s: %w", path.Join(dirs...), err)
					}
				}
				continue
			}
			t.Entries = append(t.Entries, e)
		}
	}
	h, err := splice(st, child, dirs[1:], sub)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	t.Entries = append(t.Entries, object.TreeEntry{Name: dirs[0], Mode: filemode.Dir, Hash: h})
	sortEntries(t.Entries)
	return store(st, t)
}

// sign returns an armored detached signature of the commit.
func sign(st storer.EncodedObjectStorer, c *object.Commit, key *openpgp.Entity) (string, error) {
	obj := st.NewEncodedObject()
	if err := c.EncodeWithoutSignature(obj); err != nil {
		return "", fmt.Errorf("encoding commit: %w", err)
	}
	rd, err := obj.Reader()
	if err != nil {
		return "", fmt.Errorf("encoding commit: %w", err)
	}
	defer func() { _ = rd.Close() }()
	var sig bytes.Buffer
	if err = openpgp.ArmoredDetachSign(&sig, key, rd, nil); err != nil {
		return "", fmt.Errorf("signing commit: %w", err)
	}
	return sig.String(), nil
}
