package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Hub reads drift reports through the hub's API, as `bp drift show -o
// json` does. It needs a viewer token.
type Hub struct {
	URL   string // e.g. http://localhost:8080
	Token string
	// Poll is how often Await asks again; default 1s.
	Poll time.Duration
	HTTP *http.Client // default http.DefaultClient
}

// Stored is a target's current report as the API serves it.
type Stored struct {
	Report *Report `json:"report"`
	Status string  `json:"status"`
	Digest string  `json:"digest"`
}

// ErrHTTP is an unexpected answer from the hub or the simulator.
var ErrHTTP = errors.New("unexpected HTTP answer")

func call(ctx context.Context, hc *http.Client, method, u string, header http.Header, out any) (int, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, err
	}
	maps.Copy(req.Header, header)
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%w: %s %s: HTTP %d: %s", ErrHTTP, method, u, resp.StatusCode, bytes.TrimSpace(data))
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.Unmarshal(data, out)
}

func (h *Hub) header() http.Header {
	if h.Token == "" {
		return nil
	}
	return http.Header{"Authorization": {"Bearer " + h.Token}}
}

// simHeader is what the simulator's control endpoints require (Control).
func simHeader() http.Header {
	h := http.Header{}
	h.Set(Header, "1")
	return h
}

func (h *Hub) targetURL(t Target, suffix string) string {
	return strings.TrimRight(h.URL, "/") + "/api/v1/drift/" + url.PathEscape(t.Fleet) + "/sites/" + url.PathEscape(t.Site) +
		suffix + "?cluster=" + url.QueryEscape(t.Cluster)
}

// Report is t's current report; nil, without an error, if it has none yet.
func (h *Hub) Report(ctx context.Context, t Target) (*Stored, error) {
	var st Stored
	code, err := call(ctx, h.HTTP, http.MethodGet, h.targetURL(t, ""), h.header(), &st)
	if code == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.Report == nil {
		return nil, nil
	}
	return &st, nil
}

// History is the digests of t's past reports, newest first.
func (h *Hub) History(ctx context.Context, t Target) ([]string, error) {
	var out struct {
		Entries []struct {
			Digest string `json:"digest"`
		} `json:"entries"`
	}
	if _, err := call(ctx, h.HTTP, http.MethodGet, h.targetURL(t, "/history"), h.header(), &out); err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(out.Entries))
	for _, e := range out.Entries {
		digests = append(digests, e.Digest)
	}
	return digests, nil
}

// Await asks for every target's report until check passes for all of
// them (an empty result), or until within. It returns the reports that
// passed and, by site, the last problems of those that didn't.
func (h *Hub) Await(ctx context.Context, targets []Target, within time.Duration, check func(Target, *Stored) []string) (map[string]*Stored, map[string][]string) {
	poll := h.Poll
	if poll <= 0 {
		poll = time.Second
	}
	passed, problems := map[string]*Stored{}, map[string][]string{}
	for deadline := time.Now().Add(within); ; {
		for _, t := range targets {
			if passed[t.Site] != nil {
				continue
			}
			st, err := h.Report(ctx, t)
			switch {
			case err != nil:
				problems[t.Site] = []string{err.Error()}
			case st == nil:
				problems[t.Site] = []string{"no report yet"}
			default:
				if p := check(t, st); len(p) > 0 {
					problems[t.Site] = p
				} else {
					passed[t.Site] = st
					delete(problems, t.Site)
				}
			}
		}
		if len(problems) == 0 || !time.Now().Add(poll).Before(deadline) || ctx.Err() != nil {
			return passed, problems
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
}

// Sim is a client of a running simulator's control endpoints (bp-sim
// --scenarios).
type Sim struct {
	URL  string // e.g. http://localhost:9091
	HTTP *http.Client
}

// List is the simulator's catalogue, sites and injections.
func (s *Sim) List(ctx context.Context) (*Listing, error) {
	var l Listing
	if _, err := call(ctx, s.HTTP, http.MethodGet, strings.TrimRight(s.URL, "/")+"/scenarios", simHeader(), &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// Inject injects scenario id on a simulated site.
func (s *Sim) Inject(ctx context.Context, id, site string) error {
	return s.change(ctx, id, site, "inject")
}

// Revert takes scenario id back off a simulated site.
func (s *Sim) Revert(ctx context.Context, id, site string) error {
	return s.change(ctx, id, site, "revert")
}

func (s *Sim) change(ctx context.Context, id, site, verb string) error {
	u := strings.TrimRight(s.URL, "/") + "/scenarios/" + url.PathEscape(id) + "/" + verb + "?site=" + url.QueryEscape(site)
	_, err := call(ctx, s.HTTP, http.MethodPost, u, simHeader(), nil)
	return err
}
