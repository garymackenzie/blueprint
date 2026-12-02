package relay

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

var mdnsAd = relayAd{instance: "bp-bench-c1", fleet: "lab", site: "bench", port: 8444, ips: []net.IP{net.ParseIP("10.0.0.5"), net.ParseIP("192.168.1.5")}}

func TestMDNSRoundTrip(t *testing.T) {
	t.Parallel()
	q := mdnsQuery(42)
	id, ok := wantsRelay(q)
	if !ok || id != 42 {
		t.Fatalf("query not recognised: %d %v", id, ok)
	}
	answer := mdnsAnswer(id, mdnsAd)
	if got := parseAnswer(answer, "lab", "bench"); !slices.Equal(got, []string{"10.0.0.5:8444", "192.168.1.5:8444"}) {
		t.Fatalf("addresses %v", got)
	}
	for name, fs := range map[string][2]string{"other site": {"lab", "elsewhere"}, "other fleet": {"prod", "bench"}} {
		if got := parseAnswer(answer, fs[0], fs[1]); got != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
	if _, ok := wantsRelay(answer); ok {
		t.Fatal("an answer taken for a query")
	}
	if parseAnswer(q, "lab", "bench") != nil {
		t.Fatal("a query taken for an answer")
	}
	other := append([]byte(nil), q...)
	copy(other[13:], "_xx")
	if _, ok := wantsRelay(other); ok {
		t.Fatal("another service's query answered")
	}
}

func TestReadNameCompressionAndLoops(t *testing.T) {
	t.Parallel()
	msg := appendName(make([]byte, 12), "relay.local.")
	msg = append(msg, 0xc0, 12) // pointer to the name above
	name, end, err := readName(msg, len(msg)-2)
	if err != nil || name != "relay.local." || end != len(msg) {
		t.Fatalf("compressed name %q %d %v", name, end, err)
	}
	loop := append(make([]byte, 12), 0xc0, 12) // points at itself
	if _, _, err := readName(loop, 12); !errors.Is(err, errMalformed) {
		t.Fatalf("pointer loop: %v", err)
	}
	for _, bad := range [][]byte{{5, 'a'}, {0xc0}, {64}, {}} {
		if _, _, err := readName(bad, 0); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// fakePacketConn feeds queries to a responder and records its answers.
type fakePacketConn struct {
	mu      sync.Mutex
	in      []fakePacket
	answers []*net.UDPAddr
}

type fakePacket struct {
	data []byte
	from *net.UDPAddr
}

func (c *fakePacketConn) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.in) == 0 {
		return 0, nil, net.ErrClosed
	}
	p := c.in[0]
	c.in = c.in[1:]
	return copy(b, p.data), p.from, nil
}

func (c *fakePacketConn) WriteToUDP(_ []byte, addr *net.UDPAddr) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers = append(c.answers, addr)
	return 0, nil
}

func TestResponderAnswersOnLinkAndRateLimits(t *testing.T) {
	t.Parallel()
	onLink := func(ip net.IP) bool { return ip.Equal(net.ParseIP("10.0.0.7")) }
	near := &net.UDPAddr{IP: net.ParseIP("10.0.0.7"), Port: 5353}
	far := &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 5353}
	c := &fakePacketConn{}
	c.in = append(c.in, fakePacket{mdnsQuery(1), far}, fakePacket{[]byte("junk"), near})
	for range answerRate + 5 {
		c.in = append(c.in, fakePacket{mdnsQuery(2), near})
	}
	(&Responder{onLink: onLink}).serve(t.Context(), c, mdnsAd)
	if len(c.answers) != answerRate {
		t.Fatalf("%d answers, want %d (none off-link, rate limited)", len(c.answers), answerRate)
	}
	for _, a := range c.answers {
		if !a.IP.Equal(near.IP) {
			t.Fatalf("answered %v", a)
		}
	}
}

func TestResponderAnnouncement(t *testing.T) {
	t.Parallel()
	id := &agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "c1"}
	r := &Responder{Identity: id, Addresses: []string{"[fd00::1]:8444", "10.0.0.5:8444", "10.0.0.6:9999", "relay.lan:8444"}}
	ad, err := r.ad()
	if err != nil || ad.port != 8444 || len(ad.ips) != 1 || ad.instance != "bp-bench-c1" {
		t.Fatalf("ad %+v %v", ad, err)
	}
	if _, err = (&Responder{Identity: id, Addresses: []string{"relay.lan:8444"}}).ad(); err == nil {
		t.Fatal("no IPv4 address accepted")
	}
	if err = (&Responder{Identity: id}).Run(t.Context()); err == nil {
		t.Fatal("ran with nothing to announce")
	}
	long := instanceName(&agentv1.Identity{Site: strings.Repeat("s", 40), Cluster: strings.Repeat("c", 30)})
	if len(long) > 63 || strings.HasSuffix(long, "-") {
		t.Fatalf("instance name %q", long)
	}
}

func TestDiscoverer(t *testing.T) {
	t.Parallel()
	calls := 0
	answer := mdnsAnswer(1, mdnsAd)
	d := &Discoverer{
		Identity: &agentv1.Identity{Fleet: "lab", Site: "bench"}, Every: time.Hour,
		Exchange: func(_ context.Context, q []byte, _ time.Duration) ([][]byte, error) {
			calls++
			if _, ok := wantsRelay(q); !ok {
				t.Error("not a relay query")
			}
			return [][]byte{answer, answer, []byte("junk")}, nil
		},
	}
	got := d.Find(t.Context())
	if !slices.Equal(got, []string{"10.0.0.5:8444", "192.168.1.5:8444"}) {
		t.Fatalf("found %v", got)
	}
	if again := d.Find(t.Context()); !slices.Equal(again, got) || calls != 1 {
		t.Fatalf("not cached: %v after %d calls", again, calls)
	}
	failing := &Discoverer{Identity: d.Identity, Exchange: func(context.Context, []byte, time.Duration) ([][]byte, error) {
		return nil, errors.New("no multicast")
	}}
	if got := failing.Find(t.Context()); got != nil {
		t.Fatalf("found %v without multicast", got)
	}
}

// A fresh image that doesn't know its fleet or site yet accepts any relay;
// one that knows its fleet, any relay of it (ADR-0022).
func TestDiscovererWithoutFleetOrSite(t *testing.T) {
	t.Parallel()
	answer := mdnsAnswer(1, mdnsAd)
	for _, tt := range []struct {
		id   *agentv1.Identity
		want bool
	}{
		{&agentv1.Identity{}, true},
		{&agentv1.Identity{Fleet: "lab"}, true},
		{&agentv1.Identity{Fleet: "prod"}, false},
		{&agentv1.Identity{Fleet: "lab", Site: "dock"}, false},
	} {
		d := &Discoverer{Identity: tt.id, Exchange: func(context.Context, []byte, time.Duration) ([][]byte, error) {
			return [][]byte{answer}, nil
		}}
		if got := len(d.Find(t.Context())) > 0; got != tt.want {
			t.Errorf("%v: found = %v, want %v", tt.id, got, tt.want)
		}
	}
}

func TestPathUsesDiscoveredRelays(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	h := newPath()
	h.p.Discover = func(context.Context) []string { return []string{r.addr()} }
	if got := greeting(t, h.p, hub); got != "relay" {
		t.Fatalf("went %q, want the discovered relay", got)
	}
}

func TestMulticastLoopback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &Responder{Identity: &agentv1.Identity{Fleet: "lab", Site: "loop", Cluster: "c"}, Addresses: []string{"10.1.2.3:8444"}}
	errc := make(chan error, 1)
	go func() { errc <- r.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-errc:
		t.Skipf("no multicast here: %v", err)
	default:
	}
	answers, err := multicastExchange(ctx, mdnsQuery(7), 500*time.Millisecond)
	if err != nil {
		t.Skipf("no multicast here: %v", err)
	}
	for _, a := range answers {
		if got := parseAnswer(a, "lab", "loop"); slices.Contains(got, "10.1.2.3:8444") {
			return
		}
	}
	t.Skip("no multicast loopback in this environment")
}

func FuzzMDNS(f *testing.F) {
	f.Add(mdnsQuery(1))
	f.Add(mdnsAnswer(1, mdnsAd))
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _, _ = parseMessage(data)
		_ = parseAnswer(data, "lab", "bench")
		_, _ = wantsRelay(data)
	})
}
