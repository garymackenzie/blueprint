package version

import (
	"runtime"
	"strings"
	"testing"
)

func TestGet(t *testing.T) {
	t.Parallel()

	got := Get()
	if got.Go != runtime.Version() || got.OS != runtime.GOOS || got.Arch != runtime.GOARCH {
		t.Fatalf("runtime fields not populated: %+v", got)
	}
	if got.Version == "" || got.Commit == "" || got.Date == "" {
		t.Fatalf("build fields must have defaults: %+v", got)
	}
}

func TestInfoString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info Info
		want []string
	}{
		{
			name: "all fields present",
			info: Info{Version: "v1.2.3", Commit: "abc123", Date: "2026-11-27", Go: "go1.24", OS: "linux", Arch: "arm64"},
			want: []string{"v1.2.3", "abc123", "2026-11-27", "go1.24", "linux/arm64"},
		},
		{
			name: "defaults",
			info: Info{Version: "dev", Commit: "none", Date: "unknown", Go: "go1.24", OS: "linux", Arch: "amd64"},
			want: []string{"dev", "none", "unknown", "linux/amd64"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := tt.info.String()
			for _, w := range tt.want {
				if !strings.Contains(s, w) {
					t.Errorf("String() = %q, missing %q", s, w)
				}
			}
		})
	}
}
