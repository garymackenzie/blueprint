package bmclink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"syscall"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
)

// ErrNoHelper means the link helper isn't installed (no socket).
var ErrNoHelper = errors.New("no BMC link helper installed")

// Client asks the link helper to make sure the link is up.
type Client struct {
	Socket  string        // DefaultSocket if empty
	Timeout time.Duration // 60 s if zero (the helper's own limit is 45 s)
}

// Link connects to the helper's socket and reads its result.
func (c Client) Link(ctx context.Context) (fwinv.Link, error) {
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
		return fwinv.Link{}, ErrNoHelper
	case err != nil:
		return fwinv.Link{}, fmt.Errorf("connecting to the link helper: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var r Report
	if err := json.NewDecoder(io.LimitReader(conn, 64<<10)).Decode(&r); err != nil {
		return fwinv.Link{}, fmt.Errorf("reading the link helper's report: %w", err)
	}
	if r.Version != ReportVersion {
		return fwinv.Link{}, fmt.Errorf("link helper report version %d, want %d (agent and helper binaries differ?)", r.Version, ReportVersion)
	}
	return r.Link, nil
}
