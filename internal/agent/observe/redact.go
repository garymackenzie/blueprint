package observe

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Redacted replaces a value that must not leave the cluster (invariant 7).
const Redacted = "[redacted]"

// secretish matches argument text or field names that probably carry a
// credential.
var secretish = regexp.MustCompile(`(?i)(pass(word|wd)?|token|secret|api[-_]?key|access[-_]?key|credential|private[-_]?key|auth|dsn|bearer|jwt|conn(ection)?[-_]?str(ing)?)`)

// urlUserinfo matches the user-info part of a URL ("scheme://user:pw@").
var urlUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@\s]+@`)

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

// redactArgs blanks command or argument entries that look like credentials,
// keeping "--flag=" so the setting's presence stays visible. A bare
// credential flag ("--password") also blanks the value that follows it.
func redactArgs(args any) any {
	items, ok := args.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(items))
	nextIsValue := false
	for _, it := range items {
		s, isString := it.(string)
		switch {
		case nextIsValue && isString:
			out = append(out, Redacted)
			nextIsValue = false
			continue
		case !isString || !secretish.MatchString(s):
			out = append(out, it)
			nextIsValue = false
			continue
		}
		if nextIsValue { // a credential flag's value can itself start with "-"
			out = append(out, Redacted)
			nextIsValue = false
			continue
		}
		name, _, hasValue := strings.Cut(s, "=")
		switch {
		case hasValue:
			out = append(out, name+"="+Redacted)
			nextIsValue = false
		case strings.HasPrefix(s, "-"):
			out = append(out, s) // the flag name itself is fine; its value follows
			nextIsValue = true
		default:
			out = append(out, Redacted)
			nextIsValue = false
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
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[cleanString(k)] = sanitize(val)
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
	if strings.Contains(s, "://") {
		s = urlUserinfo.ReplaceAllString(s, "${1}"+Redacted+"@")
	}
	return s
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
		if secretish.MatchString(k) && !strings.Contains(strings.ToLower(k), "secret-name") && !strings.Contains(strings.ToLower(k), "secret-namespace") {
			out[k] = Redacted // a literal value; *-secret-name/-namespace are references
			continue
		}
		out[k] = v
	}
	return out
}
