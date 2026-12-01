package cli

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type apiToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Fleets     []string   `json:"fleets"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	Token      string     `json:"token"`
}

func fleetsText(f []string) string {
	if len(f) == 0 {
		return "all"
	}
	return strings.Join(f, ",")
}

func timeText(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

// apiTokenCreate: bp api-token create --name N --role R [--fleet F,G] [--expires-in D]
func apiTokenCreate(e env, args []string) error {
	fs := flag.NewFlagSet("api-token create", flag.ContinueOnError)
	name := fs.String("name", "", "")
	role := fs.String("role", "viewer", "")
	fleets := fs.String("fleet", "", "")
	expires := fs.String("expires-in", "", "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("%w: --name is required", ErrUsage)
	}
	var fl []string
	for _, f := range strings.Split(*fleets, ",") {
		if f = strings.TrimSpace(f); f != "" {
			fl = append(fl, f)
		}
	}
	var t apiToken
	if err := e.hub.do(e.ctx, http.MethodPost, "/api/v1/api-tokens", map[string]any{
		"name": *name, "role": *role, "fleets": fl, "expires_in": *expires,
	}, &t); err != nil {
		return err
	}
	expiry := "never"
	if t.ExpiresAt != nil {
		expiry = t.ExpiresAt.Format(time.RFC3339)
	}
	_, err := fmt.Fprintf(e.out, `API token %s for %q: %s, fleets: %s (expires: %s)

Shown once. Treat it like a password.

  %s

Use it with: bp login --hub %s   (or BP_API_TOKEN, or the web UI)
Revoke with: bp api-token revoke %s
`, t.ID, t.Name, t.Role, fleetsText(t.Fleets), expiry, t.Token, e.hub.base, t.ID)
	return err
}

func apiTokenList(e env, args []string) error {
	fs := flag.NewFlagSet("api-token list", flag.ContinueOnError)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	var resp struct{ Tokens []apiToken }
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/api-tokens", nil, &resp); err != nil {
		return err
	}
	rows := make([][]string, 0, len(resp.Tokens))
	for _, t := range resp.Tokens {
		state := "active"
		switch {
		case t.RevokedAt != nil:
			state = "revoked"
		case t.ExpiresAt != nil && t.ExpiresAt.Before(e.now()):
			state = "expired"
		}
		rows = append(rows, []string{t.ID, t.Name, t.Role, fleetsText(t.Fleets), state, timeText(t.LastUsedAt), timeText(t.ExpiresAt), t.CreatedBy})
	}
	return table(e.out, "ID\tNAME\tROLE\tFLEETS\tSTATE\tLAST USED\tEXPIRES\tCREATED BY", rows)
}

func apiTokenRevoke(e env, args []string) error {
	fs := flag.NewFlagSet("api-token revoke", flag.ContinueOnError)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = e.hub.do(e.ctx, http.MethodDelete, "/api/v1/api-tokens/"+url.PathEscape(pos[0]), nil, nil); err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "API token %s revoked\n", pos[0])
	return err
}

func whoami(e env, args []string) error {
	fs := flag.NewFlagSet("whoami", flag.ContinueOnError)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	var who struct {
		Name   string   `json:"name"`
		Role   string   `json:"role"`
		Fleets []string `json:"fleets"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/whoami", nil, &who); err != nil {
		return err
	}
	_, err := fmt.Fprintf(e.out, "%s (%s, fleets: %s) on %s\n", who.Name, who.Role, fleetsText(who.Fleets), e.hub.base)
	return err
}
