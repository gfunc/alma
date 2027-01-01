//go:build linux

package sandbox_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/sandbox"
)

func TestUnixPeerHelperProcess(t *testing.T) {
	if os.Getenv("ALMA_UNIX_PEER_HELPER") != "1" {
		return
	}
	if os.Getenv("ALMA_UNIX_PEER_DUMPABLE0") == "1" {
		if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0, 0, 0, 0); errno != 0 {
			fmt.Fprintf(os.Stdout, "ERR=prctl %v\n", errno)
			os.Exit(2)
		}
	}
	network := os.Getenv("ALMA_UNIX_PEER_NETWORK")
	addr := os.Getenv("ALMA_UNIX_PEER_ADDR")
	conn, err := net.DialTimeout(network, addr, 5*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stdout, "ERR=dial %v\n", err)
		os.Exit(3)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "GET /api/settings HTTP/1.1\r\nHost: 127.0.0.1:23011\r\nConnection: close\r\n\r\n"); err != nil {
		fmt.Fprintf(os.Stdout, "ERR=write %v\n", err)
		os.Exit(4)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		fmt.Fprintf(os.Stdout, "ERR=read %v\n", err)
		os.Exit(5)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	fmt.Fprintf(os.Stdout, "STATUS=%d\nBODY=%s\n", resp.StatusCode, strings.TrimSpace(string(b)))
	os.Exit(0)
}

type peerProbeResult struct {
	status string
	body   string
}

func runPeerProbe(t *testing.T, bwrapPath, network, addr string, nondumpable bool) peerProbeResult {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	bin := exe
	args := []string{"-test.run=^TestUnixPeerHelperProcess$"}
	if bwrapPath != "" {
		bin = bwrapPath
		args = append([]string{"--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--", exe}, args...)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	dump := "0"
	if nondumpable {
		dump = "1"
	}
	cmd.Env = []string{
		"ALMA_UNIX_PEER_HELPER=1",
		"ALMA_UNIX_PEER_NETWORK=" + network,
		"ALMA_UNIX_PEER_ADDR=" + addr,
		"ALMA_UNIX_PEER_DUMPABLE0=" + dump,
		"PATH=/usr/bin:/bin",
		"HOME=/tmp",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe child network=%s addr=%s bwrap=%q failed: %v\n%s", network, addr, bwrapPath, err, out)
	}
	res := peerProbeResult{}
	for _, ln := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(ln, "STATUS="); ok {
			res.status = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(ln, "BODY="); ok {
			res.body = strings.TrimSpace(v)
		}
	}
	if res.status == "" {
		t.Fatalf("probe child produced no STATUS: %s", out)
	}
	return res
}

func newPeerGuardHandler(calls *atomic.Int32) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/settings", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := sandbox.RequireLocalPeer(func(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
			return nil
		})(w, r, nil, false)
		if err != nil {
			http.Error(w, "guard handler error", http.StatusInternalServerError)
		}
	}))
	mux.Handle("/", sandbox.RequireLocalPeerHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})))
	return mux
}

func rawUnixHTTPStatus(t *testing.T, sockPath, path string) (int, string) {
	t.Helper()
	conn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial unix %s: %v", sockPath, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: 127.0.0.1:23011\r\nConnection: close\r\n\r\n", path); err != nil {
		t.Fatalf("write unix request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read unix response: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func shortSockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestUnixSocketPeerGuard(t *testing.T) {
	dir := shortSockDir(t)
	sockPath := filepath.Join(dir, "s.sock")
	if len(sockPath) >= 100 {
		t.Fatalf("unix socket path too long: %d", len(sockPath))
	}
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	hs := &http.Server{Handler: newPeerGuardHandler(&calls), ConnContext: sandbox.ConnContext}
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

	t.Run("ordinary-host-client", func(t *testing.T) {
		before := calls.Load()
		code, body := rawUnixHTTPStatus(t, sockPath, "/api/settings")
		if code != http.StatusOK {
			t.Fatalf("got %d, want 200 (body %q)", code, body)
		}
		if calls.Load() != before+1 {
			t.Fatalf("handler calls = %d, want %d", calls.Load(), before+1)
		}
	})

	t.Run("ordinary-host-ws-path", func(t *testing.T) {
		code, body := rawUnixHTTPStatus(t, sockPath, "/ws/settings")
		if code != http.StatusOK {
			t.Fatalf("got %d, want 200 (body %q)", code, body)
		}
	})

	t.Run("nondumpable-host-child", func(t *testing.T) {
		res := runPeerProbe(t, "", "unix", sockPath, true)
		if res.status != "200" {
			t.Fatalf("got %s, want 200 (body %q)", res.status, res.body)
		}
	})

	t.Run("bwrap-nondumpable-child-refused", func(t *testing.T) {
		bwrapPath, err := exec.LookPath("bwrap")
		if err != nil {
			t.Skipf("bwrap not available: %v", err)
		}
		before := calls.Load()
		res := runPeerProbe(t, bwrapPath, "unix", sockPath, true)
		if res.status != "403" {
			t.Fatalf("bwrap unix peer status = %s (body %q), want 403", res.status, res.body)
		}
		if !strings.Contains(res.body, "endpoint is unavailable inside the sandbox") {
			t.Fatalf("bwrap unix peer body = %q, want sandbox forbidden message", res.body)
		}
		if calls.Load() != before {
			t.Fatalf("bwrap unix peer reached guarded handler: calls before=%d after=%d", before, calls.Load())
		}
	})
}

func TestPeerTCPBwrapStillBlocked(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	hs := &http.Server{Handler: newPeerGuardHandler(&calls), ConnContext: sandbox.ConnContext}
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
	addr := l.Addr().String()

	t.Run("host-child-allowed", func(t *testing.T) {
		res := runPeerProbe(t, "", "tcp", addr, false)
		if res.status != "200" {
			t.Fatalf("host TCP child status = %s, want 200 (body %q)", res.status, res.body)
		}
	})

	t.Run("bwrap-child-refused-on-tcp", func(t *testing.T) {
		bwrapPath, err := exec.LookPath("bwrap")
		if err != nil {
			t.Skipf("bwrap not available: %v", err)
		}
		for _, nondumpable := range []bool{false, true} {
			before := calls.Load()
			res := runPeerProbe(t, bwrapPath, "tcp", addr, nondumpable)
			if res.status != "403" {
				t.Fatalf("bwrap TCP child (nondumpable=%v) status = %s (body %q), want 403", nondumpable, res.status, res.body)
			}
			if !strings.Contains(res.body, "endpoint is unavailable inside the sandbox") {
				t.Fatalf("bwrap TCP body = %q, want sandbox forbidden message", res.body)
			}
			if calls.Load() != before {
				t.Fatalf("bwrap TCP peer reached guarded handler: calls before=%d after=%d", before, calls.Load())
			}
		}
	})
}

func TestUnixPeerMissingCredsRefused(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil)
	req.RemoteAddr = "@"
	ctx := context.WithValue(req.Context(), http.LocalAddrContextKey, &net.UnixAddr{Name: "/tmp/alma.sock", Net: "unix"})
	req = req.WithContext(ctx)
	if sandbox.LocalPeerAllowed(req) {
		t.Fatal("Unix request without SO_PEERCRED creds in context must be refused")
	}
}
