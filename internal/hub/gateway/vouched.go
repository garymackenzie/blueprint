package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/coder/websocket"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// Trusted mode (ADR-0019 §3): a cluster agent relay that the hub trusts
// for its fleet checks each node agent's certificate itself and opens a
// stream that vouches for it. The hub still checks the vouched identity
// (the relay's fleet and site, the current key, not revoked) and serves the
// stream with the same tunnel code, without a TLS session or WebSocket of
// its own.

var errTrustChanged = errors.New("relay trust mode changed")

// vouchedConn runs a tunnel over a vouched stream: length-prefixed Frames.
type vouchedConn struct {
	s   *relaymux.Stream
	max int
	wmu sync.Mutex
}

// Read implements frameConn.
func (v *vouchedConn) Read(context.Context) (websocket.MessageType, []byte, error) {
	msg, err := relaymux.ReadFrame(v.s, v.max)
	return websocket.MessageBinary, msg, err
}

// Write implements frameConn.
func (v *vouchedConn) Write(ctx context.Context, typ websocket.MessageType, data []byte) error {
	if typ != websocket.MessageBinary {
		return errors.New("vouched streams carry binary frames only")
	}
	v.wmu.Lock()
	defer v.wmu.Unlock()
	dl, _ := ctx.Deadline()
	_ = v.s.SetWriteDeadline(dl)
	return relaymux.WriteFrame(v.s, data)
}

// Ping implements frameConn: liveness is the relay tunnel's.
func (v *vouchedConn) Ping(context.Context) error { return nil }

// Close implements frameConn, telling the relay why.
func (v *vouchedConn) Close(code websocket.StatusCode, reason string) error {
	c := relayv1.Close_CODE_NORMAL
	switch {
	case strings.Contains(reason, errInvalidated.Error()):
		c = relayv1.Close_CODE_REVOKED
	case strings.Contains(reason, errTrustChanged.Error()):
		c = relayv1.Close_CODE_TRUST_CHANGED
	case code == websocket.StatusPolicyViolation:
		c = relayv1.Close_CODE_REFUSED
	}
	return v.s.CloseWith(c, reason)
}

// CloseNow implements frameConn.
func (v *vouchedConn) CloseNow() error { return v.s.Close() }

// trusted reports whether the relay may vouch now.
func (rt *relayTunnel) trusted() bool {
	return agentv1.RelayTrust(rt.trust.Load()) == agentv1.RelayTrust_RELAY_TRUST_TRUSTED
}

// SetRelayTrust changes the trust mode granted to a relay this replica
// holds, telling it with TrustUpdate. Leaving trusted mode closes the
// streams it vouched for, so their agents reconnect blind.
func (g *Gateway) SetRelayTrust(ctx context.Context, id *agentv1.Identity, trust agentv1.RelayTrust) {
	if trust == agentv1.RelayTrust_RELAY_TRUST_TRUSTED && id.GetNode() != "" {
		trust = agentv1.RelayTrust_RELAY_TRUST_BLIND // only a cluster agent may be trusted
	}
	g.mu.Lock()
	rt := g.relays[identityKey(id)]
	g.mu.Unlock()
	if rt == nil || rt.trust.Swap(int32(trust)) == int32(trust) {
		return
	}
	g.cfg.Logger.InfoContext(ctx, "relay trust mode", "relay", identityKey(id), "trust", trust.String())
	_ = rt.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Trust{Trust: &relayv1.TrustUpdate{Trust: trust}}})
	if trust == agentv1.RelayTrust_RELAY_TRUST_TRUSTED {
		return
	}
	g.mu.Lock()
	var vouched []*tunnel
	for _, t := range g.conns {
		if t.info.Vouched && t.info.ViaSession == rt.info.SessionID {
			vouched = append(vouched, t)
		}
	}
	g.mu.Unlock()
	for _, t := range vouched {
		t.cancel(errTrustChanged)
	}
}

// checkVouch applies the hub's checks to a relay's vouch.
func (g *Gateway) checkVouch(ctx context.Context, rt *relayTunnel, v *relayv1.Vouch) (relayv1.Close_Code, error) {
	id, via := v.GetIdentity(), rt.info.Identity
	switch {
	case !rt.trusted():
		return relayv1.Close_CODE_TRUST_CHANGED, errors.New("this relay may not vouch")
	case protocol.ValidateIdentity(id, v.GetMode()) != nil:
		return relayv1.Close_CODE_REFUSED, errors.New("invalid vouched identity")
	case id.GetFleet() != via.GetFleet() || id.GetSite() != via.GetSite():
		return relayv1.Close_CODE_REFUSED, fmt.Errorf("%w: %s through relay %s", errOtherSite, identityKey(id), identityKey(via))
	}
	current, revoked, err := g.cfg.Directory.CurrentKey(ctx, id)
	switch {
	case errors.Is(err, ErrUnknownAgent):
		return relayv1.Close_CODE_REVOKED, ErrUnknownAgent
	case err != nil:
		return relayv1.Close_CODE_REFUSED, err // fail closed, like a new tunnel
	case revoked || current != v.GetKeyFingerprint():
		return relayv1.Close_CODE_REVOKED, errors.New("not the agent's current key, or the agent is revoked")
	}
	return relayv1.Close_CODE_UNSPECIFIED, nil
}

// serveVouched serves a vouched stream as the agent's tunnel until it ends.
func (g *Gateway) serveVouched(ctx context.Context, rt *relayTunnel, s *relaymux.Stream) {
	v := s.OpenFrame().GetVouch()
	hctx, cancelCheck := context.WithTimeout(ctx, g.cfg.RelayHandshake)
	code, err := g.checkVouch(hctx, rt, v)
	cancelCheck()
	if err != nil {
		g.cfg.Logger.WarnContext(ctx, "vouched agent refused", "relay", identityKey(rt.info.Identity), "agent", identityKey(v.GetIdentity()), "err", err)
		_ = s.CloseWith(code, err.Error())
		return
	}
	tctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := &tunnel{
		ws: &vouchedConn{s: s, max: g.cfg.MaxFrame}, cancel: cancel, keyFP: v.GetKeyFingerprint(),
		info: Conn{
			Identity: v.GetIdentity(), Mode: v.GetMode(), Since: g.cfg.Now(), Vouched: true,
			Via: rt.info.Identity, ViaSession: rt.info.SessionID,
			Remote: identityKey(rt.info.Identity) + " " + s.RemoteAddr().String(),
		},
	}
	if err = g.handshake(tctx, t); err != nil {
		g.cfg.Logger.WarnContext(ctx, "vouched agent handshake failed", "agent", identityKey(t.info.Identity), "err", err)
		_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "handshake failed")
		return
	}
	g.register(tctx, t)
	_ = rt.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Authenticated{Authenticated: &relayv1.Authenticated{
		StreamId: s.ID(), Identity: t.info.Identity,
	}}})
	reason := g.serve(tctx, t)
	g.unregister(tctx, t, reason)
}
