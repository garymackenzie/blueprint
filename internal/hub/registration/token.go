// Package registration holds the hub's machine-registration rules (ADR-0008):
// registration tokens, hardware facts, and how a registering machine is given
// its identity (inventory match, approval queue or lab auto-approval). It is
// pure logic; storage and HTTP live elsewhere.
package registration

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// TokenPrefix marks Blueprint registration tokens so they're recognisable in
// images, logs and secret scanners.
const TokenPrefix = "bpr_"

// Sentinel errors.
var (
	ErrMalformedToken = errors.New("malformed registration token")
	ErrTokenInvalid   = errors.New("registration token not accepted")
)

var tokenIDRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

// NewToken returns a fresh token string to show the admin once, its ID, and the
// SHA-256 hash of its secret, which is all the hub stores.
func NewToken() (token, id string, secretHash []byte, err error) {
	idb := make([]byte, 8)
	sec := make([]byte, 32)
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

// ParseToken splits a token into its ID and secret hash, for lookup and
// comparison. It never returns the secret itself.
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

// Token is the hub's stored record of a registration token.
type Token struct {
	ID         string
	SecretHash []byte
	Fleet      string
	// Site, when set, pins every machine registering with this token to one site.
	Site string
	// SiteGroup is a free-form label restricting which inventory entries may
	// match (empty: any site in the fleet).
	SiteGroup string
	// MaxUses limits registrations; 0 means unlimited (image tokens).
	MaxUses   int
	Uses      int
	ExpiresAt time.Time // zero: never
	RevokedAt time.Time // zero: active
}

// Check verifies a presented secret hash against the stored token at time now.
// Every failure returns ErrTokenInvalid so callers can't tell an attacker which
// check failed.
func (t Token) Check(secretHash []byte, now time.Time) error {
	if err := t.VerifySecret(secretHash); err != nil {
		return err
	}
	switch {
	case !t.RevokedAt.IsZero():
		return fmt.Errorf("%w: revoked", ErrTokenInvalid)
	case !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt):
		return fmt.Errorf("%w: expired", ErrTokenInvalid)
	case t.MaxUses > 0 && t.Uses >= t.MaxUses:
		return fmt.Errorf("%w: use limit reached", ErrTokenInvalid)
	}
	return nil
}

// VerifySecret checks only the secret, in constant time. It is used when a
// machine retries a registration it has already made, which must keep working
// after the token is used up, expires or is revoked.
func (t Token) VerifySecret(secretHash []byte) error {
	if subtle.ConstantTimeCompare(secretHash, t.SecretHash) != 1 {
		return ErrTokenInvalid
	}
	return nil
}
