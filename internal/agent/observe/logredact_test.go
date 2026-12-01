package observe

import (
	"strings"
	"testing"
)

func TestLogRedactorLines(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"connecting with password=hunter2 to db", "connecting with password=" + Redacted + " to db"},
		{`{"level":"info","token":"abc.def","user":"ana"}`, `{"level":"info","token":"` + Redacted + `","user":"ana"}`},
		{"DB_PASSWORD: s3cr3t!", "DB_PASSWORD: " + Redacted},
		{"api_key = 'k-123'", "api_key = '" + Redacted + "'"},
		{`{"password":"a\"b","ok":true}`, `{"password":"` + Redacted + `","ok":true}`},
		{"client_secret=xyz&scope=read", "client_secret=" + Redacted + "&scope=read"},
		{"Authorization: Bearer abcdefghijklmnop", "Authorization: " + Redacted},
		{"sending header bearer abcdefghijklmnop.qrs", "sending header bearer " + Redacted},
		{"dial postgres://app:pa55@db:5432/x", "dial postgres://" + Redacted + "@db:5432/x"},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.c2lnbmF0dXJl ok", "jwt " + Redacted + " ok"},
		{"aws AKIAIOSFODNN7EXAMPLE used", "aws " + Redacted + " used"},
		{"gh token ghp_abcdefghijklmnopqrstuvwxyz0123456789", "gh token " + Redacted},
		{"slack xoxb-1234567890-abcdefghij", "slack " + Redacted},
		{"hub token bpt_0123456789abcdef0123", "hub token " + Redacted},
		{"join with abcdef.0123456789abcdef", "join with " + Redacted},
		// camelCase and prefixed keys.
		{`{"accessToken":"abc","clientSecret":"s3"}`, `{"accessToken":"` + Redacted + `","clientSecret":"` + Redacted + `"}`},
		{"dbPassword=x refreshToken=y x-api-key: z", "dbPassword=" + Redacted + " refreshToken=" + Redacted + " x-api-key: " + Redacted},
		{"Authorization: Basic dXNlcjpwYXNzd29yZA==", "Authorization: " + Redacted},
		// Suffixed keys.
		{"SECRET_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "SECRET_KEY=" + Redacted},
		{"secret_key: abc", "secret_key: " + Redacted},
		{`{"secretKey":"wJalr"}`, `{"secretKey":"` + Redacted + `"}`},
		{"MINIO_SECRET_KEY=x SESSION_SECRET_KEY_BASE=y signing_key=z", "MINIO_SECRET_KEY=" + Redacted + " SESSION_SECRET_KEY_BASE=" + Redacted + " signing_key=" + Redacted},
		{"aws_secret_access_key = abc", "aws_secret_access_key = " + Redacted},
		// Escaped JSON inside a string.
		{`msg="{\"password\":\"hunter2\"}"`, `msg="{\"password\":\"` + Redacted + `\"}"`},
		{`denied: {\"username\":\"svc\",\"password\":\"P@ss\\w0rd\"}`, `denied: {\"username\":\"svc\",\"password\":\"` + Redacted + `\"}`},
		// URL passwords with "/" or "@".
		{"dial postgres://u:p/ss@h/db", "dial postgres://" + Redacted + "@h/db"},
		{"dial postgres://u:p@ss@h", "dial postgres://" + Redacted + "@h"},
		// Long keys, and Unicode case folding (ſ is s).
		{"SPRING_DATASOURCE_HIKARI_DATA_SOURCE_PROPERTIES_CONNECTION_POOL_PRIMARY_PASSWORD=s3cr3t", "SPRING_DATASOURCE_HIKARI_DATA_SOURCE_PROPERTIES_CONNECTION_POOL_PRIMARY_PASSWORD=" + Redacted},
		{"paſſword=hunter2", "paſſword=" + Redacted},
		// Ordinary lines are untouched.
		{"basic authentication enabled", "basic authentication enabled"},
		{"token verification failed for user", "token verification failed for user"},
		{"Using basic configuration", "Using basic configuration"},
		{"pass: 3 of 5", "pass: 3 of 5"},
		{"author: bob", "author: bob"},
		{"GET /healthz 200 3ms", "GET /healthz 200 3ms"},
		{"tokens processed: 42", "tokens processed: 42"},
		{"pod web-7d4f9 started on node-1", "pod web-7d4f9 started on node-1"},
	}
	for _, tc := range tests {
		var r LogRedactor
		got := r.Line(tc.in)
		if got != tc.want {
			t.Errorf("Line(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
		changed := 0
		if tc.in != tc.want {
			changed = 1
		}
		if r.Count != changed {
			t.Errorf("Line(%q): Count = %d, want %d", tc.in, r.Count, changed)
		}
	}
}

func TestLogRedactorPrivateKeyBlock(t *testing.T) {
	t.Parallel()
	in := []string{
		"loading key",
		"-----BEGIN RSA PRIVATE KEY-----",
		"MIIEowIBAAKCAQEA1234",
		"abcd",
		"-----END RSA PRIVATE KEY-----",
		"done",
		"inline: -----BEGIN PRIVATE KEY----- MIIB -----END PRIVATE KEY-----",
		"after",
		"-----BEGIN PGP PRIVATE KEY BLOCK-----",
		"lQOYBGX",
		"-----END PGP PRIVATE KEY BLOCK-----",
		"-----BEGIN PUBLIC KEY-----",
	}
	want := []string{"loading key", Redacted, Redacted, Redacted, Redacted, "done", "inline: " + Redacted, "after", Redacted, Redacted, Redacted, "-----BEGIN PUBLIC KEY-----"}
	var r LogRedactor
	for i, l := range in {
		if got := r.Line(l); got != want[i] {
			t.Errorf("line %d: got %q, want %q", i, got, want[i])
		}
	}
	if r.Count != 8 {
		t.Errorf("Count = %d, want 8", r.Count)
	}
}

func TestRedactText(t *testing.T) {
	t.Parallel()
	got := RedactText("Failed to pull: password=x\nretrying")
	if got != "Failed to pull: password="+Redacted+"\nretrying" || strings.Contains(got, "=x") {
		t.Fatalf("RedactText = %q", got)
	}
}
