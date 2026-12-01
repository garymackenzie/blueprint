package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// fakeLogs records the request and serves a canned log.
type fakeLogs struct {
	ns, pod string
	opts    LogOptions
	body    string
	err     error
}

func (f *fakeLogs) PodLogs(_ context.Context, ns, pod string, opts LogOptions) (io.ReadCloser, error) {
	f.ns, f.pod, f.opts = ns, pod, opts
	if f.err != nil {
		return nil, f.err
	}
	return io.NopCloser(strings.NewReader(f.body)), nil
}

func TestLogs(t *testing.T) {
	t.Parallel()
	fl := &fakeLogs{body: "starting\r\nconnecting with password=hunter2\n\nready\n"}
	h := newHub(t, Config{Tools: []Tool{LogsTool(fl)}})
	cs, _ := h.connect()

	var out Logs
	callTool(t, cs, "get_logs", map[string]any{"namespace": "shop", "pod": "web-1", "container": "app", "previous": true}, &out)
	if fl.ns != "shop" || fl.pod != "web-1" || fl.opts != (LogOptions{Container: "app", TailLines: defaultTail, Previous: true}) {
		t.Fatalf("request: %s/%s %+v", fl.ns, fl.pod, fl.opts)
	}
	want := Logs{Pod: "web-1", Container: "app", Lines: []string{"starting", "connecting with password=" + observe.Redacted, "", "ready"}, Redacted: 1}
	if diff := cmp.Diff(want, out); diff != "" {
		t.Fatalf("logs (-want +got):\n%s", diff)
	}

	callTool(t, cs, "get_logs", map[string]any{"namespace": "shop", "pod": "web-1", "tailLines": 99999}, &out)
	if fl.opts.TailLines != maxTail {
		t.Fatalf("tail = %d, want the cap %d", fl.opts.TailLines, maxTail)
	}

	for _, bad := range []map[string]any{
		{"pod": "web-1"},
		{"namespace": "shop"},
		{"namespace": "..", "pod": "x"},
		{"namespace": "shop", "pod": "a/b"},
		{"namespace": "shop", "pod": "x", "container": "C?"},
	} {
		if res := callTool(t, cs, "get_logs", bad, nil); !res.IsError {
			t.Errorf("%v was accepted", bad)
		}
	}
	fl.err = errors.New(`404 Not Found: pods "x" not found`)
	if res := callTool(t, cs, "get_logs", map[string]any{"namespace": "shop", "pod": "x"}, nil); !res.IsError {
		t.Fatal("a read error was not a tool error")
	}
}

func TestReadLogsBudgetKeepsNewest(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	line := strings.Repeat("x", 1000)
	for i := range 1000 { // ~1 MB: twice the budget
		b.WriteString(line[:990])
		fmt.Fprintf(&b, "%03d", i)
		b.WriteString("\n")
	}
	out, err := readLogs(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || len(out.Lines) == 0 || len(out.Lines) >= 1000 {
		t.Fatalf("%d lines, truncated %v", len(out.Lines), out.Truncated)
	}
	if last := out.Lines[len(out.Lines)-1]; !strings.HasSuffix(last, "999") {
		t.Fatalf("newest line dropped: ...%s", last[len(last)-5:])
	}
	data, _ := json.Marshal(out)
	if len(data) > mcptunnel.ResultBudget {
		t.Fatalf("result is %d bytes", len(data))
	}
}

func TestReadLogsLongLinesAndBadUTF8(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", maxLine*3)
	out, err := readLogs(strings.NewReader("before\n" + long + "\nbad \xff byte\nlast-no-newline"))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Lines) != 4 || out.Lines[0] != "before" || len(out.Lines[1]) != maxLine || !out.Truncated {
		t.Fatalf("lines: %d, long %d, truncated %v", len(out.Lines), len(out.Lines[1]), out.Truncated)
	}
	if out.Lines[2] != "bad � byte" || out.Lines[3] != "last-no-newline" {
		t.Fatalf("lines = %q", out.Lines[2:])
	}
	empty, err := readLogs(strings.NewReader(""))
	if err != nil || len(empty.Lines) != 0 {
		t.Fatalf("empty log: %v %v", empty.Lines, err)
	}
	if _, err = readLogs(iotestErr{}); err == nil {
		t.Fatal("read error not returned")
	}
}

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// Lines that JSON escapes heavily (ANSI colours, HTML) still fit the budget.
func TestReadLogsBudgetsEncodedSize(t *testing.T) {
	t.Parallel()
	line := strings.Repeat("\x1b[32m<b>&</b>\x1b[0m", 300)
	var b strings.Builder
	for range 400 {
		b.WriteString(line + "\n")
	}
	out, err := readLogs(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(out)
	if len(data) > mcptunnel.ResultBudget+1024 || !out.Truncated {
		t.Fatalf("result %d bytes, truncated %v", len(data), out.Truncated)
	}
}

// The redacted count covers only the lines returned.
func TestReadLogsRedactedCountsKeptLines(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for range 300 { // old lines with secrets, dropped by the budget
		b.WriteString("password=x " + strings.Repeat("y", 4000) + "\n")
	}
	b.WriteString("token=z\nplain\n")
	out, err := readLogs(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for _, l := range out.Lines {
		if strings.Contains(l, observe.Redacted) {
			kept++
		}
	}
	if out.Redacted != kept || out.Lines[len(out.Lines)-1] != "plain" {
		t.Fatalf("redacted = %d, lines with redactions = %d", out.Redacted, kept)
	}
}

func TestReadLogsReadCap(t *testing.T) {
	t.Parallel()
	out, err := readLogsUpTo(strings.NewReader(strings.Repeat("line\n", 100)), 50)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || len(out.Lines) != 10 {
		t.Fatalf("%d lines, truncated %v", len(out.Lines), out.Truncated)
	}
}
