package relaymux

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

// link delivers frames from one mux to another in order, on its own
// goroutine, as a tunnel would. It records the first Deliver error.
type link struct {
	ch   chan *relayv1.RelayFrame
	to   *Mux
	mu   sync.Mutex
	err  error
	done chan struct{}
}

func newLink() *link {
	return &link{ch: make(chan *relayv1.RelayFrame, 1024), done: make(chan struct{})}
}

func (l *link) send(ctx context.Context, f *relayv1.RelayFrame) error {
	f = proto.Clone(f).(*relayv1.RelayFrame) // the receiver must not share buffers
	select {
	case l.ch <- f:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *link) run() {
	defer close(l.done)
	for f := range l.ch {
		if err := l.to.Deliver(f); err != nil {
			l.mu.Lock()
			if l.err == nil {
				l.err = err
			}
			l.mu.Unlock()
		}
	}
}

func (l *link) error() error { l.mu.Lock(); defer l.mu.Unlock(); return l.err }

// pair returns a relay-side and a hub-side mux joined by two links.
func pair(t *testing.T, window uint32, maxStreams int) (relay, hub *Mux) {
	t.Helper()
	up, down := newLink(), newLink()
	ctx, cancel := context.WithCancel(t.Context())
	relay = New(ctx, Config{Send: up.send, Window: window, MaxStreams: maxStreams, Opener: true})
	hub = New(ctx, Config{Send: down.send, Window: window, MaxStreams: maxStreams})
	up.to, down.to = hub, relay
	go up.run()
	go down.run()
	t.Cleanup(func() {
		cancel()
		relay.Close(nil)
		hub.Close(nil)
		close(up.ch)
		close(down.ch)
		<-up.done
		<-down.done
		if err := up.error(); err != nil {
			t.Errorf("hub side: %v", err)
		}
		if err := down.error(); err != nil {
			t.Errorf("relay side: %v", err)
		}
	})
	return relay, hub
}

func openAccept(t *testing.T, relay, hub *Mux) (*Stream, *Stream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := relay.Open(ctx, &relayv1.Open{LanRemote: "10.0.0.7:41000"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	h, err := hub.Accept(ctx)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	return r, h
}

func TestStreamCarriesBytesBothWaysBeyondTheWindow(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 4<<10, 8)
	r, h := openAccept(t, relay, hub)
	if h.RemoteAddr().String() != "10.0.0.7:41000" || h.ID() != r.ID() {
		t.Fatalf("hub stream %d from %s, want %d from 10.0.0.7:41000", h.ID(), h.RemoteAddr(), r.ID())
	}
	payload := bytes.Repeat([]byte("blueprint"), 20_000) // 180 KB: many windows and frames
	for _, dir := range []struct {
		name     string
		from, to *Stream
	}{{"relay to hub", r, h}, {"hub to relay", h, r}} {
		errc := make(chan error, 1)
		go func() { _, err := dir.from.Write(payload); errc <- err }()
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(dir.to, got); err != nil {
			t.Fatalf("%s: read: %v", dir.name, err)
		}
		if err := <-errc; err != nil {
			t.Fatalf("%s: write: %v", dir.name, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("%s: payload corrupted", dir.name)
		}
	}
}

func TestWriterWaitsForCreditAndAStalledStreamDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 1<<10, 8)
	stalledR, _ := openAccept(t, relay, hub) // the hub never reads this one
	r, h := openAccept(t, relay, hub)

	// The stalled stream fills its window, then its writer waits.
	if err := stalledR.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, err := stalledR.Write(make([]byte, 4<<10))
	if !errors.Is(err, os.ErrDeadlineExceeded) || n != 1<<10 {
		t.Fatalf("stalled write: %d bytes, %v; want one window (1024) then a deadline", n, err)
	}
	// The other stream still flows.
	go func() { _, _ = r.Write([]byte("still flowing")) }()
	buf := make([]byte, 64)
	_ = h.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err = h.Read(buf)
	if err != nil || string(buf[:n]) != "still flowing" {
		t.Fatalf("other stream: %q, %v", buf[:n], err)
	}
}

func TestCloseEndsTheStreamOnBothSides(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 0, 8)
	r, h := openAccept(t, relay, hub)
	if _, err := r.Write([]byte("last words")); err != nil {
		t.Fatal(err)
	}
	if err := r.CloseWith(relayv1.Close_CODE_REVOKED, "agent revoked"); err != nil {
		t.Fatal(err)
	}
	_ = h.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(h) // buffered data first, then io.EOF
	if err != nil || string(got) != "last words" {
		t.Fatalf("hub read %q, %v", got, err)
	}
	if c := h.PeerClose(); c.GetCode() != relayv1.Close_CODE_REVOKED || c.GetReason() != "agent revoked" {
		t.Fatalf("peer close = %v", c)
	}
	if _, err := h.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after peer close: %v", err)
	}
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Fatalf("read after local close: %v", err)
	}
	waitFor(t, func() bool { return relay.Streams() == 0 && hub.Streams() == 0 })
}

func TestStreamLimits(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 0, 1)
	if _, err := relay.Open(t.Context(), &relayv1.Open{}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Open(t.Context(), &relayv1.Open{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second open: %v, want ErrBusy", err)
	}
	if _, err := hub.Open(t.Context(), &relayv1.Open{}); err == nil {
		t.Fatal("the hub side opened a stream")
	}
}

func TestHubRefusesStreamsBeyondItsLimit(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 0, 8)
	hub.cfg.MaxStreams = 1 // the hub is stricter than the relay
	_, _ = openAccept(t, relay, hub)
	s, err := relay.Open(t.Context(), &relayv1.Open{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("over-limit stream was not refused")
	}
	if c := s.PeerClose(); c.GetCode() != relayv1.Close_CODE_REFUSED {
		t.Fatalf("close = %v, want CODE_REFUSED", c)
	}
}

func TestMuxCloseEndsStreamsAndAccept(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 0, 8)
	r, h := openAccept(t, relay, hub)
	gone := errors.New("tunnel gone")
	hub.Close(gone)
	if _, err := h.Read(make([]byte, 1)); !errors.Is(err, gone) {
		t.Fatalf("read after mux close: %v", err)
	}
	if _, err := hub.Accept(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("accept after close: %v", err)
	}
	relay.Close(nil)
	if _, err := r.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after mux close: %v", err)
	}
	if _, err := relay.Open(t.Context(), &relayv1.Open{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("open after close: %v", err)
	}
}

func TestReadDeadline(t *testing.T) {
	t.Parallel()
	relay, hub := pair(t, 0, 8)
	_, h := openAccept(t, relay, hub)
	_ = h.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := h.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read: %v, want deadline exceeded", err)
	}
	_ = h.SetReadDeadline(time.Time{}) // cleared: the next read waits again
	select {
	case <-h.rd.expired():
		t.Fatal("cleared deadline still expired")
	default:
	}
}

// TestDeliverViolations feeds a hub-side mux frames a misbehaving relay
// could send.
func TestDeliverViolations(t *testing.T) {
	t.Parallel()
	data := func(id uint32, n int) *relayv1.RelayFrame {
		return &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Data{Data: &relayv1.Data{StreamId: id, Data: make([]byte, n)}}}
	}
	open := func(id uint32) *relayv1.RelayFrame {
		return &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Open{Open: &relayv1.Open{StreamId: id}}}
	}
	window := func(id, inc uint32) *relayv1.RelayFrame {
		return &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Window{Window: &relayv1.Window{StreamId: id, Increment: inc}}}
	}
	tests := []struct {
		name      string
		frames    []*relayv1.RelayFrame
		violation bool
	}{
		{"data within the window", []*relayv1.RelayFrame{open(1), data(1, 1024), data(1, 1024)}, false},
		{"data past the window", []*relayv1.RelayFrame{open(1), data(1, 1024), data(1, 1024), data(1, 1)}, true},
		{"data frame over MaxData", []*relayv1.RelayFrame{open(1), data(1, MaxData+1)}, true},
		{"data for a stream never opened", []*relayv1.RelayFrame{open(1), data(2, 1)}, true},
		{"stream id zero", []*relayv1.RelayFrame{open(0)}, true},
		{"stream ids must increase", []*relayv1.RelayFrame{open(2), open(1)}, true},
		{"stream id reused", []*relayv1.RelayFrame{open(1), open(1)}, true},
		{"window overflow", []*relayv1.RelayFrame{open(1), window(1, maxWindow)}, true},
		{"a window grant is fine", []*relayv1.RelayFrame{open(1), window(1, 4096)}, false},
		{"not a stream frame", []*relayv1.RelayFrame{{Body: &relayv1.RelayFrame_Trust{Trust: &relayv1.TrustUpdate{Trust: agentv1.RelayTrust_RELAY_TRUST_BLIND}}}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := New(t.Context(), Config{Send: func(context.Context, *relayv1.RelayFrame) error { return nil }, Window: 2048})
			var err error
			for _, f := range tc.frames {
				if err = m.Deliver(f); err != nil {
					break
				}
			}
			if got := errors.Is(err, ErrViolation); got != tc.violation {
				t.Fatalf("violation = %v (err %v), want %v", got, err, tc.violation)
			}
		})
	}
}

func TestFramesForAClosedStreamAreIgnored(t *testing.T) {
	t.Parallel()
	var sent []*relayv1.RelayFrame
	var mu sync.Mutex
	m := New(t.Context(), Config{Send: func(_ context.Context, f *relayv1.RelayFrame) error {
		mu.Lock()
		sent = append(sent, f)
		mu.Unlock()
		return nil
	}})
	if err := m.Deliver(&relayv1.RelayFrame{Body: &relayv1.RelayFrame_Open{Open: &relayv1.Open{StreamId: 1}}}); err != nil {
		t.Fatal(err)
	}
	s, err := m.Accept(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	for _, f := range []*relayv1.RelayFrame{
		{Body: &relayv1.RelayFrame_Data{Data: &relayv1.Data{StreamId: 1, Data: []byte("late")}}},
		{Body: &relayv1.RelayFrame_Window{Window: &relayv1.Window{StreamId: 1, Increment: 10}}},
		{Body: &relayv1.RelayFrame_Close{Close: &relayv1.Close{StreamId: 1}}},
	} {
		if err := m.Deliver(f); err != nil {
			t.Fatalf("frame after close: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || sent[0].GetClose().GetCode() != relayv1.Close_CODE_NORMAL {
		t.Fatalf("sent %v, want one normal close", sent)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// FuzzDeliver checks that no sequence of frames from a peer panics the mux.
func FuzzDeliver(f *testing.F) {
	f.Add([]byte{0x1a, 0x02, 0x08, 0x01})
	f.Fuzz(func(t *testing.T, data []byte) {
		m := New(t.Context(), Config{Send: func(context.Context, *relayv1.RelayFrame) error { return nil }, Window: 1024, MaxStreams: 4})
		defer m.Close(nil)
		for len(data) > 0 {
			n := int(data[0])%64 + 1
			n = min(n, len(data))
			fr := &relayv1.RelayFrame{}
			if proto.Unmarshal(data[:n], fr) == nil {
				_ = m.Deliver(fr)
			}
			data = data[n:]
		}
	})
}

func TestFramedMessages(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	for _, m := range [][]byte{[]byte("hello"), {}, bytes.Repeat([]byte("x"), 100)} {
		if err := WriteFrame(&buf, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []int{5, 0, 100} {
		got, err := ReadFrame(&buf, 100)
		if err != nil || len(got) != want {
			t.Fatalf("read %d bytes, %v; want %d", len(got), err, want)
		}
	}
	_ = WriteFrame(&buf, make([]byte, 101))
	if _, err := ReadFrame(&buf, 100); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized: %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 9, 1}), 100); err == nil {
		t.Fatal("truncated frame accepted")
	}
}
