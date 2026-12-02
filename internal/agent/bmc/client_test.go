package bmc

import (
	"errors"
	"net"
	"path/filepath"
	"testing"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
)

// serveOnce answers one connection on a Unix socket with write.
func serveOnce(t *testing.T, write func(net.Conn)) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "bmc.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		write(conn)
		_ = conn.Close()
	}()
	return sock
}

func TestClient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		write   func(net.Conn)
		want    string
		wantErr bool
	}{
		{
			name: "report",
			write: func(c net.Conn) {
				_ = Serve(t.Context(), c, Sources{Root: hostRoot(nil), Getenv: env(nil)})
			},
			want: fwinv.ReasonNoBMC,
		},
		{name: "wrong version", write: func(c net.Conn) { _, _ = c.Write([]byte(`{"version":99}`)) }, wantErr: true},
		{name: "garbage", write: func(c net.Conn) { _, _ = c.Write([]byte(`<`)) }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := Client{Socket: serveOnce(t, tt.write)}.Firmware(t.Context())
			if (err != nil) != tt.wantErr {
				t.Fatalf("Firmware() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && r.Status.Reason != tt.want {
				t.Errorf("reason = %q, want %q", r.Status.Reason, tt.want)
			}
		})
	}
}

func TestClientNoHelper(t *testing.T) {
	t.Parallel()
	_, err := Client{Socket: filepath.Join(t.TempDir(), "absent.sock")}.Firmware(t.Context())
	if !errors.Is(err, ErrNoHelper) {
		t.Fatalf("Firmware() = %v, want ErrNoHelper", err)
	}
	// A path that exists but isn't a socket is an error, not "no helper".
	if _, err := (Client{Socket: t.TempDir()}).Firmware(t.Context()); err == nil || errors.Is(err, ErrNoHelper) {
		t.Errorf("Firmware() on a directory = %v", err)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestServeWriteError(t *testing.T) {
	t.Parallel()
	if err := Serve(t.Context(), failWriter{}, Sources{Root: hostRoot(nil), Getenv: env(nil)}); err == nil {
		t.Error("Serve() = nil, want the write error")
	}
}
