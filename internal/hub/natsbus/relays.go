package natsbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
)

// Site relays across replicas (ADR-0019 §4): every replica decides site
// relays from the same JetStream key-value bucket, site-relays, with
// compare-and-set, and announces each change on bp.relay.changed so the
// replicas holding the site's agents tell them.

// RelayBucket holds each site's relay assignment, keyed <fleet>.<site>.
const RelayBucket = "site-relays"

// RelaySubject announces a site relay change; the message is "<fleet>.<site>".
const RelaySubject = "bp.relay.changed"

// relayValue is an assignment as stored.
type relayValue struct {
	Epoch     uint64            `json:"epoch"`
	Relay     *relayID          `json:"relay,omitempty"`
	Mode      agentv1.AgentMode `json:"mode"`
	Addresses []string          `json:"addresses,omitempty"`
	Since     time.Time         `json:"since"`
	LostAt    time.Time         `json:"lost_at,omitzero"`
}

type relayID struct {
	Fleet   string `json:"fleet"`
	Site    string `json:"site"`
	Cluster string `json:"cluster,omitempty"`
	Node    string `json:"node,omitempty"`
}

// SiteRelays is the site-relays bucket as a relays.Store.
type SiteRelays struct {
	kv      jetstream.KeyValue
	nc      *nats.Conn
	subject string
	ctx     context.Context // the bus's: for announcement callbacks
}

// SiteRelays opens (creating if needed) the site-relays bucket.
func (b *Bus) SiteRelays(ctx context.Context) (*SiteRelays, error) {
	name, subject := RelayBucket, RelaySubject
	if b.namespace != "" {
		name, subject = RelayBucket+"-"+b.namespace, "bp.ns."+b.namespace+".relay.changed"
	}
	kv, err := b.js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: name, Description: "site -> its relay assignment (ADR-0019)", History: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("creating %s bucket: %w", name, err)
	}
	return &SiteRelays{kv: kv, nc: b.nc, subject: subject, ctx: b.ctx}, nil
}

func relayKey(fleet, site string) string { return fleet + "." + site }

// Get implements relays.Store.
func (s *SiteRelays) Get(ctx context.Context, fleet, site string) (relays.Assignment, uint64, error) {
	e, err := s.kv.Get(ctx, relayKey(fleet, site))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
		return relays.Assignment{}, 0, nil
	}
	if err != nil {
		return relays.Assignment{}, 0, fmt.Errorf("reading site relay: %w", err)
	}
	var v relayValue
	if err = json.Unmarshal(e.Value(), &v); err != nil {
		return relays.Assignment{}, 0, fmt.Errorf("decoding site relay: %w", err)
	}
	a := relays.Assignment{Epoch: v.Epoch, Mode: v.Mode, Addresses: v.Addresses, Since: v.Since, LostAt: v.LostAt}
	if v.Relay != nil {
		a.Relay = &agentv1.Identity{Fleet: v.Relay.Fleet, Site: v.Relay.Site, Cluster: v.Relay.Cluster, Node: v.Relay.Node}
	}
	return a, e.Revision(), nil
}

// CompareAndSet implements relays.Store.
func (s *SiteRelays) CompareAndSet(ctx context.Context, fleet, site string, a relays.Assignment, rev uint64) (uint64, error) {
	v := relayValue{Epoch: a.Epoch, Mode: a.Mode, Addresses: a.Addresses, Since: a.Since, LostAt: a.LostAt}
	if a.Relay != nil {
		v.Relay = &relayID{Fleet: a.Relay.GetFleet(), Site: a.Relay.GetSite(), Cluster: a.Relay.GetCluster(), Node: a.Relay.GetNode()}
	}
	data, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	var next uint64
	if rev == 0 {
		next, err = s.kv.Create(ctx, relayKey(fleet, site), data)
	} else {
		next, err = s.kv.Update(ctx, relayKey(fleet, site), data, rev)
	}
	if errors.Is(err, jetstream.ErrKeyExists) || isWrongSequence(err) {
		return 0, relays.ErrConflict
	}
	if err != nil {
		return 0, fmt.Errorf("storing site relay: %w", err)
	}
	return next, nil
}

// isWrongSequence reports a failed compare-and-set on a stale revision.
func isWrongSequence(err error) bool {
	var api *jetstream.APIError
	return errors.As(err, &api) && api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
}

// Announce tells every replica that a site's relay changed.
func (s *SiteRelays) Announce(fleet, site string) error {
	if err := s.nc.Publish(s.subject, []byte(relayKey(fleet, site))); err != nil {
		return fmt.Errorf("announcing site relay change: %w", err)
	}
	return nil
}

// OnAnnounce calls fn for every site relay change announced by any replica,
// until the connection closes. fn runs on NATS's dispatcher: it should
// return quickly.
func (s *SiteRelays) OnAnnounce(fn func(ctx context.Context, fleet, site string)) error {
	_, err := s.nc.Subscribe(s.subject, func(m *nats.Msg) {
		if fleet, site, ok := strings.Cut(string(m.Data), "."); ok {
			fn(s.ctx, fleet, site)
		}
	})
	if err != nil {
		return fmt.Errorf("subscribing to site relay changes: %w", err)
	}
	return nil
}
