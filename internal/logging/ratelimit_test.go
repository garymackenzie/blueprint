package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// fakeClock lets tests advance time deterministically.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newLimited(buf *bytes.Buffer, perSecond float64, burst int) (*slog.Logger, *fakeClock) {
	h := RateLimit(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}), perSecond, burst)
	clk := &fakeClock{t: time.Unix(0, 0)}
	rl := h.(*rateLimited)
	rl.st.now = clk.now
	rl.st.last = clk.t
	return slog.New(h), clk
}

func lines(buf *bytes.Buffer) []string {
	s := strings.TrimSpace(buf.String())
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func TestRateLimitDropsBeyondBurstAndReportsCount(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log, clk := newLimited(&buf, 1, 3)

	for range 10 {
		log.Info("spam")
	}
	if got := len(lines(&buf)); got != 3 {
		t.Fatalf("emitted %d records, want burst of 3", got)
	}

	clk.t = clk.t.Add(time.Second) // refill one token
	log.Info("after")
	out := lines(&buf)
	if len(out) != 4 || !strings.Contains(out[3], "msg=after") || !strings.Contains(out[3], "dropped_logs=7") {
		t.Fatalf("expected the next record to report 7 dropped, got %q", out)
	}

	clk.t = clk.t.Add(time.Second)
	log.Info("clean")
	if last := lines(&buf)[4]; strings.Contains(last, "dropped_logs") {
		t.Fatalf("dropped count should reset after being reported: %q", last)
	}
}

func TestRateLimitNeverDropsErrors(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log, _ := newLimited(&buf, 0.001, 1)
	log.Info("uses the only token")
	log.Info("dropped")
	log.Error("must appear")
	log.Error("must also appear")

	out := lines(&buf)
	if len(out) != 3 {
		t.Fatalf("got %d lines, want 3: %q", len(out), out)
	}
	if !strings.Contains(out[1], "dropped_logs=1") {
		t.Fatalf("first error should carry the dropped count: %q", out[1])
	}
}

func TestRateLimitSharedAcrossDerivedLoggers(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log, _ := newLimited(&buf, 0.001, 2)
	a := log.With("component", "a")
	b := log.WithGroup("g").With("component", "b")
	a.Info("1")
	b.Info("2")
	a.Info("3 dropped")
	b.Info("4 dropped")
	if got := len(lines(&buf)); got != 2 {
		t.Fatalf("derived loggers must share one budget: emitted %d, want 2", got)
	}
	if !strings.Contains(buf.String(), "g.component=b") {
		t.Fatalf("WithGroup/With not applied: %q", buf.String())
	}
}

func TestRateLimitRespectsLevel(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	h := RateLimit(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}), 10, 10)
	log := slog.New(h)
	log.Info("filtered by inner handler")
	log.Warn("kept")
	if got := len(lines(&buf)); got != 1 {
		t.Fatalf("got %d lines, want 1", got)
	}
}
