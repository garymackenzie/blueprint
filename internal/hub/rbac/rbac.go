// Package rbac is hub access control (PLAN §5, ADR-0014): the four roles,
// fleet scopes and operator API tokens. It is pure logic; storage and HTTP
// live elsewhere.
package rbac

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Role is what a caller may do. Each role includes the ones below it.
type Role int

// Roles, lowest first.
const (
	// Viewer sees inventory, observed state and history.
	Viewer Role = iota + 1
	// Operator will create change requests and run plans (P3/P4).
	Operator
	// Approver will approve plans (P3/P4).
	Approver
	// Admin manages tokens, registration and access.
	Admin
)

var roleNames = map[Role]string{Viewer: "viewer", Operator: "operator", Approver: "approver", Admin: "admin"}

// ErrUnknownRole means a role name isn't one of the four.
var ErrUnknownRole = errors.New("unknown role (viewer, operator, approver or admin)")

// ParseRole parses a role name.
func ParseRole(s string) (Role, error) {
	for r, n := range roleNames {
		if strings.EqualFold(strings.TrimSpace(s), n) {
			return r, nil
		}
	}
	return 0, fmt.Errorf("%w: %q", ErrUnknownRole, s)
}

// String is the role's name.
func (r Role) String() string {
	if n, ok := roleNames[r]; ok {
		return n
	}
	return "none"
}

// Grant is what a caller holds: a role, within some fleets (none: all).
type Grant struct {
	Role   Role
	Fleets []string
}

// Allows reports whether the grant's role is at least min.
func (g Grant) Allows(min Role) bool { return g.Role >= min }

// AllFleets reports whether the grant covers every fleet.
func (g Grant) AllFleets() bool { return len(g.Fleets) == 0 }

// SeesFleet reports whether the grant covers fleet.
func (g Grant) SeesFleet(fleet string) bool { return g.AllFleets() || slices.Contains(g.Fleets, fleet) }

// Covers reports whether g may hand out other: a role no higher, within its
// own fleets (a fleet-scoped grant can't create an unscoped one).
func (g Grant) Covers(other Grant) bool {
	if other.Role > g.Role {
		return false
	}
	if g.AllFleets() {
		return true
	}
	if other.AllFleets() {
		return false
	}
	for _, f := range other.Fleets {
		if !g.SeesFleet(f) {
			return false
		}
	}
	return true
}

// TokenPrefix marks operator API tokens, for people and secret scanners.
const TokenPrefix = "bpt_"

// Token errors.
var (
	ErrMalformedToken = errors.New("malformed API token")
	// ErrTokenNotFound means no API token has the ID (stores return it).
	ErrTokenNotFound = errors.New("API token not found")
)

var tokenIDRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

// NewToken returns a fresh token to show once, its ID and the SHA-256 of its
// secret, which is all the hub stores.
func NewToken() (token, id string, secretHash []byte, err error) {
	idb, sec := make([]byte, 8), make([]byte, 32)
	if _, err := rand.Read(idb); err != nil {
		return "", "", nil, fmt.Errorf("generating token id: %w", err)
	}
	if _, err := rand.Read(sec); err != nil {
		return "", "", nil, fmt.Errorf("generating token secret: %w", err)
	}
	id = hex.EncodeToString(idb)
	secret := base64.RawURLEncoding.EncodeToString(sec)
	h := sha256.Sum256([]byte(secret))
	return TokenPrefix + id + "." + secret, id, h[:], nil
}

// ParseToken splits a token into its ID and the hash of its secret.
func ParseToken(token string) (id string, secretHash []byte, err error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(token), TokenPrefix)
	if !ok {
		return "", nil, ErrMalformedToken
	}
	id, secret, ok := strings.Cut(rest, ".")
	if !ok || !tokenIDRE.MatchString(id) || len(secret) != 43 {
		return "", nil, ErrMalformedToken
	}
	if _, err := base64.RawURLEncoding.DecodeString(secret); err != nil {
		return "", nil, ErrMalformedToken
	}
	h := sha256.Sum256([]byte(secret))
	return id, h[:], nil
}

// Token is the hub's record of an API token.
type Token struct {
	ID         string
	Name       string
	Grant      Grant
	SecretHash []byte
	CreatedBy  string
	CreatedAt  time.Time
	ExpiresAt  time.Time // zero: never
	LastUsedAt time.Time // zero: never used
	RevokedAt  time.Time // zero: active
}

// Usable reports whether the token may be used at now.
func (t Token) Usable(now time.Time) bool {
	return t.RevokedAt.IsZero() && (t.ExpiresAt.IsZero() || now.Before(t.ExpiresAt))
}

var nameRE = regexp.MustCompile(`^[\pL\pN][\pL\pN ._@-]{0,62}$`)

var fleetRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ErrInvalid means a token request is malformed.
var ErrInvalid = errors.New("invalid token request")

// Validate checks a new token's name and fleets.
func (t Token) Validate() error {
	if !nameRE.MatchString(t.Name) {
		return fmt.Errorf("%w: name must be 1-63 letters, digits, spaces or ._@-", ErrInvalid)
	}
	if roleNames[t.Grant.Role] == "" {
		return fmt.Errorf("%w: %w", ErrInvalid, ErrUnknownRole)
	}
	for _, f := range t.Grant.Fleets {
		if !fleetRE.MatchString(f) {
			return fmt.Errorf("%w: fleet %q is not a DNS label", ErrInvalid, f)
		}
	}
	return nil
}

// ErrSessionNotFound means no live web UI session has the ID.
var ErrSessionNotFound = errors.New("session not found")

// Session is a web UI session: who signed in, with what grant, until when.
type Session struct {
	TokenID   string // the API token used; empty for the development token
	Name      string
	Grant     Grant
	ExpiresAt time.Time
}
