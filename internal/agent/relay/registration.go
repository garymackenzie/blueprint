package relay

import (
	"bufio"
	"context"
	"errors"
	"net"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

// Registration through the relay (ADR-0022): a node agent's own HTTPS to
// the hub's registration API, carried blind like a blind tunnel, even when
// the hub trusts this relay. A new agent has no certificate to show, and a
// renewal proves itself to the hub.

// Registration limits on the LAN side.
const (
	// DefaultMaxRegistration is the default for Server.MaxRegistration.
	DefaultMaxRegistration = 4
	// registrationLifetime bounds one registration connection.
	registrationLifetime = 2 * time.Minute
	// Per LAN source address: a burst of 3, then 6 a minute.
	registrationBurst = 3
	registrationRate  = 6.0 / 60 // per second
	// maxRegistrationSources bounds the per-address table; when full, it
	// starts again (a flood from many addresses still meets MaxRegistration).
	maxRegistrationSources = 1024
)

// ErrRegistrationOff means the hub doesn't accept registration through relays.
var ErrRegistrationOff = errors.New("the hub doesn't accept registration through relays")

// regLimits is the relay's registration budget: streams open at once, and a
// token bucket per LAN source address.
type regLimits struct {
	mu      sync.Mutex
	open    int
	sources map[string]*regBucket
}

type regBucket struct {
	tokens float64
	last   time.Time
}

// admit reserves a place for a registration from ip, or reports why not.
// release gives the place back.
func (l *regLimits) admit(ip string, maxOpen int, now time.Time) (release func(), why string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sources == nil || len(l.sources) >= maxRegistrationSources {
		l.sources = map[string]*regBucket{}
	}
	b := l.sources[ip]
	if b == nil {
		b = &regBucket{tokens: registrationBurst, last: now}
		l.sources[ip] = b
	}
	b.tokens = min(registrationBurst, b.tokens+now.Sub(b.last).Seconds()*registrationRate)
	b.last = now
	switch {
	case l.open >= maxOpen:
		return nil, "too many registrations at once"
	case b.tokens < 1:
		return nil, "registration rate limit"
	}
	b.tokens--
	l.open++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.open--
			l.mu.Unlock()
		})
	}, ""
}

func remoteIP(c net.Conn) string {
	host, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	return host
}

// serveRegistration carries one node agent's registration connection: the
// preamble's answer, then its bytes both ways over a registration stream.
func (s *Server) serveRegistration(ctx context.Context, c net.Conn, br *bufio.Reader, open *relayv1.LanOpen, up *upstream) {
	reply := func(st relayv1.LanReply_Status, msg string) bool {
		return WriteReply(c, &relayv1.LanReply{Status: st, Trust: agentv1.RelayTrust_RELAY_TRUST_BLIND, Message: msg}) == nil
	}
	switch {
	case open.GetPurpose() != relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION:
		reply(relayv1.LanReply_STATUS_REFUSED, "unknown purpose")
		return
	case up == nil:
		reply(relayv1.LanReply_STATUS_NO_UPSTREAM, "no tunnel to the hub")
		return
	case !up.registration:
		reply(relayv1.LanReply_STATUS_REFUSED, ErrRegistrationOff.Error())
		return
	case open.GetProbe():
		reply(relayv1.LanReply_STATUS_READY, "")
		return
	}
	release, why := s.regs.admit(remoteIP(c), s.MaxRegistration, time.Now())
	if release == nil {
		reply(relayv1.LanReply_STATUS_BUSY, why)
		return
	}
	defer release()
	st, err := up.mux.Open(ctx, &relayv1.Open{LanRemote: c.RemoteAddr().String(), Purpose: relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION})
	if err != nil {
		reply(relayv1.LanReply_STATUS_BUSY, err.Error())
		return
	}
	defer func() { _ = st.Close() }()
	if !reply(relayv1.LanReply_STATUS_READY, "") {
		return
	}
	// Registration is a few short requests: its connection ends by this
	// deadline whatever the agent does.
	_ = c.SetDeadline(time.Now().Add(registrationLifetime))
	s.Log.DebugContext(ctx, "relaying a registration", "remote", c.RemoteAddr().String(), "stream", st.ID())
	pipe(c, br, st)
}

// DialRegistration opens a registration stream for an agent in this process
// (the relay's own agent renewing through its own relay tunnel). It has the
// net.Dialer DialContext signature.
func (s *Server) DialRegistration(ctx context.Context, _, _ string) (net.Conn, error) {
	s.mu.Lock()
	up := s.up
	s.mu.Unlock()
	switch {
	case up == nil:
		return nil, ErrNoUpstream
	case !up.registration:
		return nil, ErrRegistrationOff
	}
	return up.mux.Open(ctx, &relayv1.Open{LanRemote: "local", Purpose: relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION})
}
