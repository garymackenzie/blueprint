package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
)

func TestClusterLogs(t *testing.T) {
	t.Parallel()
	queries := make(chan url.Values, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/namespaces/shop/pods/web-1/log":
			_, _ = io.WriteString(w, "line one\nline two\n")
		case "/api/v1/namespaces/shop/pods/leaky/log":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"kind":"Status","message":"pull from https://bot:s3cr3t@registry.example/app failed"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"kind":"Status","message":"a container name must be specified for pod multi"}`)
		}
	}))
	defer srv.Close()
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := clusterLogs{base: base, client: srv.Client()}

	tests := []struct {
		name      string
		pod       string
		opts      tools.LogOptions
		wantQuery url.Values
		wantBody  string
		wantErr   string
		notInErr  string
	}{
		{
			name: "options", pod: "web-1", opts: tools.LogOptions{Container: "app", TailLines: 200, Previous: true},
			wantQuery: url.Values{"container": {"app"}, "tailLines": {"200"}, "previous": {"true"}}, wantBody: "line one\nline two\n",
		},
		{name: "no options", pod: "web-1", wantQuery: url.Values{}, wantBody: "line one\nline two\n"},
		{name: "API error message", pod: "multi", wantQuery: url.Values{}, wantErr: "a container name must be specified"},
		{name: "API error is redacted", pod: "leaky", wantQuery: url.Values{}, wantErr: observe.Redacted, notInErr: "s3cr3t"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body, callErr := c.PodLogs(context.Background(), "shop", tc.pod, tc.opts)
			if q := <-queries; q.Encode() != tc.wantQuery.Encode() {
				t.Errorf("query = %v, want %v", q, tc.wantQuery)
			}
			if tc.wantErr != "" {
				if callErr == nil || !strings.Contains(callErr.Error(), tc.wantErr) || (tc.notInErr != "" && strings.Contains(callErr.Error(), tc.notInErr)) {
					t.Fatalf("error = %v", callErr)
				}
				return
			}
			if callErr != nil {
				t.Fatal(callErr)
			}
			data, readErr := io.ReadAll(body)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if closeErr := body.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if string(data) != tc.wantBody {
				t.Fatalf("body = %q", data)
			}
		})
	}

	if statusMessage([]byte(" plain text ")) != "plain text" {
		t.Fatal("non-Status body not passed through")
	}
	bad := clusterLogs{base: &url.URL{Scheme: "http", Host: "127.0.0.1:1"}, client: srv.Client()}
	if _, err = bad.PodLogs(context.Background(), "shop", "web-1", tools.LogOptions{}); err == nil {
		t.Fatal("unreachable API server: no error")
	}
}
