package observe

import (
	"regexp"
	"strings"
)

// Redacted replaces a value that must not leave the cluster (invariant 7).
const Redacted = "[redacted]"

// secretish matches argument text that probably carries a credential.
var secretish = regexp.MustCompile(`(?i)(pass(word|wd)?|token|secret|api[-_]?key|credential|private[-_]?key)`)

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
		case nextIsValue && isString && !strings.HasPrefix(s, "-"):
			out = append(out, Redacted)
			nextIsValue = false
			continue
		case !isString || !secretish.MatchString(s):
			out = append(out, it)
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
