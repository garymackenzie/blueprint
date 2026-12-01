package observe

import (
	"regexp"
	"strings"
)

// Log and event text is free-form: it is redacted by pattern, line by line,
// before it leaves the agent (invariant 7). Patterns catch the common shapes
// of credentials; a secret in an unusual shape can still slip through, which
// is why a site can switch get_logs off (ADR-0016).

// credentialKey matches a credential-like key and its separator (key=,
// key:, "key":, \"key\": in escaped JSON, key = ), captured as group 1 and
// kept. The credential word may sit anywhere in the key, so camelCase,
// prefixed and suffixed keys count too: accessToken, clientSecret,
// dbPassword, x-api-key, SECRET_KEY, MINIO_SECRET_KEY, secret_key_base.
const credentialKey = `(?i)(\b[A-Za-z0-9_.-]*?(?:` +
	`(?:password|passwd|passphrase|pwd|secret|token|api[-_]?key|access[-_]?key|private[-_]?key|credentials?)[A-Za-z0-9_.-]*?` +
	`|(?:signing|encryption|master)[-_]?key|key[-_]?base|auth(?:orization)?|session[-_]?id|cookie` +
	`)\\?"?\s*[:=]\s*)`

// logPattern replaces matches of re with repl, or with fn's result.
type logPattern struct {
	re   *regexp.Regexp
	repl string
	fn   func(match string) string
}

// authScheme matches "Bearer <value>" or "Basic <value>" outside a key=value.
var authScheme = regexp.MustCompile(`(?i)\b(bearer|basic)\s+([A-Za-z0-9\-._~+/]{8,}=*)`)

// redactAuthScheme redacts a bearer token, and a Basic value only if it
// looks like a credential (a digit or "=" in it, or long), so "basic
// authentication" stays readable.
func redactAuthScheme(m string) string {
	sub := authScheme.FindStringSubmatch(m)
	if !strings.EqualFold(sub[1], "bearer") && !strings.ContainsAny(sub[2], "0123456789=") && len(sub[2]) < 24 {
		return m
	}
	return sub[1] + " " + Redacted
}

// logPatterns replace a credential with Redacted, keeping what names it.
var logPatterns = []logPattern{
	// key=value for credential-like keys. Quoted values keep their quotes,
	// so JSON logs stay JSON.
	// Escaped JSON inside a string: \"key\":\"value\".
	{re: regexp.MustCompile(credentialKey + `\\"(?:[^"\\]|\\[^"])*\\"`), repl: "${1}\\\"" + Redacted + "\\\""},
	{re: regexp.MustCompile(credentialKey + `"([^"\\]|\\.)*"`), repl: "${1}\"" + Redacted + "\""},
	{re: regexp.MustCompile(credentialKey + `'[^']*'`), repl: "${1}'" + Redacted + "'"},
	{re: regexp.MustCompile(credentialKey + `(?:(?:bearer|basic|token)\s+)?[^\s,;&"'\\][^\s,;&"']*`), repl: "${1}" + Redacted},
	// Authorization schemes.
	{re: authScheme, fn: redactAuthScheme},
	// URL user-info: scheme://user:password@host, up to the last "@" before
	// whitespace, so a password with "/" or "@" in it is covered (as in the
	// structured redactor).
	{re: urlUserinfo, repl: "${1}" + Redacted + "@"},
	// JSON Web Tokens.
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`), repl: Redacted},
	// Well-known token formats: AWS access keys, GitHub, Slack, Blueprint API
	// tokens, and Kubernetes bootstrap tokens.
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), repl: Redacted},
	{re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`), repl: Redacted},
	{re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), repl: Redacted},
	{re: regexp.MustCompile(`\bbpt_[A-Za-z0-9_-]{16,}`), repl: Redacted},
	{re: regexp.MustCompile(`\b[a-z0-9]{6}\.[a-z0-9]{16}\b`), repl: Redacted},
}

// privateKeyBegin matches the start of a PEM or PGP private key block.
var privateKeyBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`)

// LogRedactor redacts log lines in order. It is stateful: a PEM private key
// spans lines, and everything from its BEGIN line to its END line is
// replaced. Not safe for concurrent use; use one per stream.
type LogRedactor struct {
	inKey bool
	// Count is how many lines were changed.
	Count int
}

// Line returns line with credentials replaced by Redacted.
func (r *LogRedactor) Line(line string) string {
	if r.inKey {
		if strings.Contains(line, "-----END") {
			r.inKey = false
		}
		r.Count++
		return Redacted
	}
	if loc := privateKeyBegin.FindStringIndex(line); loc != nil {
		r.inKey = !strings.Contains(line[loc[1]:], "-----END")
		r.Count++
		return line[:loc[0]] + Redacted
	}
	out := line
	for _, p := range logPatterns {
		if p.fn != nil {
			out = p.re.ReplaceAllStringFunc(out, p.fn)
		} else {
			out = p.re.ReplaceAllString(out, p.repl)
		}
	}
	if out != line {
		r.Count++
	}
	return out
}

// RedactText redacts a multi-line text (an event message, say).
func RedactText(s string) string {
	var r LogRedactor
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = r.Line(l)
	}
	return strings.Join(lines, "\n")
}
