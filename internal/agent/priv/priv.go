// Package priv is the node agent's privilege separation (ADR-0013): the
// privileged helper (`bp-agent priv`, started by systemd per connection on a
// local socket, as root, with no network) and the agent's client for it.
//
// The helper takes no input: it runs a fixed set of reads, redacts them
// (secret config values become salted fingerprints), writes one JSON report
// to the connection and exits. Secrets never reach the network-facing agent.
package priv

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

// DefaultSocket is where systemd listens for the helper (bp-agent-priv.socket).
const DefaultSocket = "/run/bp-agent-priv.sock"

// saltSize is the per-host fingerprint salt's length in bytes.
const saltSize = 32

// LoadSalt returns the host's fingerprint salt from dir, creating it (once,
// 0600) if absent. Only the helper can read it, so neither the agent nor the
// hub can test guesses against a fingerprint.
func LoadSalt(dir string) ([]byte, error) {
	path := filepath.Join(dir, "salt")
	b, err := os.ReadFile(path) //nolint:gosec // the helper's own state directory (systemd StateDirectory), not input
	if err == nil && len(b) == saltSize {
		return b, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading fingerprint salt: %w", err)
	}
	b = make([]byte, saltSize)
	if _, err = rand.Read(b); err != nil {
		return nil, fmt.Errorf("creating fingerprint salt: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".salt-*")
	if err != nil {
		return nil, fmt.Errorf("creating fingerprint salt: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := writeAndClose(tmp, b); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return nil, fmt.Errorf("saving fingerprint salt: %w", err)
	}
	return b, nil
}

func writeAndClose(f *os.File, b []byte) error {
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return fmt.Errorf("saving fingerprint salt: %w", err)
	}
	return nil
}

// Fingerprinter returns the function that replaces a secret value:
// "[redacted hmac:<16 hex>]", an HMAC-SHA256 of the value under salt.
func Fingerprinter(salt []byte) func(string) string {
	return func(v string) string {
		m := hmac.New(sha256.New, salt)
		m.Write([]byte(v))
		return "[redacted hmac:" + hex.EncodeToString(m.Sum(nil)[:8]) + "]"
	}
}

// Serve is the helper: it collects the privileged sections and writes them
// to w as JSON. stateDir holds the salt.
func Serve(ctx context.Context, w io.Writer, src osinv.Sources, stateDir string) error {
	salt, err := LoadSalt(stateDir)
	if err != nil {
		return err
	}
	p := osinv.CollectPrivileged(ctx, src, osinv.Redaction{
		Fingerprint: Fingerprinter(salt),
		NewMAC:      func() hash.Hash { return hmac.New(sha256.New, salt) },
	})
	if err := json.NewEncoder(w).Encode(p); err != nil {
		return fmt.Errorf("writing privileged report: %w", err)
	}
	return nil
}

// maxReport bounds a helper report the agent reads.
const maxReport = 16 << 20

// Client asks the helper for its report (osinv.PrivilegedSource).
type Client struct {
	Socket  string        // DefaultSocket if empty
	Timeout time.Duration // 60 s if zero
}

// Privileged connects to the helper's socket and reads its report. It
// returns osinv.ErrNoHelper if no helper is installed (no socket).
func (c Client) Privileged(ctx context.Context) (*osinv.Privileged, error) {
	sock, timeout := c.Socket, c.Timeout
	if sock == "" {
		sock = DefaultSocket
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT):
		return nil, osinv.ErrNoHelper
	case err != nil:
		return nil, fmt.Errorf("connecting to the privileged helper: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var p osinv.Privileged
	if err := json.NewDecoder(io.LimitReader(conn, maxReport)).Decode(&p); err != nil {
		return nil, fmt.Errorf("reading the privileged helper's report: %w", err)
	}
	if p.Version != osinv.PrivilegedVersion {
		return nil, fmt.Errorf("privileged helper report version %d, want %d (agent and helper binaries differ?)", p.Version, osinv.PrivilegedVersion)
	}
	return &p, nil
}
