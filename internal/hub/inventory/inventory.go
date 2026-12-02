// Package inventory is the hub's read model of the fleet for people (#27):
// sites, clusters, nodes and agents with their connection status, and each
// agent's observed resources. Pure types and rules; queries live in store,
// HTTP in server.
package inventory

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

// AgentStatus is an agent's connection state, from when the hub last heard
// from it.
type AgentStatus string

// Agent statuses.
const (
	Online  AgentStatus = "online"  // heard from within Thresholds.Online
	Stale   AgentStatus = "stale"   // heard from within Thresholds.Stale
	Offline AgentStatus = "offline" // longer ago, or never
)

// SiteStatus rolls a site's agents up.
type SiteStatus string

// Site statuses.
const (
	SiteOnline   SiteStatus = "online"   // every agent online
	SiteDegraded SiteStatus = "degraded" // some agents stale or offline
	SiteOffline  SiteStatus = "offline"  // no agent online
	SiteUnknown  SiteStatus = "unknown"  // no agent has connected yet
)

// ValidSiteStatus reports whether s names a site status.
func ValidSiteStatus(s string) bool {
	switch SiteStatus(s) {
	case SiteOnline, SiteDegraded, SiteOffline, SiteUnknown:
		return true
	}
	return false
}

// Thresholds turn "last heard from" into a status.
type Thresholds struct {
	Online time.Duration // within this: online (about three heartbeats)
	Stale  time.Duration // within this: stale; beyond: offline
}

// DefaultThresholds suit the default 30 s heartbeat.
var DefaultThresholds = Thresholds{Online: 90 * time.Second, Stale: 15 * time.Minute}

// Of returns the status of an agent last seen at lastSeen (zero: never).
func (t Thresholds) Of(lastSeen, now time.Time) AgentStatus {
	switch {
	case lastSeen.IsZero():
		return Offline
	case now.Sub(lastSeen) <= t.Online:
		return Online
	case now.Sub(lastSeen) <= t.Stale:
		return Stale
	}
	return Offline
}

// Scope limits what a caller sees: its fleets (none: every fleet).
type Scope struct{ Fleets []string }

// Sees reports whether the scope covers fleet.
func (s Scope) Sees(fleet string) bool {
	if len(s.Fleets) == 0 {
		return true
	}
	for _, f := range s.Fleets {
		if f == fleet {
			return true
		}
	}
	return false
}

// AgentCounts counts agents by status.
type AgentCounts struct {
	Total   int `json:"total"`
	Online  int `json:"online"`
	Stale   int `json:"stale"`
	Offline int `json:"offline"`
}

// Summary is the fleet overview.
type Summary struct {
	Fleets   int                `json:"fleets"`
	Sites    int                `json:"sites"`
	Clusters int                `json:"clusters"`
	Nodes    int                `json:"nodes"`
	Agents   AgentCounts        `json:"agents"`
	ByStatus map[SiteStatus]int `json:"sites_by_status"`
	// Resources is how many observed resources the hub holds.
	Resources int64 `json:"resources"`
}

// Location is where a site is, from its lat/lon labels.
type Location struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// LocationOf reads a site's "lat" and "lon" labels; nil if absent or invalid.
func LocationOf(labels map[string]string) *Location {
	lat, err1 := strconv.ParseFloat(labels["lat"], 64)
	lon, err2 := strconv.ParseFloat(labels["lon"], 64)
	if err1 != nil || err2 != nil || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return nil
	}
	return &Location{Lat: lat, Lon: lon}
}

// Site is one site with its roll-up.
type Site struct {
	Fleet    string            `json:"fleet"`
	Name     string            `json:"site"`
	Labels   map[string]string `json:"labels"`
	Location *Location         `json:"location,omitempty"`
	Clusters int               `json:"clusters"`
	Nodes    int               `json:"nodes"`
	Agents   AgentCounts       `json:"agents"`
	LastSeen *time.Time        `json:"last_seen,omitempty"`
	Status   SiteStatus        `json:"status"`
}

// SiteQuery selects a page of sites.
type SiteQuery struct {
	Scope  Scope
	Fleet  string     // only this fleet
	Search string     // in fleet, site and label text
	Status SiteStatus // only this status
	After  SiteCursor // the page after this site
	Limit  int
}

// SiteCursor is where a page of sites starts.
type SiteCursor struct {
	Fleet string `json:"f"`
	Site  string `json:"s"`
}

// Agent is one agent at a site.
type Agent struct {
	Fleet        string      `json:"fleet"`
	Site         string      `json:"site"`
	Cluster      string      `json:"cluster,omitempty"`
	Node         string      `json:"node,omitempty"`
	Mode         string      `json:"mode"`
	Status       AgentStatus `json:"status"`
	LastSeen     *time.Time  `json:"last_seen,omitempty"`
	LastFullSync *time.Time  `json:"last_full_sync,omitempty"`
	Generation   int64       `json:"generation"`
	Syncing      bool        `json:"syncing"` // no complete snapshot yet, or a resync is pending
	ResyncReason string      `json:"resync_reason,omitempty"`
	Resources    int         `json:"resources"`
	// Path is how the agent last reached the hub (ADR-0019): "direct",
	// "relayed" (its own tunnel, end to end through a relay) or "vouched"
	// (a trusted relay spoke for it); Via is that relay.
	Path string    `json:"path,omitempty"`
	Via  *AgentRef `json:"via,omitempty"`
}

// AgentRef names an agent at the same site.
type AgentRef struct {
	Cluster string `json:"cluster,omitempty"`
	Node    string `json:"node,omitempty"`
}

// SiteRelay is a site's relay (ADR-0019).
type SiteRelay struct {
	Agent *AgentRef `json:"agent,omitempty"` // nil: no relay, agents connect directly
	Mode  string    `json:"mode,omitempty"`
	// Trust is the mode in effect: "blind" (the default, and always while a
	// node agent is the relay) or "trusted".
	Trust string    `json:"trust"`
	Epoch uint64    `json:"epoch"`
	Since time.Time `json:"since"`
	Lost  bool      `json:"lost,omitempty"` // the relay is gone, in its grace period
}

// SiteDetail is a site with its agents ("agent_list": "agents" is the
// site's counts).
type SiteDetail struct {
	Site
	Agents []Agent    `json:"agent_list"`
	Relay  *SiteRelay `json:"relay,omitempty"`
}

// ResourceQuery selects a page of an agent's resources.
type ResourceQuery struct {
	Layer  int    // 0: every layer
	Kind   string // only this kind
	Search string // in namespace and name
	After  ResourceCursor
	Limit  int
}

// ResourceCursor is where a page of resources starts.
type ResourceCursor struct {
	Layer      int    `json:"l"`
	APIVersion string `json:"a"`
	Kind       string `json:"k"`
	Namespace  string `json:"n"`
	Name       string `json:"m"`
}

// Resource is one observed resource, without its body.
type Resource struct {
	Layer      int       `json:"layer"`
	APIVersion string    `json:"api_version"`
	Kind       string    `json:"kind"`
	Namespace  string    `json:"namespace,omitempty"`
	Name       string    `json:"name"`
	Version    string    `json:"version"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Facet counts an agent's resources of one kind in one layer.
type Facet struct {
	Layer int    `json:"layer"`
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

// ErrBadCursor means a page cursor is malformed.
var ErrBadCursor = errors.New("malformed page cursor")

// EncodeCursor makes an opaque page cursor.
func EncodeCursor(v any) string {
	b, _ := json.Marshal(v) // plain structs of strings and ints
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads a cursor made by EncodeCursor ("" leaves v unchanged).
func DecodeCursor(s string, v any) error {
	if s == "" {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, v) != nil {
		return ErrBadCursor
	}
	return nil
}

// ClampLimit bounds a page size: 50 by default, at most 500.
func ClampLimit(n int) int {
	switch {
	case n <= 0:
		return 50
	case n > 500:
		return 500
	}
	return n
}
