package scale

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// echoServer accepts connections and echoes each line back until closed.
func echoServer(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// roundTrip writes a line and waits up to wait for it to come back.
func roundTrip(c net.Conn, wait time.Duration) error {
	if err := c.SetDeadline(time.Now().Add(wait)); err != nil {
		return err
	}
	if _, err := c.Write([]byte("ping\n")); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return err
	}
	if line != "ping\n" {
		return errors.New("got " + line)
	}
	return nil
}

// tryRoundTrip dials addr and round-trips a line; a reset during the dial
// counts as the error.
func tryRoundTrip(t *testing.T, addr string) error {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return roundTrip(c, 2*time.Second)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func newProxy(t *testing.T) *Proxy {
	t.Helper()
	p, err := NewProxy(context.Background(), "127.0.0.1:0", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestProxyForwardsInPassMode(t *testing.T) {
	t.Parallel()
	p := newProxy(t)
	c := dial(t, p.Addr())
	for range 3 {
		if err := roundTrip(c, 2*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if p.Mode() != Pass || p.Conns() != 1 {
		t.Fatalf("mode %v, %d conns", p.Mode(), p.Conns())
	}
}

func TestProxyBlackholeIsSilentThenHeals(t *testing.T) {
	t.Parallel()
	p := newProxy(t)
	old := dial(t, p.Addr())
	if err := roundTrip(old, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	p.SetMode(Blackhole)
	// Open connections stay open but carry nothing: the peer only notices
	// by timing out, as on a dead WAN link.
	if err := roundTrip(old, 300*time.Millisecond); !isTimeout(err) {
		t.Fatalf("blackholed connection: %v, want a timeout", err)
	}
	// New connections are accepted and held, never forwarded.
	held := dial(t, p.Addr())
	if err := roundTrip(held, 300*time.Millisecond); !isTimeout(err) {
		t.Fatalf("connection opened during the blackhole: %v, want a timeout", err)
	}
	p.SetMode(Pass)
	// Healing closes what the outage held (both ends would have given up),
	// and new connections work again.
	if err := roundTrip(old, 2*time.Second); err == nil || isTimeout(err) {
		t.Fatalf("held connection after healing: %v, want it closed", err)
	}
	if err := roundTrip(dial(t, p.Addr()), 2*time.Second); err != nil {
		t.Fatalf("after healing: %v", err)
	}
}

func TestProxyResetClosesAndRefuses(t *testing.T) {
	t.Parallel()
	p := newProxy(t)
	old := dial(t, p.Addr())
	if err := roundTrip(old, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	p.SetMode(Reset)
	if err := roundTrip(old, 2*time.Second); err == nil || isTimeout(err) {
		t.Fatalf("connection after a reset: %v, want it closed at once", err)
	}
	if err := tryRoundTrip(t, p.Addr()); err == nil || isTimeout(err) {
		t.Fatalf("new connection during a reset: %v, want it closed at once", err)
	}
	p.SetMode(Pass)
	if err := roundTrip(dial(t, p.Addr()), 2*time.Second); err != nil {
		t.Fatalf("after the reset: %v", err)
	}
}

func TestProxyUnreachableTargetAndClose(t *testing.T) {
	t.Parallel()
	dead := echoServer(t)
	p, err := NewProxy(context.Background(), "127.0.0.1:0", "127.0.0.1:1") // nothing listens on port 1
	if err != nil {
		t.Fatal(err)
	}
	if err := tryRoundTrip(t, p.Addr()); err == nil || isTimeout(err) {
		t.Fatalf("unreachable target: %v, want the client closed", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if _, err := NewProxy(context.Background(), "256.0.0.1:0", dead); err == nil {
		t.Fatal("bad listen address accepted")
	}
	if got := Mode(9).String(); got != "mode(9)" {
		t.Fatalf("unknown mode string %q", got)
	}
}
