// Package gitsync syncs a fleet's desired-state revisions with a Git
// branch, opt-in per fleet (issue #30, ADR-0023): export writes each new
// revision as a commit, import turns each new branch tip into a revision
// through the same validation as `bp desired push`, and a two-way conflict
// stops both until an admin picks a side. Repository content is untrusted
// input; credentials are read from files and never logged.
package gitsync

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// Directions.
const (
	Export = "export"
	Import = "import"
	Both   = "both"
)

// Person is a Git identity.
type Person struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
}

// FleetConfig is one fleet's Git sync.
type FleetConfig struct {
	Fleet string `yaml:"fleet"`
	// URL is the repository: https:// (or http:// for a lab), with no
	// credentials in it.
	URL    string `yaml:"url"`
	Branch string `yaml:"branch"`
	// Path is where the fleet's files live in the repository ("" for the
	// root).
	Path      string `yaml:"path"`
	Direction string `yaml:"direction"`
	// Username goes with the token (default "git"; GitHub accepts any).
	Username string `yaml:"username"`
	// TokenFile holds the access token, read at each connection.
	TokenFile string        `yaml:"tokenFile"`
	Interval  time.Duration `yaml:"interval"`
	// WebhookSecretFile enables the webhook that wakes the sync early.
	WebhookSecretFile string `yaml:"webhookSecretFile"`
	// Committer is the hub's identity on exported commits.
	Committer Person `yaml:"committer"`
	// SigningKeyFile is an armored OpenPGP private key that signs
	// exported commits (optional).
	SigningKeyFile string `yaml:"signingKeyFile"`
}

// Exports and Imports say which way the fleet syncs.
func (f FleetConfig) Exports() bool { return f.Direction == Export || f.Direction == Both }

// Imports says whether the fleet imports from Git.
func (f FleetConfig) Imports() bool { return f.Direction == Import || f.Direction == Both }

// Config is the Git sync configuration (BP_DESIRED_GIT).
type Config struct {
	Fleets []FleetConfig `yaml:"fleets"`
}

// ErrConfig means the Git sync configuration is invalid.
var ErrConfig = errors.New("invalid desired-state Git configuration")

var (
	fleetRE  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	branchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	prefixRE = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
)

// MinInterval bounds how often a fleet is polled.
const MinInterval = 10 * time.Second

// LoadConfig reads and checks the configuration file.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the operator names the file
	if err != nil {
		return Config{}, fmt.Errorf("reading %s: %w", path, err)
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err = dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%w: %s: %w", ErrConfig, path, err)
	}
	if err = c.Check(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Check validates the configuration and fills in defaults.
func (c *Config) Check() error {
	seen := map[string]bool{}
	var errs []error
	for i := range c.Fleets {
		f := &c.Fleets[i]
		if err := f.check(); err != nil {
			errs = append(errs, fmt.Errorf("fleet %d (%q): %w", i+1, f.Fleet, err))
		}
		if seen[f.Fleet] {
			errs = append(errs, fmt.Errorf("fleet %q is configured twice", f.Fleet))
		}
		seen[f.Fleet] = true
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrConfig, errors.Join(errs...))
	}
	return nil
}

func (f *FleetConfig) check() error {
	if !fleetRE.MatchString(f.Fleet) {
		return errors.New("fleet must be a DNS label")
	}
	u, err := url.Parse(f.URL)
	switch {
	case err != nil || u.Host == "":
		return errors.New("url must be an https:// URL")
	case u.Scheme != "https" && u.Scheme != "http":
		return errors.New("url must be https:// (or http:// in a lab)")
	case u.User != nil:
		// Credentials in a URL end up in logs and errors: use tokenFile.
		return errors.New("url must not contain credentials; use tokenFile")
	case u.RawQuery != "" || u.Fragment != "":
		return errors.New("url must not have a query or fragment")
	}
	if f.Branch == "" {
		f.Branch = "main"
	}
	if !branchRE.MatchString(f.Branch) || strings.Contains(f.Branch, "..") || strings.HasSuffix(f.Branch, ".lock") || strings.HasSuffix(f.Branch, "/") {
		return errors.New("branch is not a valid branch name")
	}
	f.Path = strings.Trim(f.Path, "/")
	if f.Path != "" && !prefixRE.MatchString(f.Path) {
		return errors.New("path must be a relative path of plain, non-hidden segments")
	}
	switch f.Direction {
	case Export:
	case Import, Both:
		return errors.New("import from Git is not available in this version: use direction: export")
	default:
		return errors.New("direction must be export, import or both")
	}
	if f.Username == "" {
		f.Username = "git"
	}
	if f.Interval == 0 {
		f.Interval = time.Minute
	}
	if f.Interval < MinInterval {
		return fmt.Errorf("interval must be at least %s", MinInterval)
	}
	if f.Committer.Name == "" {
		f.Committer.Name = "Blueprint"
	}
	if f.Committer.Email == "" {
		f.Committer.Email = "blueprint@localhost"
	}
	return nil
}

// readSecret reads a secret file, trimmed. An empty name is no secret.
func readSecret(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	data, err := os.ReadFile(name) //nolint:gosec // the operator names the file
	if err != nil {
		// The error names the file, never its content.
		return "", fmt.Errorf("reading secret file %s: %w", name, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// limits bounds what is read from a repository: the store's own limits.
var limits = desiredstore.DefaultLimits
