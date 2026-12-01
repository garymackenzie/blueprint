package observe

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Redacted replaces a value that must not leave the cluster (invariant 7).
const Redacted = "[redacted]"

// secretish matches argument text or field names that probably carry a
// credential.
var secretish = regexp.MustCompile(`(?i)(pass(word|wd)?|token|secret|api[-_]?key|access[-_]?key|credential|private[-_]?key|auth|dsn|bearer|jwt|conn(ection)?[-_]?str(ing)?)`)

// urlUserinfo matches the user-info part of a URL ("scheme://user:pw@"), up
// to the last "@" before whitespace, so a password with an unescaped "@" or
// "/" is covered too.
var urlUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s]*@`)

// imageSchemes are URL-like image references whose "name@digest" isn't
// user-info (cri-dockerd image IDs).
var imageSchemes = []string{"docker-pullable://", "docker://"}

// maxAnnotation bounds a reported annotation value: longer ones are often
// copies of the whole object (and of any data in it).
const maxAnnotation = 256

// droppedAnnotations are never reported: they repeat whole specs (with any
// literal values in them) or are noise.
var droppedAnnotations = map[string]bool{
	"kubectl.kubernetes.io/last-applied-configuration": true,
	"objectset.rio.cattle.io/applied":                  true, // k3s/RKE2 copy of the applied object
}

// redactEnv keeps each variable's name and any valueFrom reference, but
// never a literal value.
func redactEnv(env any) any {
	items, ok := env.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		e := map[string]any{"name": m["name"]}
		if _, has := m["value"]; has {
			e["value"] = Redacted
		}
		if vf, has := m["valueFrom"]; has {
			e["valueFrom"] = vf // a reference (Secret/ConfigMap key, field), not a value
		}
		out = append(out, e)
	}
	return out
}

// valueFlag matches a flag name whose value is a credential: its last word
// is password, token, secret, key, dsn and the like. Flags such as
// --anonymous-auth or --authorization-mode=Node merely mention one of those
// words and are kept, so drift checks still see control-plane settings.
var valueFlag = regexp.MustCompile(`(?i)(^|[-_])(pass(word|wd)?|token|secret|(api|access|private)?[-_]?key|dsn|credentials?|jwt|bearer|conn(ection)?[-_]?str(ing)?)$`)

// redactArgs blanks command or argument entries that carry credentials:
// "--password=x" keeps "--password=" so the setting stays visible; a bare
// "--password" blanks the value after it; a free-standing value that looks
// like a credential is blanked.
func redactArgs(args any) any {
	items, ok := args.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(items))
	nextIsValue := false
	for _, it := range items {
		s, isString := it.(string)
		if nextIsValue && isString { // a credential flag's value, even if it starts with "-"
			out = append(out, Redacted)
			nextIsValue = false
			continue
		}
		nextIsValue = false
		if !isString {
			out = append(out, it)
			continue
		}
		name, _, hasValue := strings.Cut(s, "=")
		flag := strings.TrimLeft(name, "-")
		switch {
		case strings.HasPrefix(s, "-") && hasValue:
			if valueFlag.MatchString(flag) {
				out = append(out, name+"="+Redacted)
			} else {
				out = append(out, s)
			}
		case strings.HasPrefix(s, "-"):
			out = append(out, s)
			nextIsValue = valueFlag.MatchString(flag)
		case secretish.MatchString(s):
			out = append(out, Redacted)
		default:
			out = append(out, s)
		}
	}
	return out
}

// redactAnnotation returns what may be reported for an annotation value:
// credential-looking keys and over-long values are replaced; k3s/RKE2 node
// arguments (a JSON array of server flags) are redacted flag by flag, and
// node environment values (a JSON object) are all blanked.
func redactAnnotation(key, value string) string {
	switch {
	case strings.HasSuffix(key, "/node-args"):
		var args []any
		if json.Unmarshal([]byte(value), &args) != nil {
			return Redacted
		}
		out, err := json.Marshal(redactArgs(args))
		if err != nil {
			return Redacted
		}
		return string(out)
	case strings.HasSuffix(key, "/node-env"):
		var env map[string]any
		if json.Unmarshal([]byte(value), &env) != nil {
			return Redacted
		}
		for k := range env {
			env[k] = Redacted
		}
		out, err := json.Marshal(env)
		if err != nil {
			return Redacted
		}
		return string(out)
	case secretish.MatchString(key):
		return Redacted
	case len(value) > maxAnnotation:
		return fmt.Sprintf("[omitted: %d bytes]", len(value))
	}
	return value
}

// sanitize walks a reported value: URL user-info is redacted in every string
// (connection strings, chart repositories), and NUL is replaced in strings
// and keys (the hub stores JSON in Postgres, which refuses it, and one such
// object would otherwise keep the agent's whole state from syncing).
func sanitize(v any) any {
	switch t := v.(type) {
	case string:
		return cleanString(t)
	case map[string]any:
		// Sorted, so if two keys clean to the same one (NUL vs U+FFFD), the
		// same one always wins and the content hash stays stable.
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		for _, k := range keys {
			ck := cleanString(k)
			if _, taken := out[ck]; !taken {
				out[ck] = sanitize(t[k])
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = sanitize(val)
		}
		return out
	}
	return v
}

func cleanString(s string) string {
	if strings.ContainsRune(s, 0) {
		s = strings.ReplaceAll(s, "\x00", "\uFFFD")
	}
	if strings.Contains(s, "://") && !hasImageScheme(s) {
		s = urlUserinfo.ReplaceAllString(s, "${1}"+Redacted+"@")
	}
	return s
}

func hasImageScheme(s string) bool {
	for _, p := range imageSchemes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// isSecretKey reports whether a map key names a literal credential
// (*SecretName and *SecretNamespace are references to Secrets, not values).
func isSecretKey(k string) bool {
	norm := strings.NewReplacer("-", "", "_", "", ".", "", "/", "").Replace(strings.ToLower(k))
	isRef := strings.HasSuffix(norm, "secretname") || strings.HasSuffix(norm, "secretnamespace")
	return (secretish.MatchString(k) || strings.HasSuffix(norm, "userkey")) && !isRef
}

// redactSecretishKeys blanks the values of map entries whose key looks like a
// credential (e.g. StorageClass parameters).
func redactSecretishKeys(m any) any {
	src, ok := m.(map[string]any)
	if !ok {
		return m
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		if isSecretKey(k) {
			out[k] = Redacted
			continue
		}
		out[k] = v
	}
	return out
}

// RedactConfig returns a copy of decoded configuration (YAML or JSON: maps,
// lists, scalars) with credential-looking keys blanked at any depth and
// credentials in URLs removed, for configuration read off a host (the node
// agent's k3s/RKE2 config).
func RedactConfig(v any) any { return RedactConfigWith(v, nil) }

// RedactConfigWith is RedactConfig, but a credential's value is replaced by
// fingerprint(value) when fingerprint is set: a salted hash, so a changed
// secret shows as a changed value without revealing it (ADR-0013).
// Non-string values are fingerprinted as their JSON encoding.
func RedactConfigWith(v any, fingerprint func(string) string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isSecretKey(k) {
				out[k] = redactedValue(val, fingerprint)
				continue
			}
			out[k] = RedactConfigWith(val, fingerprint)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = RedactConfigWith(val, fingerprint)
		}
		return out
	case string:
		return cleanString(t)
	default:
		return v
	}
}

func redactedValue(v any, fingerprint func(string) string) string {
	if fingerprint == nil {
		return Redacted
	}
	s, ok := v.(string)
	if !ok {
		b, err := json.Marshal(v) // map keys sorted: same value, same fingerprint
		if err != nil {
			return Redacted
		}
		s = string(b)
	}
	return fingerprint(s)
}

// RedactKernelArgs redacts a kernel command line's credential-looking
// parameters ("key=value" whose key names a credential, or any value that
// looks like one) and credentials in URLs.
func RedactKernelArgs(cmdline string) string {
	fields := strings.Fields(cmdline)
	nextIsValue := false
	for i, f := range fields {
		if nextIsValue { // the value of a bare credential flag (init arguments after "--")
			fields[i], nextIsValue = Redacted, false
			continue
		}
		key, val, hasValue := strings.Cut(f, "=")
		last := key
		if j := strings.LastIndexAny(key, ".-_"); j >= 0 {
			last = key[j+1:]
		}
		switch {
		case hasValue && (valueFlag.MatchString(last) || secretish.MatchString(key) || secretish.MatchString(val)):
			fields[i] = key + "=" + Redacted
		case !hasValue && strings.HasPrefix(f, "-") && f != "--":
			nextIsValue = valueFlag.MatchString(strings.TrimLeft(f, "-"))
		case !hasValue && secretish.MatchString(f):
			fields[i] = Redacted
		default:
			fields[i] = cleanString(f)
		}
	}
	return strings.Join(fields, " ")
}
