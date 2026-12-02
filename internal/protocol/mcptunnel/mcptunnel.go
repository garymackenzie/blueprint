// Package mcptunnel carries MCP JSON-RPC over the agent tunnel (ADR-0002,
// ADR-0016). Each MCP session is a stream: McpMessage frames with the same
// stream_id. A Conn is one end of a stream, usable as an MCP SDK Transport
// on both sides: the agent serves a stream, the hub opens one as a client.
//
// The package does no I/O itself. Messages go out through the SendFunc the
// owner gives it (the tunnel, or NATS) and come in through Deliver.
package mcptunnel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// MaxMessage is the largest JSON-RPC message a Conn sends or accepts, in
// bytes: well inside a 1 MiB tunnel frame, which NATS also carries
// (ADR-0007). Tools keep their results under ResultBudget so that a result
// and its envelope fit.
const MaxMessage = 768 << 10

// ResultBudget is how many bytes of structured content a tool returns at
// most; larger results are paged.
const ResultBudget = 512 << 10

// inbox is how many messages may wait for the MCP session to read them.
// A peer that sends more without waiting for answers is misbehaving: the
// stream is closed rather than blocking the tunnel's read loop.
const inbox = 32

// endTimeout bounds telling the peer that a stream closed.
const endTimeout = 5 * time.Second

// Errors.
var (
	ErrClosed    = errors.New("mcp stream closed")
	ErrTooLarge  = errors.New("mcp message too large")
	ErrBackedUp  = errors.New("mcp stream backed up")
	ErrBadStream = errors.New("invalid mcp stream id")
)

// SendFunc delivers one McpMessage to the peer.
type SendFunc func(ctx context.Context, m *agentv1.McpMessage) error

// NewStreamID returns a random stream ID (128 bits, 32 lowercase hex
// characters). The hub chooses them; they are unguessable, so a reply can't
// be steered into another caller's stream.
func NewStreamID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+)
	return hex.EncodeToString(b[:])
}

// ValidStreamID reports whether id has the form NewStreamID produces.
func ValidStreamID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Conn is one end of a stream. It implements mcp.Transport (returning
// itself) and mcp.Connection. Safe for concurrent use.
type Conn struct {
	stream  string
	send    SendFunc
	base    context.Context // for the end message sent by Close
	onClose func()

	in        chan []byte
	done      chan struct{}
	closeOnce sync.Once
	peerEnded bool // set before done is closed by PeerClosed

	sent atomic.Uint64 // messages handed to send without error

	mu       sync.Mutex
	lastUsed time.Time
	now      func() time.Time
}

var (
	_ mcp.Transport  = (*Conn)(nil)
	_ mcp.Connection = (*Conn)(nil)
)

// Options configures a Conn.
type Options struct {
	// OnClose runs once when the stream closes, from either side.
	OnClose func()
	// Now is replaceable in tests.
	Now func() time.Time
}

// New returns the end of stream that sends through send. ctx bounds the
// end message sent when the stream is closed from this side; it is the
// owner's long-lived context, not a request's.
func New(ctx context.Context, stream string, send SendFunc, opts Options) (*Conn, error) {
	if !ValidStreamID(stream) {
		return nil, ErrBadStream
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Conn{
		stream: stream, send: send, base: ctx, onClose: opts.OnClose,
		in: make(chan []byte, inbox), done: make(chan struct{}), now: now, lastUsed: now(),
	}, nil
}

// Connect implements mcp.Transport. A Conn is used for one session.
func (c *Conn) Connect(context.Context) (mcp.Connection, error) { return c, nil }

// SessionID implements mcp.Connection.
func (c *Conn) SessionID() string { return c.stream }

// LastUsed is when a message last went either way.
func (c *Conn) LastUsed() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastUsed
}

func (c *Conn) touch() {
	c.mu.Lock()
	c.lastUsed = c.now()
	c.mu.Unlock()
}

// Deliver hands the session a message from the peer. It never blocks: if
// the session isn't keeping up, the stream is closed and ErrBackedUp
// returned. An empty message with end set closes the stream.
func (c *Conn) Deliver(m *agentv1.McpMessage) error {
	if m.GetEnd() {
		c.PeerClosed()
		return nil
	}
	data := m.GetJsonrpc()
	if len(data) > MaxMessage {
		_ = c.Close()
		return ErrTooLarge
	}
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	select {
	case c.in <- data:
		c.touch()
		return nil
	default:
		_ = c.Close()
		return ErrBackedUp
	}
}

// Read implements mcp.Connection.
func (c *Conn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case data := <-c.in:
		msg, err := jsonrpc.DecodeMessage(data)
		if err != nil {
			return nil, fmt.Errorf("decoding mcp message: %w", err)
		}
		return msg, nil
	case <-c.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Write implements mcp.Connection.
func (c *Conn) Write(ctx context.Context, msg jsonrpc.Message) error {
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return fmt.Errorf("encoding mcp message: %w", err)
	}
	if len(data) > MaxMessage {
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, len(data))
	}
	// Touch before sending: once send hands the message over, the peer can
	// act on it (answer it, or decide the stream is idle) before send
	// returns, and a later touch would record the wrong time (#202). A failed
	// attempt counts as use too; after one the SDK writes nothing more, so a
	// broken stream still goes idle and is closed.
	c.touch()
	if err = c.send(ctx, &agentv1.McpMessage{StreamId: c.stream, Jsonrpc: data}); err != nil {
		return fmt.Errorf("sending mcp message: %w", err)
	}
	c.sent.Add(1)
	return nil
}

// Close implements mcp.Connection: it closes the stream and tells the peer
// (best effort). Safe to call more than once.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		if !c.peerEnded {
			c.sendEnd()
		}
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

// sendEnd tells the peer the stream closed, within the owner's context: the
// SDK's Close has no context, and the session that asked may be gone.
//
// The directive below stops contextcheck propagating this to every caller of
// Close; contextcheck reads it itself, so nolintlint sees it as unused.
//
//nolint:contextcheck,nolintlint // deliberately the owner's long-lived context (see New), bounded by endTimeout
func (c *Conn) sendEnd() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.base), endTimeout)
	defer cancel()
	_ = c.send(ctx, &agentv1.McpMessage{StreamId: c.stream, End: true})
}

// PeerClosed closes the stream without telling the peer: it closed it, or
// it is gone (the tunnel dropped).
func (c *Conn) PeerClosed() {
	c.closeOnce.Do(func() {
		c.peerEnded = true
		close(c.done)
		if c.onClose != nil {
			c.onClose()
		}
	})
}

// Sent is how many messages Write has handed to the send function without
// an error. Once a request was handed over, the peer may have received it,
// even if the stream then closed: the hub doesn't retry it (#62).
func (c *Conn) Sent() uint64 { return c.sent.Load() }

// Done is closed when the stream closes.
func (c *Conn) Done() <-chan struct{} { return c.done }
