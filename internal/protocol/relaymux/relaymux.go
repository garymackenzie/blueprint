// Package relaymux multiplexes a site's agent connections over one relay
// tunnel (ADR-0019). Each agent connection is a stream; a Stream is a
// net.Conn, so the agent's own TLS (blind mode) or framed messages (trusted
// mode) run over it unchanged.
//
// Flow control is per stream and credit based: a side may send at most the
// window the other granted, and grants more as its reader consumes. A peer
// that sends past its window, or breaks the stream rules, gets ErrViolation
// from Deliver and the owner closes the whole tunnel. One stalled stream
// never blocks another, or the tunnel's read loop: Deliver never blocks.
//
// The package does no I/O itself (like mcptunnel). Frames leave through the
// SendFunc the owner gives it and come in through Deliver. The relay opens
// streams; the hub accepts them.
package relaymux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

// Limits.
const (
	// MaxData is the largest Data payload, in bytes.
	MaxData = 32 << 10
	// DefaultWindow is the initial window per stream and direction.
	DefaultWindow = 64 << 10
	// maxWindow bounds a stream's send credit: a peer granting more is
	// misbehaving (and the credit would overflow).
	maxWindow = 1 << 30
	// DefaultMaxStreams is the default for Config.MaxStreams.
	DefaultMaxStreams = 256
	// acceptBacklog is how many opened streams may wait for Accept.
	acceptBacklog = 64
)

// Errors.
var (
	// ErrViolation means the peer broke the protocol: close the tunnel.
	ErrViolation = errors.New("relay protocol violation")
	// ErrClosed is returned on a stream or mux that has closed.
	ErrClosed = errors.New("relay stream closed")
	// ErrBusy is returned by Open at the stream limit.
	ErrBusy = errors.New("relay stream limit reached")
)

// SendFunc delivers one frame to the peer. It must be safe for concurrent
// use, and should respect ctx.
type SendFunc func(ctx context.Context, f *relayv1.RelayFrame) error

// Config configures a Mux.
type Config struct {
	// Send delivers frames to the peer (required).
	Send SendFunc
	// Window is the initial window per stream and direction, in bytes
	// (default DefaultWindow). Both sides must use the same value: the hub
	// announces it in RelayHelloAck.
	Window uint32
	// MaxStreams bounds open streams (default DefaultMaxStreams). On the
	// opening side Open returns ErrBusy beyond it; on the accepting side a
	// further Open is refused with Close{CODE_REFUSED}.
	MaxStreams int
	// Opener is true on the relay, which opens streams; the hub accepts.
	Opener bool
}

// Mux is one end of a relay tunnel's streams. Safe for concurrent use.
type Mux struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	streams map[uint32]*Stream
	lastID  uint32 // highest stream ID opened (by us when Opener, else by the peer)
	closed  error
	accept  chan *Stream
}

// New returns a Mux. ctx bounds the frames it sends on its own (window
// grants, closes); it is the tunnel's context.
func New(ctx context.Context, cfg Config) *Mux {
	if cfg.Window == 0 {
		cfg.Window = DefaultWindow
	}
	if cfg.MaxStreams <= 0 {
		cfg.MaxStreams = DefaultMaxStreams
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Mux{cfg: cfg, ctx: ctx, cancel: cancel, streams: map[uint32]*Stream{}, accept: make(chan *Stream, acceptBacklog)}
}

// Streams returns how many streams are open.
func (m *Mux) Streams() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.streams)
}

// Open starts a stream (relay side). The Open frame's stream_id is set
// here; the hub may still refuse the stream by closing it.
func (m *Mux) Open(ctx context.Context, open *relayv1.Open) (*Stream, error) {
	if !m.cfg.Opener {
		return nil, errors.New("relaymux: only the opening side opens streams")
	}
	m.mu.Lock()
	if m.closed != nil {
		m.mu.Unlock()
		return nil, m.closed
	}
	if len(m.streams) >= m.cfg.MaxStreams {
		m.mu.Unlock()
		return nil, ErrBusy
	}
	m.lastID++
	s := m.newStream(m.lastID, open)
	m.streams[s.id] = s
	m.mu.Unlock()
	open.StreamId = s.id
	if err := m.cfg.Send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Open{Open: open}}); err != nil {
		s.closeLocal(fmt.Errorf("opening stream: %w", err))
		return nil, err
	}
	return s, nil
}

// Accept returns the next stream the peer opened (hub side). It fails with
// ErrClosed once the mux has closed.
func (m *Mux) Accept(ctx context.Context) (*Stream, error) {
	select {
	case s, ok := <-m.accept:
		if !ok {
			return nil, ErrClosed
		}
		return s, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close closes every stream locally, without telling the peer (the tunnel
// is going away), and makes Accept fail. err is what streams report.
func (m *Mux) Close(err error) {
	if err == nil {
		err = ErrClosed
	}
	m.mu.Lock()
	if m.closed != nil {
		m.mu.Unlock()
		return
	}
	m.closed = err
	all := make([]*Stream, 0, len(m.streams))
	for _, s := range m.streams {
		all = append(all, s)
	}
	close(m.accept)
	m.mu.Unlock()
	for _, s := range all {
		s.closeLocal(err)
	}
	m.cancel()
}

// Deliver handles one stream frame from the peer (Open, Data, Window or
// Close; other bodies are the owner's). It never blocks. An error wrapping
// ErrViolation means the owner must close the tunnel.
func (m *Mux) Deliver(f *relayv1.RelayFrame) error {
	switch b := f.GetBody().(type) {
	case *relayv1.RelayFrame_Open:
		return m.deliverOpen(b.Open)
	case *relayv1.RelayFrame_Data:
		s, err := m.lookup(b.Data.GetStreamId())
		if s == nil {
			return err
		}
		return s.deliverData(b.Data.GetData())
	case *relayv1.RelayFrame_Window:
		s, err := m.lookup(b.Window.GetStreamId())
		if s == nil {
			return err
		}
		return s.deliverWindow(b.Window.GetIncrement())
	case *relayv1.RelayFrame_Close:
		s, err := m.lookup(b.Close.GetStreamId())
		if s == nil {
			return err
		}
		s.peerClosed(b.Close)
		return nil
	default:
		return fmt.Errorf("%w: %T is not a stream frame", ErrViolation, b)
	}
}

// lookup finds an open stream. A frame for a stream that existed and has
// closed is ignored (nil, nil): frames cross in flight. One for a stream
// never opened is a violation.
func (m *Mux) lookup(id uint32) (*Stream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.streams[id]; s != nil {
		return s, nil
	}
	if id == 0 || id > m.lastID {
		return nil, fmt.Errorf("%w: frame for stream %d, which was never opened", ErrViolation, id)
	}
	return nil, nil
}

func (m *Mux) deliverOpen(open *relayv1.Open) error {
	if m.cfg.Opener {
		return fmt.Errorf("%w: the hub may not open streams", ErrViolation)
	}
	id := open.GetStreamId()
	m.mu.Lock()
	if closing := m.closed != nil; closing {
		m.mu.Unlock()
		return nil //nolint:nilerr // the tunnel is going away: ignore the open
	}
	if id <= m.lastID {
		m.mu.Unlock()
		return fmt.Errorf("%w: stream id %d not above %d", ErrViolation, id, m.lastID)
	}
	m.lastID = id
	if len(m.streams) >= m.cfg.MaxStreams || len(m.accept) == cap(m.accept) {
		m.mu.Unlock()
		m.refuse(id, "stream limit reached")
		return nil
	}
	s := m.newStream(id, open)
	m.streams[id] = s
	m.accept <- s // room checked above, under the same lock
	m.mu.Unlock()
	return nil
}

// refuseTimeout bounds sending a refusal from Deliver, which runs on the
// tunnel's read loop.
const refuseTimeout = time.Second

// refuse closes a stream the peer opened that we won't accept. It runs on
// the read loop, so the send is bounded: a peer that doesn't read its
// refusals only loses them.
func (m *Mux) refuse(id uint32, reason string) {
	ctx, cancel := context.WithTimeout(m.ctx, refuseTimeout)
	defer cancel()
	_ = m.cfg.Send(ctx, closeFrame(id, relayv1.Close_CODE_REFUSED, reason))
}

func closeFrame(id uint32, code relayv1.Close_Code, reason string) *relayv1.RelayFrame {
	if len(reason) > 200 {
		reason = reason[:200]
	}
	return &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Close{Close: &relayv1.Close{StreamId: id, Code: code, Reason: reason}}}
}

func (m *Mux) newStream(id uint32, open *relayv1.Open) *Stream {
	return &Stream{
		m: m, id: id, open: open,
		sendCredit: int64(m.cfg.Window), recvWindow: int64(m.cfg.Window),
		readable: make(chan struct{}, 1), writable: make(chan struct{}, 1), done: make(chan struct{}),
		rd: newDeadline(), wd: newDeadline(),
	}
}

func (m *Mux) forget(s *Stream) {
	m.mu.Lock()
	if m.streams[s.id] == s {
		delete(m.streams, s.id)
	}
	m.mu.Unlock()
}

// Stream is one agent connection over the relay tunnel. It implements
// net.Conn, with deadlines.
type Stream struct {
	m    *Mux
	id   uint32
	open *relayv1.Open

	writeMu sync.Mutex // one Write at a time, so a stream's Data stays in order

	mu         sync.Mutex
	buf        [][]byte // received, not yet read
	sendCredit int64    // bytes we may still send
	recvWindow int64    // bytes the peer may still send
	consumed   int64    // read since the last grant
	err        error    // why the stream ended (io.EOF once buffered data is read, after a peer close)
	peerClose  *relayv1.Close
	readable   chan struct{}
	writable   chan struct{}
	done       chan struct{}
	doneOnce   sync.Once

	rd, wd *deadline
}

var _ net.Conn = (*Stream)(nil)

// ID is the stream's ID on its tunnel.
func (s *Stream) ID() uint32 { return s.id }

// OpenFrame is the Open the stream started with (its vouch, LAN address).
func (s *Stream) OpenFrame() *relayv1.Open { return s.open }

// PeerClose is the peer's Close frame, once the peer has closed the stream.
func (s *Stream) PeerClose() *relayv1.Close {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peerClose
}

// Done is closed when the stream has ended, from either side.
func (s *Stream) Done() <-chan struct{} { return s.done }

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (s *Stream) deliverData(p []byte) error {
	if len(p) > MaxData {
		return fmt.Errorf("%w: %d bytes of data in one frame", ErrViolation, len(p))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil // closed locally; frames still in flight
	}
	if int64(len(p)) > s.recvWindow {
		return fmt.Errorf("%w: stream %d sent %d bytes with a window of %d", ErrViolation, s.id, len(p), s.recvWindow)
	}
	s.recvWindow -= int64(len(p))
	if len(p) > 0 {
		s.buf = append(s.buf, append([]byte(nil), p...))
		signal(s.readable)
	}
	return nil
}

func (s *Stream) deliverWindow(inc uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendCredit+int64(inc) > maxWindow {
		return fmt.Errorf("%w: stream %d granted a window over %d", ErrViolation, s.id, maxWindow)
	}
	s.sendCredit += int64(inc)
	signal(s.writable)
	return nil
}

// peerClosed ends the stream at the peer's request: reads drain what has
// arrived and then return io.EOF; writes fail.
func (s *Stream) peerClosed(c *relayv1.Close) {
	s.mu.Lock()
	if s.err == nil {
		s.err = io.EOF
		s.peerClose = c
	}
	s.mu.Unlock()
	s.finish()
}

// closeLocal ends the stream without telling the peer.
func (s *Stream) closeLocal(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.buf = nil
	s.mu.Unlock()
	s.finish()
}

func (s *Stream) finish() {
	s.doneOnce.Do(func() {
		close(s.done)
		s.m.forget(s)
		signal(s.readable)
		signal(s.writable)
	})
}

// Read implements net.Conn.
func (s *Stream) Read(p []byte) (int, error) {
	for {
		s.mu.Lock()
		if len(s.buf) > 0 {
			n := copy(p, s.buf[0])
			if n == len(s.buf[0]) {
				s.buf[0] = nil
				s.buf = s.buf[1:]
			} else {
				s.buf[0] = s.buf[0][n:]
			}
			grant := s.consume(n)
			s.mu.Unlock()
			if grant > 0 {
				_ = s.m.cfg.Send(s.m.ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Window{Window: &relayv1.Window{StreamId: s.id, Increment: grant}}})
			}
			return n, nil
		}
		if s.err != nil {
			err := s.err
			s.mu.Unlock()
			return 0, err
		}
		s.mu.Unlock()
		select {
		case <-s.readable:
		case <-s.done:
		case <-s.rd.expired():
			return 0, os.ErrDeadlineExceeded
		}
	}
}

// consume records n bytes read and returns the window to grant, if half
// the window has been read since the last grant. Called with s.mu held.
func (s *Stream) consume(n int) uint32 {
	s.consumed += int64(n)
	if s.consumed < int64(s.m.cfg.Window)/2 || s.err != nil {
		return 0
	}
	grant := s.consumed
	s.consumed = 0
	s.recvWindow += grant
	return uint32(grant) //nolint:gosec // at most the window, a uint32
}

// Write implements net.Conn: it sends p in Data frames as the window allows.
func (s *Stream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	written := 0
	for written < len(p) {
		n, err := s.reserve(len(p) - written)
		if err != nil {
			return written, err
		}
		ctx, cancel := s.wd.context(s.m.ctx)
		chunk := append([]byte(nil), p[written:written+n]...)
		err = s.m.cfg.Send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Data{Data: &relayv1.Data{StreamId: s.id, Data: chunk}}})
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && s.wd.past() {
				err = os.ErrDeadlineExceeded
			}
			return written, err
		}
		written += n
	}
	return written, nil
}

// reserve waits for send credit and takes up to want bytes of it (at most
// MaxData).
func (s *Stream) reserve(want int) (int, error) {
	for {
		s.mu.Lock()
		if s.err != nil {
			s.mu.Unlock()
			return 0, ErrClosed
		}
		if s.sendCredit > 0 {
			n := min(int64(want), int64(MaxData), s.sendCredit)
			s.sendCredit -= n
			s.mu.Unlock()
			return int(n), nil
		}
		s.mu.Unlock()
		select {
		case <-s.writable:
		case <-s.done:
		case <-s.wd.expired():
			return 0, os.ErrDeadlineExceeded
		}
	}
}

// Close implements net.Conn: it ends the stream and tells the peer.
func (s *Stream) Close() error {
	return s.CloseWith(relayv1.Close_CODE_NORMAL, "closed")
}

// CloseWith ends the stream, telling the peer why.
func (s *Stream) CloseWith(code relayv1.Close_Code, reason string) error {
	s.mu.Lock()
	already := s.err != nil
	if !already {
		s.err = ErrClosed
	}
	s.buf = nil
	s.mu.Unlock()
	s.finish()
	if already {
		return nil //nolint:nilerr // closing a closed stream is a no-op
	}
	return s.m.cfg.Send(s.m.ctx, closeFrame(s.id, code, reason))
}

// LocalAddr implements net.Conn.
func (s *Stream) LocalAddr() net.Addr { return Addr("relay") }

// RemoteAddr implements net.Conn: the agent's LAN address as the relay saw it.
func (s *Stream) RemoteAddr() net.Addr {
	if r := s.open.GetLanRemote(); r != "" {
		return Addr(r)
	}
	return Addr(fmt.Sprintf("stream-%d", s.id))
}

// SetDeadline implements net.Conn.
func (s *Stream) SetDeadline(t time.Time) error {
	s.rd.set(t)
	s.wd.set(t)
	return nil
}

// SetReadDeadline implements net.Conn.
func (s *Stream) SetReadDeadline(t time.Time) error { s.rd.set(t); return nil }

// SetWriteDeadline implements net.Conn.
func (s *Stream) SetWriteDeadline(t time.Time) error { s.wd.set(t); return nil }

// Addr is a stream's address.
type Addr string

// Network implements net.Addr.
func (Addr) Network() string { return "relay" }

func (a Addr) String() string { return string(a) }

// deadline is a resettable deadline: expired returns a channel closed once
// it passes.
type deadline struct {
	mu    sync.Mutex
	at    time.Time
	timer *time.Timer
	ch    chan struct{}
}

func newDeadline() *deadline { return &deadline{ch: make(chan struct{})} }

func (d *deadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	select { // a passed deadline that is being reset gets a fresh channel
	case <-d.ch:
		d.ch = make(chan struct{})
	default:
	}
	d.at = t
	if t.IsZero() {
		return
	}
	ch := d.ch
	if dur := time.Until(t); dur <= 0 {
		close(ch)
	} else {
		d.timer = time.AfterFunc(dur, func() { close(ch) })
	}
}

func (d *deadline) expired() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ch
}

func (d *deadline) past() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.at.IsZero() && !time.Now().Before(d.at)
}

// context derives a context from parent that ends at the deadline, if set.
func (d *deadline) context(parent context.Context) (context.Context, context.CancelFunc) {
	d.mu.Lock()
	at := d.at
	d.mu.Unlock()
	if at.IsZero() {
		return context.WithCancel(parent)
	}
	return context.WithDeadline(parent, at)
}
