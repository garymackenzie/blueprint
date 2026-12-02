package scale

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Mode is what a Proxy does with traffic.
type Mode int32

// Proxy modes.
const (
	// Pass forwards traffic both ways.
	Pass Mode = iota
	// Blackhole keeps connections open but forwards nothing, and holds new
	// ones without dialling the target: the peers only notice by timing out,
	// as on a dead WAN link.
	Blackhole
	// Reset closes every connection with a TCP reset, and resets new ones
	// at once, as when a load balancer or the hub restarts.
	Reset
)

func (m Mode) String() string {
	switch m {
	case Pass:
		return "pass"
	case Blackhole:
		return "blackhole"
	case Reset:
		return "reset"
	default:
		return fmt.Sprintf("mode(%d)", int32(m))
	}
}

// Proxy is a TCP proxy that can cut the sites behind it off from the hub
// (#28): their agents' tunnels go through it, everyone else's go direct.
type Proxy struct {
	target string
	ln     net.Listener
	ctx    context.Context //nolint:containedctx // bounds dials to the target for the proxy's lifetime
	cancel context.CancelFunc
	mode   atomic.Int32
	wg     sync.WaitGroup

	mu     sync.Mutex
	pairs  map[*pair]struct{}
	closed bool
}

// pair is one proxied connection; server is nil while held by a blackhole.
type pair struct {
	client, server net.Conn
	dead           atomic.Bool // forwarding stopped by a blackhole
}

// NewProxy listens on listen and forwards to target until Close.
func NewProxy(ctx context.Context, listen, target string) (*Proxy, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("proxy listen: %w", err)
	}
	pctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &Proxy{target: target, ln: ln, ctx: pctx, cancel: cancel, pairs: map[*pair]struct{}{}}
	p.wg.Go(p.accept)
	return p, nil
}

// Addr is the address the proxy listens on.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// Mode is the current mode.
func (p *Proxy) Mode() Mode { return Mode(p.mode.Load()) }

// Conns counts the connections the proxy holds.
func (p *Proxy) Conns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pairs)
}

// SetMode switches mode. Into Blackhole: open connections stop forwarding.
// Into Reset: every connection is reset. Back to Pass: connections a
// blackhole held are closed (both ends would have given up by then).
func (p *Proxy) SetMode(m Mode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode.Store(int32(m))
	for pr := range p.pairs {
		switch {
		case m == Blackhole:
			pr.dead.Store(true)
		case m == Reset, m == Pass && pr.dead.Load():
			pr.close()
			delete(p.pairs, pr)
		}
	}
}

// Close stops the proxy, closes every connection and waits for its goroutines.
func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.cancel()
	err := p.ln.Close()
	for pr := range p.pairs {
		pr.close()
		delete(p.pairs, pr)
	}
	p.mu.Unlock()
	p.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

func (p *Proxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return // closed
		}
		p.wg.Go(func() { p.serve(c) })
	}
}

func (p *Proxy) serve(c net.Conn) {
	pr := &pair{client: c}
	switch p.Mode() {
	case Reset:
		reset(c)
		return
	case Blackhole:
		pr.dead.Store(true)
	default:
		d := net.Dialer{Timeout: 10 * time.Second}
		s, err := d.DialContext(p.ctx, "tcp", p.target)
		if err != nil {
			reset(c)
			return
		}
		pr.server = s
	}
	if !p.add(pr) {
		pr.close()
		return
	}
	defer p.remove(pr)
	if pr.server == nil {
		pump(nil, c, pr) // hold: read and discard until healed or closed
		return
	}
	var wg sync.WaitGroup
	wg.Go(func() { pump(pr.server, c, pr) })
	pump(c, pr.server, pr)
	wg.Wait()
}

func (p *Proxy) add(pr *pair) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || Mode(p.mode.Load()) == Reset {
		return false
	}
	p.pairs[pr] = struct{}{}
	return true
}

func (p *Proxy) remove(pr *pair) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.pairs[pr]; ok {
		pr.close()
		delete(p.pairs, pr)
	}
}

// pump copies src to dst until src fails. While the pair is dead it reads
// and discards, so neither peer sees an error; a read error then ends only
// this direction, leaving the far side to time out on its own.
func pump(dst, src net.Conn, pr *pair) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && dst != nil && !pr.dead.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				err = werr
			}
		}
		if err != nil {
			if !pr.dead.Load() {
				pr.close()
			}
			return
		}
	}
}

func (pr *pair) close() {
	reset(pr.client)
	if pr.server != nil {
		reset(pr.server)
	}
}

// reset closes c with a TCP reset rather than an orderly close.
func reset(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = c.Close()
}
