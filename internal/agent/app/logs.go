package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
)

// clusterLogs reads pod logs from the Kubernetes API with the agent's
// read-only service account (get on pods/log; tools.LogReader). It uses a
// plain GET, like discovery: client-go's typed client would link every
// Kubernetes API into the agent (ADR-0011).
type clusterLogs struct {
	base   *url.URL
	client *http.Client
}

// logsTimeout bounds one log read, request and body: a wedged kubelet
// mustn't hold a tool call until the tunnel drops.
const logsTimeout = 30 * time.Second

// maxStatusMessage caps an API error message passed to the hub.
const maxStatusMessage = 512

// PodLogs implements tools.LogReader. The caller closes the body.
func (c clusterLogs) PodLogs(ctx context.Context, namespace, pod string, opts tools.LogOptions) (io.ReadCloser, error) {
	u := c.base.JoinPath("/api/v1/namespaces", namespace, "pods", pod, "log")
	q := url.Values{}
	if opts.Container != "" {
		q.Set("container", opts.Container)
	}
	if opts.TailLines > 0 {
		q.Set("tailLines", strconv.FormatInt(opts.TailLines, 10))
	}
	if opts.Previous {
		q.Set("previous", "true")
	}
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithTimeout(ctx, logsTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("pod logs: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("pod logs: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer cancel()
		defer func() { _ = resp.Body.Close() }()
		msg, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return nil, fmt.Errorf("pod logs: %s (reading the error: %w)", resp.Status, readErr)
		}
		// The message is cluster data too (invariant 7): redacted and capped.
		text := observe.RedactText(statusMessage(msg))
		if len(text) > maxStatusMessage {
			text = strings.ToValidUTF8(text[:maxStatusMessage], "") + "…"
		}
		return nil, fmt.Errorf("pod logs: %s: %s", resp.Status, text)
	}
	return cancelOnClose{ReadCloser: resp.Body, cancel: cancel}, nil
}

// cancelOnClose releases the request's timeout when the body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// statusMessage is the message of a Kubernetes Status error body, or the
// body itself.
func statusMessage(body []byte) string {
	var st struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &st) == nil && st.Message != "" {
		return st.Message
	}
	return strings.TrimSpace(string(body))
}
