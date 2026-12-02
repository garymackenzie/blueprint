package relay

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// mDNS discovery of the site relay (ADR-0019 §5), written on the standard
// library: a relay answers queries for _bp-relay._tcp.local with its
// address and its fleet and site; a node agent asks only when it knows no
// relay. Answers are hints: the hub handshake decides whether a relay is
// genuine. Only the few record types needed are encoded and parsed.

// Service is the relay's mDNS service name.
const Service = "_bp-relay._tcp.local."

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

const (
	typeA, typePTR, typeTXT, typeSRV = 1, 12, 16, 33
	classIN                          = 1
	flagUnicast                      = 0x8000 // QU bit in a question, cache-flush in an answer
	mdnsTTL                          = 120
	maxMessage                       = 1500
	queryWait                        = time.Second
	// answerRate bounds a relay's answers per second (no amplification).
	answerRate = 10
)

var errMalformed = errors.New("malformed mDNS message")

// mdnsQuery builds a query for the relay service, asking for unicast replies.
func mdnsQuery(id uint16) []byte {
	b := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(b[0:], id)
	binary.BigEndian.PutUint16(b[4:], 1) // one question
	b = appendName(b, Service)
	return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(b, typePTR), classIN|flagUnicast)
}

func appendName(b []byte, name string) []byte {
	for _, l := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if l == "" || len(l) > 63 {
			continue
		}
		b = append(b, byte(len(l))) //nolint:gosec // labels are at most 63 bytes (checked above)
		b = append(b, l...)
	}
	return append(b, 0)
}

// readName reads a possibly compressed name at off, returning it and the
// offset after it.
func readName(msg []byte, off int) (string, int, error) {
	var labels []string
	end, jumps := -1, 0
	for {
		if off >= len(msg) {
			return "", 0, errMalformed
		}
		n := int(msg[off])
		switch {
		case n == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(labels, ".") + ".", end, nil
		case n&0xc0 == 0xc0:
			if off+1 >= len(msg) || jumps > 8 {
				return "", 0, errMalformed
			}
			if end < 0 {
				end = off + 2
			}
			off = int(binary.BigEndian.Uint16(msg[off:]) & 0x3fff)
			jumps++
		case n > 63 || off+1+n > len(msg):
			return "", 0, errMalformed
		default:
			labels = append(labels, string(msg[off+1:off+1+n]))
			off += 1 + n
		}
	}
}

type record struct {
	name  string
	typ   uint16
	data  []byte
	start int // offset of data in the message (for names inside SRV)
}

// parseMessage returns the questions' names and types, and the records of
// every section.
func parseMessage(msg []byte) (questions []record, records []record, err error) {
	if len(msg) < 12 || len(msg) > maxMessage {
		return nil, nil, errMalformed
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	rr := int(binary.BigEndian.Uint16(msg[6:])) + int(binary.BigEndian.Uint16(msg[8:])) + int(binary.BigEndian.Uint16(msg[10:]))
	off := 12
	for range qd {
		var name string
		if name, off, err = readName(msg, off); err != nil || off+4 > len(msg) {
			return nil, nil, errMalformed
		}
		questions = append(questions, record{name: name, typ: binary.BigEndian.Uint16(msg[off:])})
		off += 4
	}
	for range rr {
		var name string
		if name, off, err = readName(msg, off); err != nil || off+10 > len(msg) {
			return nil, nil, errMalformed
		}
		typ := binary.BigEndian.Uint16(msg[off:])
		n := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+n > len(msg) {
			return nil, nil, errMalformed
		}
		records = append(records, record{name: name, typ: typ, data: msg[off : off+n], start: off})
		off += n
	}
	return questions, records, nil
}

// relayAd is what a relay announces.
type relayAd struct {
	instance    string // DNS label
	fleet, site string
	port        int
	ips         []net.IP
}

// mdnsAnswer builds the relay's answer: PTR, SRV, TXT and A records.
func mdnsAnswer(id uint16, ad relayAd) []byte {
	inst := ad.instance + "." + Service
	host := ad.instance + ".local."
	b := make([]byte, 12, 512)
	binary.BigEndian.PutUint16(b[0:], id)
	binary.BigEndian.PutUint16(b[2:], 0x8400)                // response, authoritative
	binary.BigEndian.PutUint16(b[6:], uint16(3+len(ad.ips))) //nolint:gosec // a few addresses
	rec := func(name string, typ, class uint16, data []byte) {
		b = appendName(b, name)
		b = binary.BigEndian.AppendUint16(b, typ)
		b = binary.BigEndian.AppendUint16(b, class)
		b = binary.BigEndian.AppendUint32(b, mdnsTTL)
		b = binary.BigEndian.AppendUint16(b, uint16(len(data))) //nolint:gosec // small records
		b = append(b, data...)
	}
	rec(Service, typePTR, classIN, appendName(nil, inst))
	srv := binary.BigEndian.AppendUint16(make([]byte, 4), uint16(ad.port)) //nolint:gosec // a port
	rec(inst, typeSRV, classIN|flagUnicast, appendName(srv, host))
	var txt []byte
	for _, kv := range []string{"v=1", "fleet=" + ad.fleet, "site=" + ad.site} {
		txt = append(append(txt, byte(len(kv))), kv...) //nolint:gosec // DNS-1123 labels: well under 255 bytes
	}
	rec(inst, typeTXT, classIN|flagUnicast, txt)
	for _, ip := range ad.ips {
		rec(host, typeA, classIN|flagUnicast, ip.To4())
	}
	return b
}

// srvInstance is one relay instance in an answer.
type srvInstance struct {
	port int
	host string
	ok   bool // its TXT names our fleet and site
}

// parseAnswer returns the relay addresses in an answer whose TXT names
// fleet and site. An empty fleet matches any relay, and an empty site any
// relay of the fleet: a fresh image that doesn't know them yet still finds
// a relay to register through. Answers are hints either way: the hub's
// certificate check and its fleet rule decide (ADR-0022).
func parseAnswer(msg []byte, fleet, site string) []string {
	_, recs, err := parseMessage(msg)
	if err != nil || msg[2]&0x80 == 0 {
		return nil
	}
	insts := map[string]*srvInstance{}
	get := func(n string) *srvInstance {
		if insts[n] == nil {
			insts[n] = &srvInstance{}
		}
		return insts[n]
	}
	hosts := map[string][]net.IP{}
	for _, r := range recs {
		switch r.typ {
		case typeSRV:
			if port, target, ok := parseSRV(msg, r); ok {
				i := get(r.name)
				i.port, i.host = port, target
			}
		case typeTXT:
			kv := parseTXT(r.data)
			get(r.name).ok = kv["v"] == "1" && (fleet == "" || kv["fleet"] == fleet && (site == "" || kv["site"] == site))
		case typeA:
			if len(r.data) == 4 {
				hosts[r.name] = append(hosts[r.name], net.IP(slices.Clone(r.data)))
			}
		}
	}
	var out []string
	for _, i := range insts {
		for _, ip := range hosts[i.host] {
			if i.ok && i.port != 0 {
				out = append(out, net.JoinHostPort(ip.String(), strconv.Itoa(i.port)))
			}
		}
	}
	slices.Sort(out)
	return out
}

func parseSRV(msg []byte, r record) (int, string, bool) {
	if len(r.data) < 7 {
		return 0, "", false
	}
	target, _, err := readName(msg, r.start+6)
	if err != nil {
		return 0, "", false
	}
	return int(binary.BigEndian.Uint16(r.data[4:])), target, true
}

func parseTXT(d []byte) map[string]string {
	kv := map[string]string{}
	for len(d) > 0 && int(d[0]) < len(d) {
		k, v, _ := strings.Cut(string(d[1:1+int(d[0])]), "=")
		kv[k] = v
		d = d[1+int(d[0]):]
	}
	return kv
}

// wantsRelay reports whether a query asks for the relay service.
func wantsRelay(msg []byte) (uint16, bool) {
	qs, _, err := parseMessage(msg)
	if err != nil || msg[2]&0x80 != 0 {
		return 0, false
	}
	for _, q := range qs {
		if strings.EqualFold(q.name, Service) && (q.typ == typePTR || q.typ == 255) {
			return binary.BigEndian.Uint16(msg), true
		}
	}
	return 0, false
}

// instanceName is a DNS label for id.
func instanceName(id *agentv1.Identity) string {
	parts := []string{"bp", id.GetSite(), id.GetCluster(), id.GetNode()}
	name := strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "-")
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.TrimRight(name, "-")
}

// Responder answers mDNS queries for the relay while it runs.
type Responder struct {
	Identity *agentv1.Identity
	// Addresses are the relay's advertised addresses (host:port); IPv4
	// ones are announced.
	Addresses []string
	Log       *slog.Logger
	// onLink replaces isOnLink in tests.
	onLink func(net.IP) bool
}

func (r *Responder) ad() (relayAd, error) {
	ad := relayAd{instance: instanceName(r.Identity), fleet: r.Identity.GetFleet(), site: r.Identity.GetSite()}
	for _, a := range r.Addresses {
		host, port, err := net.SplitHostPort(a)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || ip.To4() == nil {
			continue
		}
		p, _ := strconv.Atoi(port)
		if ad.port == 0 {
			ad.port = p
		}
		if p == ad.port {
			ad.ips = append(ad.ips, ip)
		}
	}
	if len(ad.ips) == 0 {
		return ad, errors.New("no IPv4 relay address to announce")
	}
	return ad, nil
}

// Run answers queries until ctx ends.
func (r *Responder) Run(ctx context.Context) error {
	ad, err := r.ad()
	if err != nil {
		return err
	}
	conn, err := net.ListenMulticastUDP("udp4", nil, mdnsGroup)
	if err != nil {
		return fmt.Errorf("mDNS: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() { _ = conn.Close() }()
	r.serve(ctx, conn, ad)
	return nil
}

type packetConn interface {
	ReadFromUDP(b []byte) (int, *net.UDPAddr, error)
	WriteToUDP(b []byte, addr *net.UDPAddr) (int, error)
}

// serve answers relay queries from conn until it fails, at most answerRate
// a second, and only to senders on a directly connected network.
func (r *Responder) serve(ctx context.Context, conn packetConn, ad relayAd) {
	buf := make([]byte, maxMessage)
	window, sent := time.Now(), 0
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		id, ok := wantsRelay(buf[:n])
		near := isOnLink
		if r.onLink != nil {
			near = r.onLink
		}
		if !ok || !near(from.IP) {
			continue
		}
		if now := time.Now(); now.Sub(window) > time.Second {
			window, sent = now, 0
		}
		if sent >= answerRate {
			continue
		}
		sent++
		if _, err = conn.WriteToUDP(mdnsAnswer(id, ad), from); err != nil && r.Log != nil {
			r.Log.DebugContext(ctx, "mDNS answer not sent", "to", from.String(), "err", err)
		}
	}
}

// isOnLink reports whether ip is on one of this host's networks (mDNS is
// link-local: a query from further away is not answered).
func isOnLink(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.Contains(ip) {
			return true
		}
	}
	return false
}

// Discoverer finds relays for its fleet and site by mDNS, at most once per
// Every; results are cached until then. With no fleet (or no site) in
// Identity it accepts any relay (of its fleet): see parseAnswer.
type Discoverer struct {
	Identity *agentv1.Identity
	Every    time.Duration // default 60s
	// Exchange sends query and returns the answers received within wait
	// (replaceable in tests). Default: multicast UDP.
	Exchange func(ctx context.Context, query []byte, wait time.Duration) ([][]byte, error)

	mu    sync.Mutex
	last  time.Time
	found []string
}

// Find returns relay addresses found by mDNS, asking again at most once
// per Every.
func (d *Discoverer) Find(ctx context.Context) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	every := d.Every
	if every <= 0 {
		every = time.Minute
	}
	if !d.last.IsZero() && time.Since(d.last) < every {
		return slices.Clone(d.found)
	}
	d.last = time.Now()
	exchange := d.Exchange
	if exchange == nil {
		exchange = multicastExchange
	}
	id := uint16(time.Now().UnixNano()) //nolint:gosec // a query ID, not security
	answers, err := exchange(ctx, mdnsQuery(id), queryWait)
	if err != nil {
		d.found = nil
		return nil
	}
	seen := map[string]bool{}
	d.found = nil
	for _, a := range answers {
		for _, addr := range parseAnswer(a, d.Identity.GetFleet(), d.Identity.GetSite()) {
			if !seen[addr] {
				seen[addr] = true
				d.found = append(d.found, addr)
			}
		}
	}
	return slices.Clone(d.found)
}

// multicastExchange sends query to the mDNS group from an ephemeral port
// and collects unicast answers for wait.
func multicastExchange(ctx context.Context, query []byte, wait time.Duration) ([][]byte, error) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp4", ":0")
	if err != nil {
		return nil, err
	}
	defer func() { _ = pc.Close() }()
	if _, err = pc.WriteTo(query, mdnsGroup); err != nil {
		return nil, err
	}
	_ = pc.SetReadDeadline(time.Now().Add(wait))
	var out [][]byte
	buf := make([]byte, maxMessage)
	for len(out) < 16 {
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			break
		}
		out = append(out, slices.Clone(buf[:n]))
	}
	return out, nil
}
