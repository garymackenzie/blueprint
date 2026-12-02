package bmclink

import (
	"errors"
	"net"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func serveOnce(t *testing.T, write func(net.Conn)) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "link.sock")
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
	pi := Sources{Root: fstest.MapFS{}, Getenv: func(string) string { return "" }}
	tests := []struct {
		name    string
		write   func(net.Conn)
		want    string
		wantErr bool
	}{
		{name: "report", write: func(c net.Conn) { _ = Serve(t.Context(), c, pi) }, want: StateNotApplicable},
		{name: "wrong version", write: func(c net.Conn) { _, _ = c.Write([]byte(`{"version":2}`)) }, wantErr: true},
		{name: "garbage", write: func(c net.Conn) { _, _ = c.Write([]byte(`x`)) }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l, err := Client{Socket: serveOnce(t, tt.write)}.Link(t.Context())
			if (err != nil) != tt.wantErr || (err == nil && l.State != tt.want) {
				t.Errorf("Link() = %+v, %v", l, err)
			}
		})
	}
	if _, err := (Client{Socket: filepath.Join(t.TempDir(), "absent")}).Link(t.Context()); !errors.Is(err, ErrNoHelper) {
		t.Errorf("no socket: %v", err)
	}
	if _, err := (Client{Socket: t.TempDir()}).Link(t.Context()); err == nil || errors.Is(err, ErrNoHelper) {
		t.Errorf("not a socket: %v", err)
	}
	if err := Serve(t.Context(), failWriter{}, pi); err == nil {
		t.Error("write error not returned")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }
