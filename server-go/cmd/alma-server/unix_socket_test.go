//go:build unix

package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/sandbox"
)

func shortUnixDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "almau")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestListenLocalUnixSocketCreates0600AndServes(t *testing.T) {
	dir := shortUnixDataDir(t)
	l, sockPath, err := listenLocalUnixSocket(dir)
	if err != nil {
		t.Fatalf("listenLocalUnixSocket: %v", err)
	}
	wantPath := filepath.Join(dir, "alma.sock")
	if sockPath != wantPath {
		t.Fatalf("sockPath = %q, want %q", sockPath, wantPath)
	}
	st, err := os.Stat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSocket == 0 {
		t.Fatalf("mode %v is not a socket", st.Mode())
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket permissions = %o, want 600", perm)
	}

	hs := &http.Server{
		Handler: sandbox.RequireLocalPeerHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "unix-ok")
		})),
		ConnContext: sandbox.ConnContext,
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = hs.Serve(l)
	}()
	t.Cleanup(func() {
		_ = hs.Shutdown(context.Background())
		_ = l.Close()
		<-served
	})

	conn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial unix socket: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "GET /api/settings HTTP/1.1\r\nHost: 127.0.0.1:23011\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != "unix-ok" {
		t.Fatalf("got status %d body %q, want 200 unix-ok", resp.StatusCode, string(b))
	}

	if err := hs.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	<-served
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("socket file still present after close: err=%v", err)
	}
}

func TestListenLocalUnixSocketReplacesStaleSocket(t *testing.T) {
	dir := shortUnixDataDir(t)
	stalePath := filepath.Join(dir, "alma.sock")
	stale, err := net.Listen("unix", stalePath)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Lstat(stalePath); err != nil || st.Mode()&os.ModeSocket == 0 {
		t.Fatalf("stale socket file not present before rebind: st=%v err=%v", st, err)
	}

	l, sockPath, err := listenLocalUnixSocket(dir)
	if err != nil {
		t.Fatalf("listenLocalUnixSocket over stale socket: %v", err)
	}
	defer l.Close()
	if sockPath != stalePath {
		t.Fatalf("sockPath = %q, want %q", sockPath, stalePath)
	}
	c, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("dial rebound socket: %v", err)
	}
	c.Close()
}

func TestListenLocalUnixSocketRefusesNonSocketFile(t *testing.T) {
	dir := shortUnixDataDir(t)
	p := filepath.Join(dir, "alma.sock")
	if err := os.WriteFile(p, []byte("keep-this-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	l, _, err := listenLocalUnixSocket(dir)
	if err == nil {
		if l != nil {
			l.Close()
		}
		t.Fatal("listenLocalUnixSocket must refuse to replace a regular file")
	}
	if l != nil {
		t.Fatal("expected nil listener on error")
	}
	b, rerr := os.ReadFile(p)
	if rerr != nil || string(b) != "keep-this-data" {
		t.Fatalf("regular file altered or deleted: content=%q err=%v", b, rerr)
	}
	if st, serr := os.Stat(p); serr != nil || !st.Mode().IsRegular() {
		t.Fatalf("path no longer a regular file: st=%v err=%v", st, serr)
	}
}

func TestListenLocalUnixSocketRejectsInvalidPaths(t *testing.T) {
	if l, _, err := listenLocalUnixSocket(""); err == nil {
		if l != nil {
			l.Close()
		}
		t.Fatal("empty dataDir must return error")
	}
	longDir := filepath.Join(shortUnixDataDir(t), strings.Repeat("d", 120))
	if l, _, err := listenLocalUnixSocket(longDir); err == nil {
		if l != nil {
			l.Close()
		}
		t.Fatal("socket path >= 100 bytes must return error")
	}
}
