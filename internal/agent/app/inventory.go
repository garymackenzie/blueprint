package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

// execRunner runs the OS drivers' read-only commands (osinv.Runner): a
// fixed PATH and locale, a timeout, and a cap on output.
type execRunner struct {
	timeout time.Duration
	limit   int64
}

// newExecRunner returns the production runner.
func newExecRunner() execRunner { return execRunner{timeout: 30 * time.Second, limit: 16 << 20} }

// errOutputTooLarge means a command printed more than the runner reads.
var errOutputTooLarge = errors.New("command output too large")

func (r execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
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
		return nil, fmt.Errorf("%s: %w", name, errOutputTooLarge)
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

// PrintInventory writes the host's OS inventory as indented JSON: what the
// node agent reports (bp-agent inventory, for labs and debugging).
func PrintInventory(ctx context.Context, w io.Writer, managedPaths []string) error {
	d := osinv.New(osinv.Sources{Root: os.DirFS("/"), Run: newExecRunner(), ManagedPaths: managedPaths})
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d.Inventory(ctx)); err != nil {
		return fmt.Errorf("writing inventory: %w", err)
	}
	return nil
}
