package cli

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Site relay trust mode per fleet (ADR-0019).

type trustView struct {
	Fleet     string    `json:"fleet"`
	Trust     string    `json:"trust"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	History   []struct {
		At        time.Time `json:"at"`
		Trust     string    `json:"trust"`
		ChangedBy string    `json:"changed_by"`
	} `json:"history,omitempty"`
}

func describeTrust(t string) string {
	if t == "trusted" {
		return "trusted: cluster agent relays vouch for their site's agents"
	}
	return "blind: every agent is authenticated end to end (default)"
}

// relayTrust runs bp relay-trust SUB.
func relayTrust(e env, sub string, rest []string) error {
	switch sub {
	case "list":
		return relayTrustList(e, rest[2:])
	case "get":
		return relayTrustGet(e, rest[2:])
	case "set":
		return relayTrustSet(e, rest[2:])
	}
	return fmt.Errorf("%w: unknown command %q", ErrUsage, strings.TrimSpace("relay-trust "+sub))
}

// relayTrustList: bp relay-trust list [-o json]
func relayTrustList(e env, args []string) error {
	fs := flag.NewFlagSet("relay-trust list", flag.ContinueOnError)
	o := outputFlag(fs)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := checkOutput(*o); err != nil {
		return err
	}
	var resp struct {
		Fleets []trustView `json:"fleets"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/relay-trust", nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp)
	}
	rows := make([][]string, 0, len(resp.Fleets))
	for _, t := range resp.Fleets {
		rows = append(rows, []string{t.Fleet, t.Trust, t.UpdatedBy, e.ago(&t.UpdatedAt)})
	}
	if err := table(e.out, "FLEET\tTRUST\tBY\tCHANGED", rows); err != nil {
		return err
	}
	_, err := fmt.Fprintln(e.out, "Fleets not listed are blind.")
	return err
}

// relayTrustGet: bp relay-trust get FLEET [-o json]
func relayTrustGet(e env, args []string) error {
	fs := flag.NewFlagSet("relay-trust get", flag.ContinueOnError)
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	var t trustView
	if err = e.hub.do(e.ctx, http.MethodGet, "/api/v1/relay-trust/"+url.PathEscape(pos[0]), nil, &t); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, t)
	}
	if _, err = fmt.Fprintf(e.out, "Fleet %s relays: %s\n", t.Fleet, describeTrust(t.Trust)); err != nil {
		return err
	}
	for _, c := range t.History {
		if _, err = fmt.Fprintf(e.out, "  %s  %s by %s\n", c.At.Format(time.RFC3339), c.Trust, c.ChangedBy); err != nil {
			return err
		}
	}
	return nil
}

// relayTrustSet: bp relay-trust set FLEET blind|trusted
func relayTrustSet(e env, args []string) error {
	fs := flag.NewFlagSet("relay-trust set", flag.ContinueOnError)
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	fleet, trust := pos[0], pos[1]
	if trust != "blind" && trust != "trusted" {
		return fmt.Errorf("%w: the mode is blind or trusted, got %q", ErrUsage, trust)
	}
	var t trustView
	if err = e.hub.do(e.ctx, http.MethodPut, "/api/v1/relay-trust/"+url.PathEscape(fleet), map[string]string{"trust": trust}, &t); err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "Fleet %s relays are now %s.\nSites apply it as their relays reconnect.\n", t.Fleet, describeTrust(t.Trust))
	return err
}
