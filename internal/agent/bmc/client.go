package bmc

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

// ErrNoHelper means the BMC helper isn't installed (no socket): the firmware
// layer is reported as not available.
var ErrNoHelper = errors.New("no BMC helper installed")

// maxReport bounds a report the agent reads (a large server's is ~50 KiB).
const maxReport = 4 << 20

// Client asks the helper for its report.
type Client struct {
	Socket  string        // DefaultSocket if empty
	Timeout time.Duration // 150 s if zero: the helper's own limit is 120 s
}

// Firmware connects to the helper's socket and reads its report. It returns
// ErrNoHelper if no helper is installed.
func (c Client) Firmware(ctx context.Context) (*fwinv.Report, error) {
	sock, timeout := c.Socket, c.Timeout
	if sock == "" {
		sock = DefaultSocket
	}
	if timeout <= 0 {
		timeout = 150 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT):
		return nil, ErrNoHelper
	case err != nil:
		return nil, fmt.Errorf("connecting to the BMC helper: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var r fwinv.Report
	if err := json.NewDecoder(io.LimitReader(conn, maxReport)).Decode(&r); err != nil {
		return nil, fmt.Errorf("reading the BMC helper's report: %w", err)
	}
	if r.Version != fwinv.ReportVersion {
		return nil, fmt.Errorf("BMC helper report version %d, want %d (agent and helper binaries differ?)", r.Version, fwinv.ReportVersion)
	}
	return &r, nil
}
