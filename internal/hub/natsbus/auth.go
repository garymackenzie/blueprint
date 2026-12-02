package natsbus

import (
	"errors"
	"fmt"

	"github.com/nats-io/nats.go"
)

// InboxPrefix is where the hub receives replies to its own requests
// (JetStream API calls and acknowledgements). A prefix of its own lets the
// NATS permissions give the hub its replies and no one else's (ADR-0018).
const InboxPrefix = "_INBOX_bphub"

// AuthConfig holds the files the hub uses to authenticate to NATS and verify
// its server (ADR-0018). Every field is optional; the files are read when
// the connection is made, and the CA and client certificate again on every
// reconnect, so rotated certificates are picked up.
type AuthConfig struct {
	// Creds is a JWT credentials file; NKey an nkey seed file. At most one.
	Creds, NKey string
	// CA verifies the server's certificate (a custom CA).
	CA string
	// Cert and Key are a client certificate for mutual TLS: both or neither.
	Cert, Key string
}

// Auth authenticates the hub to NATS and verifies the server with a.
func Auth(a AuthConfig) Option { return func(o *options) { o.auth = a } }

// natsOptions are the connection options for a, after the hub's defaults.
func (a AuthConfig) natsOptions() ([]nats.Option, error) {
	if a.Creds != "" && a.NKey != "" {
		return nil, errors.New("NATS: use a creds file or an nkey seed, not both")
	}
	if (a.Cert == "") != (a.Key == "") {
		return nil, errors.New("NATS: client certificate and key go together")
	}
	opts := []nats.Option{
		nats.CustomInboxPrefix(InboxPrefix),
		// Credentials can be refused for a moment while they rotate: keep
		// reconnecting rather than give up after two refusals.
		nats.IgnoreAuthErrorAbort(),
	}
	switch {
	case a.Creds != "":
		opts = append(opts, nats.UserCredentials(a.Creds))
	case a.NKey != "":
		opt, err := nats.NkeyOptionFromSeed(a.NKey)
		if err != nil {
			return nil, fmt.Errorf("reading the NATS nkey seed: %w", err)
		}
		opts = append(opts, opt)
	}
	if a.CA != "" {
		opts = append(opts, nats.RootCAs(a.CA))
	}
	if a.Cert != "" {
		opts = append(opts, nats.ClientCert(a.Cert, a.Key))
	}
	return opts, nil
}
