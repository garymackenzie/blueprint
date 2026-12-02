package mcptunnel

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// pipe wires two ends of one stream together, as the tunnel would.
func pipe(t *testing.T) (client, server *Conn) {
	t.Helper()
	id := NewStreamID()
	var c, s *Conn
	var err error
	ctx := t.Context()
	c, err = New(ctx, id, func(_ context.Context, m *agentv1.McpMessage) error { return s.Deliver(m) }, Options{})
	if err != nil {
		t.Fatal(err)
	}
	s, err = New(ctx, id, func(_ context.Context, m *agentv1.McpMessage) error { return c.Deliver(m) }, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

type echoIn struct {
	Text string `json:"text"`
}

type echoOut struct {
	Echo string `json:"echo"`
}

func TestMCPRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cEnd, sEnd := pipe(t)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test-agent", Version: "v0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, echoOut, error) {
		return nil, echoOut{Echo: in.Text}, nil
	})
	ss, err := srv.Connect(ctx, sEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-hub", Version: "v0"}, nil)
	cs, err := cli.Connect(ctx, cEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", tools.Tools)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || !strings.Contains(string(mustJSON(t, res.StructuredContent)), `"echo":"hi"`) {
		t.Fatalf("result = %+v", res)
	}

	// Closing the client tells the server's end.
	if err = cs.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sEnd.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("server end not closed after the client closed")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStreamIDs(t *testing.T) {
	t.Parallel()
	a, b := NewStreamID(), NewStreamID()
	if a == b || !ValidStreamID(a) || !ValidStreamID(b) {
		t.Fatalf("ids %q %q", a, b)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("A", 32), strings.Repeat("g", 32), strings.Repeat("0", 33)} {
		if ValidStreamID(bad) {
			t.Errorf("ValidStreamID(%q) = true", bad)
		}
	}
	if _, err := New(t.Context(), "nope", nil, Options{}); !errors.Is(err, ErrBadStream) {
		t.Fatalf("New with a bad id: %v", err)
	}
}

// recorder is a SendFunc that records what it sent.
type recorder struct {
	mu   sync.Mutex
	sent []*agentv1.McpMessage
	err  error
}

func (r *recorder) send(_ context.Context, m *agentv1.McpMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, m)
	return r.err
}

func (r *recorder) messages() []*agentv1.McpMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*agentv1.McpMessage(nil), r.sent...)
}

func TestCloseTellsPeerOnce(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	closed := 0
	c, err := New(t.Context(), NewStreamID(), rec.send, Options{OnClose: func() { closed++ }})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	_ = c.Close()
	c.PeerClosed()
	msgs := rec.messages()
	if len(msgs) != 1 || !msgs[0].GetEnd() || msgs[0].GetStreamId() != c.SessionID() {
		t.Fatalf("sent %v", msgs)
	}
	if closed != 1 {
		t.Fatalf("OnClose ran %d times", closed)
	}
	if err = c.Write(t.Context(), &jsonrpc.Request{Method: "ping"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write after close: %v", err)
	}
	if err = c.Deliver(&agentv1.McpMessage{Jsonrpc: []byte(`{}`)}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Deliver after close: %v", err)
	}
	if _, err = c.Read(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after close: %v", err)
	}
}

func TestPeerEndDoesNotEcho(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	c, err := New(t.Context(), NewStreamID(), rec.send, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Deliver(&agentv1.McpMessage{StreamId: c.SessionID(), End: true}); err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	_ = c.Close()
	if msgs := rec.messages(); len(msgs) != 0 {
		t.Fatalf("sent %v after the peer ended the stream", msgs)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	t.Run("oversized incoming message closes the stream", func(t *testing.T) {
		t.Parallel()
		c, err := New(t.Context(), NewStreamID(), (&recorder{}).send, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err = c.Deliver(&agentv1.McpMessage{Jsonrpc: make([]byte, MaxMessage+1)}); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("Deliver: %v", err)
		}
		<-c.Done()
	})
	t.Run("oversized outgoing message is refused", func(t *testing.T) {
		t.Parallel()
		rec := &recorder{}
		c, err := New(t.Context(), NewStreamID(), rec.send, Options{})
		if err != nil {
			t.Fatal(err)
		}
		id, _ := jsonrpc.MakeID(int64(1))
		big := &jsonrpc.Response{ID: id, Result: []byte(`"` + strings.Repeat("x", MaxMessage) + `"`)}
		if err = c.Write(t.Context(), big); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("Write: %v", err)
		}
		if len(rec.messages()) != 0 {
			t.Fatal("oversized message was sent")
		}
	})
	t.Run("a peer flooding the stream gets it closed, without blocking", func(t *testing.T) {
		t.Parallel()
		c, err := New(t.Context(), NewStreamID(), (&recorder{}).send, Options{})
		if err != nil {
			t.Fatal(err)
		}
		var last error
		for range inbox + 1 {
			last = c.Deliver(&agentv1.McpMessage{Jsonrpc: []byte(`{"jsonrpc":"2.0","method":"x"}`)})
		}
		if !errors.Is(last, ErrBackedUp) {
			t.Fatalf("last Deliver: %v", last)
		}
		<-c.Done()
	})
	t.Run("undecodable message fails the read", func(t *testing.T) {
		t.Parallel()
		c, err := New(t.Context(), NewStreamID(), (&recorder{}).send, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err = c.Deliver(&agentv1.McpMessage{Jsonrpc: []byte(`not json`)}); err != nil {
			t.Fatal(err)
		}
		if _, err = c.Read(t.Context()); err == nil {
			t.Fatal("Read of garbage succeeded")
		}
	})
	t.Run("send failure is returned", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("tunnel down")
		c, err := New(t.Context(), NewStreamID(), (&recorder{err: boom}).send, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err = c.Write(t.Context(), &jsonrpc.Request{Method: "notifications/x"}); !errors.Is(err, boom) {
			t.Fatalf("Write: %v", err)
		}
	})
	t.Run("read respects cancellation", func(t *testing.T) {
		t.Parallel()
		c, err := New(t.Context(), NewStreamID(), (&recorder{}).send, Options{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err = c.Read(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Read: %v", err)
		}
	})
}

func TestLastUsed(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	c, err := New(t.Context(), NewStreamID(), (&recorder{}).send, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err = c.Deliver(&agentv1.McpMessage{Jsonrpc: []byte(`{"jsonrpc":"2.0","method":"x"}`)}); err != nil {
		t.Fatal(err)
	}
	if got := c.LastUsed(); !got.Equal(now) {
		t.Fatalf("LastUsed = %v, want %v", got, now)
	}
}

// The peer may act on a message as soon as send hands it over (answer it,
// or move a test clock on), so Write must record the use before then. A
// later touch would stamp the stream with the peer's time instead: #202.
func TestWriteMarksUseBeforeHandingOver(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	var c *Conn
	var seen time.Time
	send := func(_ context.Context, m *agentv1.McpMessage) error {
		if m.GetEnd() {
			return nil
		}
		seen = c.LastUsed()
		mu.Lock()
		now = now.Add(time.Hour) // the peer's time moves on once it has the message
		mu.Unlock()
		return nil
	}
	c, err := New(t.Context(), NewStreamID(), send, Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(time.Minute)
	want := now
	mu.Unlock()
	if err = c.Write(t.Context(), &jsonrpc.Request{Method: "ping"}); err != nil {
		t.Fatal(err)
	}
	if !seen.Equal(want) {
		t.Fatalf("LastUsed when the peer got the message = %v, want %v", seen, want)
	}
	if got := c.LastUsed(); !got.Equal(want) {
		t.Fatalf("LastUsed after Write = %v, want %v (not the peer's later time)", got, want)
	}
}

// A write the tunnel refuses still counts as use: it was attempted, and the
// SDK writes nothing more after the error, so the stream still goes idle.
func TestFailedWriteMarksUse(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	send := func(context.Context, *agentv1.McpMessage) error { return errors.New("tunnel gone") }
	c, err := New(t.Context(), NewStreamID(), send, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err = c.Write(t.Context(), &jsonrpc.Request{Method: "ping"}); err == nil {
		t.Fatal("Write succeeded through a failing send")
	}
	if got := c.LastUsed(); !got.Equal(now) {
		t.Fatalf("LastUsed = %v, want %v", got, now)
	}
}

func TestSentCountsMessagesHandedOver(t *testing.T) {
	t.Parallel()
	msg := &jsonrpc.Request{Method: "ping"}
	failing := errors.New("tunnel gone")
	tests := []struct {
		name    string
		sendErr error
		closed  bool
		want    uint64
	}{
		{name: "handed to the tunnel", want: 1},
		{name: "the tunnel refused it", sendErr: failing},
		{name: "after the stream closed", closed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			send := func(_ context.Context, m *agentv1.McpMessage) error {
				if m.GetEnd() {
					return nil
				}
				return tt.sendErr
			}
			c, err := New(t.Context(), NewStreamID(), send, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if tt.closed {
				c.PeerClosed()
			}
			_ = c.Write(t.Context(), msg)
			if got := c.Sent(); got != tt.want {
				t.Fatalf("Sent = %d, want %d", got, tt.want)
			}
		})
	}
}
