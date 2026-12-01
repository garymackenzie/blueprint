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
// The prefix and suffix are bounded well above real key lengths, which
// keeps matching cheap on long lines.
const credentialKey = `(?i)(\b[A-Za-z0-9_.-]{0,256}?(?:` +
	`(?:password|passwd|passphrase|pwd|secret|token|api[-_]?key|access[-_]?key|private[-_]?key|credentials?)[A-Za-z0-9_.-]{0,256}?` +
	`|(?:signing|encryption|master)[-_]?key|key[-_]?base|auth(?:orization)?|session[-_]?id|cookie` +
	`)\\?"?\s*[:=]\s*)`

// logPattern replaces matches of re with repl, or with fn's result. It runs
// only on lines containing one of hints (lower-case), which keeps the
// common line, with nothing to redact, cheap on Pi-class agents.
type logPattern struct {
	re    *regexp.Regexp
	repl  string
	fn    func(match string) string
	hints []string
}

// keyHints are substrings every credentialKey match contains.
var keyHints = []string{"pass", "pwd", "secret", "token", "key", "auth", "credential", "session", "cookie"}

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
	{re: regexp.MustCompile(credentialKey + `\\"(?:[^"\\]|\\[^"])*\\"`), repl: "${1}\\\"" + Redacted + "\\\"", hints: keyHints},
	{re: regexp.MustCompile(credentialKey + `"([^"\\]|\\.)*"`), repl: "${1}\"" + Redacted + "\"", hints: keyHints},
	{re: regexp.MustCompile(credentialKey + `'[^']*'`), repl: "${1}'" + Redacted + "'", hints: keyHints},
	{re: regexp.MustCompile(credentialKey + `(?:(?:bearer|basic|token)\s+)?[^\s,;&"'\\][^\s,;&"']*`), repl: "${1}" + Redacted, hints: keyHints},
	// Authorization schemes.
	{re: authScheme, fn: redactAuthScheme, hints: []string{"bearer", "basic"}},
	// URL user-info: scheme://user:password@host, up to the last "@" before
	// whitespace, so a password with "/" or "@" in it is covered (as in the
	// structured redactor).
	{re: urlUserinfo, repl: "${1}" + Redacted + "@", hints: []string{"://"}},
	// JSON Web Tokens.
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`), repl: Redacted, hints: []string{"eyj"}},
	// Well-known token formats: AWS access keys, GitHub, Slack, Blueprint API
	// tokens, and Kubernetes bootstrap tokens.
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), repl: Redacted, hints: []string{"akia", "asia"}},
	{re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`), repl: Redacted, hints: []string{"gh"}},
	{re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), repl: Redacted, hints: []string{"xox"}},
	{re: regexp.MustCompile(`\bbpt_[A-Za-z0-9_-]{16,}`), repl: Redacted, hints: []string{"bpt_"}},
	{re: regexp.MustCompile(`\b[a-z0-9]{6}\.[a-z0-9]{16}\b`), repl: Redacted, hints: []string{"."}},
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
	lower := strings.ToLower(line)
	// The regexes fold case the Unicode way (ſ matches s); strings.ToLower
	// doesn't, so the key-word prefilter only applies to ASCII lines.
	ascii := isASCII(line)
	for _, p := range logPatterns {
		if ascii && !containsAny(lower, p.hints) {
			continue
		}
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

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
