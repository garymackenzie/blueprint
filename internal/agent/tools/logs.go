package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// LogOptions select a pod's log lines.
type LogOptions struct {
	Container string
	TailLines int64
	Previous  bool
}

// LogReader reads a pod's log from Kubernetes.
type LogReader interface {
	PodLogs(ctx context.Context, namespace, pod string, opts LogOptions) (io.ReadCloser, error)
}

// LogsInput is get_logs' input.
type LogsInput struct {
	Namespace string `json:"namespace" jsonschema:"the pod's namespace"`
	Pod       string `json:"pod" jsonschema:"the pod's name"`
	Container string `json:"container,omitempty" jsonschema:"the container (required when the pod has more than one)"`
	TailLines int64  `json:"tailLines,omitempty" jsonschema:"last lines to return, default 200, at most 2000"`
	Previous  bool   `json:"previous,omitempty" jsonschema:"the previous, terminated container's log (after a crash)"`
}

// Logs is get_logs' result.
type Logs struct {
	Pod       string   `json:"pod"`
	Container string   `json:"container,omitempty"`
	Lines     []string `json:"lines"`
	// Redacted is how many lines had something redacted.
	Redacted int `json:"redacted"`
	// Truncated is set when lines were cut to fit the result (the oldest
	// are dropped first) or a line was too long and was shortened.
	Truncated bool `json:"truncated,omitempty"`
}

// Log limits.
const (
	defaultTail = 200
	maxTail     = 2000
	// maxRead caps what is read from Kubernetes. The tail is not capped with
	// limitBytes, which counts from the oldest line of the tail and would
	// cut the newest; the agent reads it all and keeps the newest that fit.
	maxRead = 64 << 20
	maxLine = 16 << 10
)

// LogsTool is get_logs, for the cluster agent: a pod's recent log lines,
// redacted on the agent.
func LogsTool(reader LogReader) Tool {
	return Tool{Name: "get_logs", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{
			Name:  "get_logs",
			Title: "Pod logs",
			Description: "The last lines of a pod container's log (default 200, at most 2000), or of the previous container after a crash. " +
				"Credentials are redacted on the agent before the lines leave the site; redaction is pattern-based. Read-only.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in LogsInput) (*mcp.CallToolResult, Logs, error) {
			if err := validLogsInput(in); err != nil {
				return nil, Logs{}, err
			}
			tail := in.TailLines
			if tail <= 0 {
				tail = defaultTail
			}
			body, err := reader.PodLogs(ctx, in.Namespace, in.Pod, LogOptions{
				Container: in.Container, TailLines: min(tail, maxTail), Previous: in.Previous,
			})
			if err != nil {
				return nil, Logs{}, fmt.Errorf("reading logs: %w", err)
			}
			defer func() { _ = body.Close() }()
			out, err := readLogs(body)
			if err != nil {
				return nil, Logs{}, err
			}
			out.Pod, out.Container = in.Pod, in.Container
			return summary("%d log lines from %s/%s, %d redacted", len(out.Lines), in.Namespace, in.Pod, out.Redacted), out, nil
		})
	}}
}

func validLogsInput(in LogsInput) error {
	if !dnsName.MatchString(in.Namespace) {
		return fmt.Errorf("%w: namespace %q", ErrBadInput, in.Namespace)
	}
	if !dnsName.MatchString(in.Pod) {
		return fmt.Errorf("%w: pod %q", ErrBadInput, in.Pod)
	}
	if in.Container != "" && !dnsName.MatchString(in.Container) {
		return fmt.Errorf("%w: container %q", ErrBadInput, in.Container)
	}
	return nil
}

// readLogs reads, redacts and budgets log lines, keeping the newest that
// fit the result budget (by their JSON-encoded size) in a rolling window, so
// memory stays bounded however long the log is.
func readLogs(r io.Reader) (Logs, error) { return readLogsUpTo(r, maxRead) }

func readLogsUpTo(r io.Reader, limit int64) (Logs, error) {
	type kept struct {
		text     string
		size     int
		redacted bool
	}
	var window []kept
	used := 0
	out := Logs{Lines: []string{}}
	var red observe.LogRedactor
	counted := &countingReader{r: io.LimitReader(r, limit)}
	br := bufio.NewReaderSize(counted, 64<<10)
	for {
		line, err := readLine(br)
		if line.more {
			if line.cut {
				out.Truncated = true
			}
			before := red.Count
			text := red.Line(strings.ToValidUTF8(line.text, "\uFFFD"))
			enc, _ := json.Marshal(text) //nolint:errchkjson // a string: cannot fail
			k := kept{text: text, size: len(enc) + 1, redacted: red.Count != before}
			window = append(window, k)
			used += k.size
			for used > mcptunnel.ResultBudget && len(window) > 0 {
				used -= window[0].size
				window = window[1:]
				out.Truncated = true
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Logs{}, fmt.Errorf("reading logs: %w", err)
		}
	}
	if counted.n >= limit {
		out.Truncated = true
	}
	for _, k := range window {
		out.Lines = append(out.Lines, k.text)
		if k.redacted {
			out.Redacted++
		}
	}
	return out, nil
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type logLine struct {
	text string
	more bool // a line was read (possibly empty)
	cut  bool // longer than maxLine: shortened
}

// readLine reads one line, keeping at most maxLine bytes of it.
func readLine(br *bufio.Reader) (logLine, error) {
	var b strings.Builder
	l := logLine{}
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			l.more = true
		}
		content := bytes.TrimRight(chunk, "\r\n")
		room := maxLine - b.Len()
		if len(content) > room {
			l.cut = true
		}
		b.Write(content[:min(len(content), max(room, 0))])
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		l.text = b.String()
		if err != nil && !errors.Is(err, io.EOF) {
			return l, err
		}
		return l, err
	}
}
