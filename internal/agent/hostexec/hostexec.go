// Package hostexec runs fixed, read-only host commands for the node agent
// and its privileged helper: fixed PATH and locale, a timeout that a child
// holding the pipes can't outlast, and a cap on output. Commands come from
// code, never from the hub.
package hostexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner runs the OS drivers' read-only commands (osinv.Runner): a fixed
// PATH and locale, a timeout, and a cap on output.
type Runner struct {
	timeout time.Duration
	limit   int64
}

// New returns the production runner: 30 s per command, 16 MiB of output.
func New() Runner { return Runner{timeout: 30 * time.Second, limit: 16 << 20} }

// ErrOutputTooLarge means a command printed more than the runner reads.
var ErrOutputTooLarge = errors.New("command output too large")

// Run runs name with args and returns its standard output.
func (r Runner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed read-only commands from osinv, never input from the hub
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.WaitDelay = 2 * time.Second // a child that keeps the pipes open can't outlast the timeout
	var stdout limitedBuffer
	stdout.limit = r.limit
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if stdout.over {
		return nil, fmt.Errorf("%s: %w", name, ErrOutputTooLarge)
	}
	if err != nil {
		msg, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return nil, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return stdout.Bytes(), nil
}

// limitedBuffer keeps at most limit bytes and notes when more arrived. (Not
// an embedded bytes.Buffer: its ReadFrom would let io.Copy bypass Write.)
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int64
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - int64(b.buf.Len()); int64(len(p)) > room {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil // keep the command running; the result is discarded
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }
