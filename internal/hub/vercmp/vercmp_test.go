package vercmp

import "testing"

func TestRPM(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b string
		want int
	}{
		{"6.4.0", "6.4.0", 0},
		{"6.4.0-150600.23.25-default", "6.4.0-150600.23.25", 1},
		{"6.4.0-150600.23.9", "6.4.0-150600.23.25", -1},
		{"6.12.0", "6.4.0", 1},
		{"1.0a", "1.0b", -1},
		{"1.0", "1.0a", -1},
		{"1.0.1", "1.0a", 1}, // a number is newer than letters
		{"v1.33.4+k3s1", "v1.33.10+k3s1", -1},
		{"1.0", "1.0.0", -1},
		{"007", "7", 0},
		{"", "1", -1},
		{"99999999999999999999999", "99999999999999999999998", 1}, // beyond 64 bits
		{"1:1.0", "2.0", 1},                                       // an epoch beats any version
		{"0:2.0", "2.0", 0},                                       // none is 0
		{"2:1.0-1", "10:0.1-1", -1},                               // epochs are numbers
		{"9.6p1-150600.1.x86_64", "9.6p1", 1},
		{"x:1.0", "x:1.0", 0}, // not an epoch: compared as text
	}
	for _, tt := range tests {
		if got := RPM(tt.a, tt.b); got != tt.want {
			t.Errorf("RPM(%q, %q) = %d; want %d", tt.a, tt.b, got, tt.want)
		}
		if got := RPM(tt.b, tt.a); got != -tt.want {
			t.Errorf("RPM(%q, %q) = %d; want %d", tt.b, tt.a, got, -tt.want)
		}
	}
}

func TestSemver(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"1.2.3", "1.2.3", 0, true},
		{"v1.2.3", "1.2.3", 0, true},
		{"1.10.0", "1.9.9", 1, true},
		{"1.2", "1.2.0", 0, true},
		{"2", "1.99.99", 1, true},
		{"1.0.0-alpha", "1.0.0", -1, true},
		// semver.org §11's example order.
		{"1.0.0-alpha", "1.0.0-alpha.1", -1, true},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1, true},
		{"1.0.0-alpha.beta", "1.0.0-beta", -1, true},
		{"1.0.0-beta.2", "1.0.0-beta.11", -1, true},
		{"1.0.0-beta.11", "1.0.0-rc.1", -1, true},
		{"1.0.0+build.2", "1.0.0+build.1", 0, true}, // build metadata ignored
		{"1.0.0-x-y", "1.0.0-x", 1, true},
		{"1.2.3.4", "1.2.3", 0, false},
		{"1.x", "1.0", 0, false},
		{"1.0.0-", "1.0.0", 0, false},
		{"1.0.0-a..b", "1.0.0", 0, false},
		{"1.0.0-a_b", "1.0.0", 0, false},
		{"", "1.0", 0, false},
	}
	for _, tt := range tests {
		got, ok := Semver(tt.a, tt.b)
		if got != tt.want || ok != tt.ok {
			t.Errorf("Semver(%q, %q) = %d, %v; want %d, %v", tt.a, tt.b, got, ok, tt.want, tt.ok)
		}
		if got, _ := Semver(tt.b, tt.a); tt.ok && got != -tt.want {
			t.Errorf("Semver(%q, %q) = %d; want %d", tt.b, tt.a, got, -tt.want)
		}
	}
}

func TestKubernetes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v1.31.4+rke2r1", "v1.31.4+rke2r1", 0, true},
		{"v1.31.4+k3s1", "v1.31.4+k3s2", -1, true},
		{"v1.31.10+k3s1", "v1.31.4+k3s9", 1, true},
		{"v1.31.4", "v1.31.4+k3s1", -1, true},
		{"1.31.4", "v1.31.4", 0, true},
		{"v1.32.0-rc.1+k3s1", "v1.32.0+k3s1", -1, true},
		{"v1.31", "v1.31.0", 0, true},
		{"k3s1", "v1.31.0", 0, false},
	}
	for _, tt := range tests {
		got, ok := Kubernetes(tt.a, tt.b)
		if got != tt.want || ok != tt.ok {
			t.Errorf("Kubernetes(%q, %q) = %d, %v; want %d, %v", tt.a, tt.b, got, ok, tt.want, tt.ok)
		}
		if got, _ := Kubernetes(tt.b, tt.a); tt.ok && got != -tt.want {
			t.Errorf("Kubernetes(%q, %q) = %d; want %d", tt.b, tt.a, got, -tt.want)
		}
	}
}
