package sandbox_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/sandbox"
)

func TestLocalAPIPeerProbeSubprocess(t *testing.T) {
	if os.Getenv("ALMA_LOCAL_API_PEER_PROBE") != "1" {
		return
	}
	base := os.Getenv("ALMA_LOCAL_API_PEER_BASE")
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 8 * time.Second}
	for _, item := range []string{"/guarded-router", "/guarded-http"} {
		method := http.MethodGet
		if item == "/guarded-router" {
			method = http.MethodPost
		}
		req, err := http.NewRequest(method, base+item, strings.NewReader(`{"code":"1+1"}`))
		if err != nil {
			fmt.Printf("PROBE\t%s\t-1\t%v\n", item, err)
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("PROBE\t%s\t-1\t%v\n", item, err)
			continue
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		fmt.Printf("PROBE\t%s\t%d\tok\n", item, resp.StatusCode)
	}
}

func runLocalAPIProbeChild(t *testing.T, insideBwrap bool, base string) map[string]int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if insideBwrap {
		args := []string{"--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--", exe, "-test.run=^TestLocalAPIPeerProbeSubprocess$"}
		cmd = exec.CommandContext(ctx, "/usr/bin/bwrap", args...)
	} else {
		cmd = exec.CommandContext(ctx, exe, "-test.run=^TestLocalAPIPeerProbeSubprocess$")
	}
	cmd.Env = []string{"ALMA_LOCAL_API_PEER_PROBE=1", "ALMA_LOCAL_API_PEER_BASE=" + base, "PATH=/usr/bin:/bin", "HOME=/tmp"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe child failed inside=%v: %v\n%s", insideBwrap, err, out)
	}
	got := map[string]int{}
	for _, ln := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(ln, "\t", 4)
		if len(parts) != 4 || parts[0] != "PROBE" {
			continue
		}
		var st int
		fmt.Sscanf(parts[2], "%d", &st)
		got[parts[1]] = st
	}
	return got
}

func TestRequireLocalPeerBlocksBwrapNamespaceAndAllowsHost(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/bwrap"); err != nil {
		t.Skipf("bwrap not available: %v", err)
	}
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.Handle("/guarded-router", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := sandbox.RequireLocalPeer(func(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "host-secret")
			return nil
		})(w, r, nil, false)
		if err != nil {
			http.Error(w, "err", 500)
		}
	}))
	mux.Handle("/guarded-http", sandbox.RequireLocalPeerHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "host-secret")
	})))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	outside := runLocalAPIProbeChild(t, false, srv.URL)
	if outside["/guarded-router"] != 200 || outside["/guarded-http"] != 200 {
		t.Fatalf("host namespace must pass guard, got %v", outside)
	}
	if calls.Load() != 2 {
		t.Fatalf("host handler call count = %d, want 2", calls.Load())
	}

	inside := runLocalAPIProbeChild(t, true, srv.URL)
	if inside["/guarded-router"] != 403 || inside["/guarded-http"] != 403 {
		t.Fatalf("bwrap PID namespace must get 403, got %v", inside)
	}
	if calls.Load() != 2 {
		t.Fatalf("guarded handlers ran for bwrap callers: calls before=2 after=%d", calls.Load())
	}
}

func TestWrapProtectsHerdrCoreAndMasksWALSidecars(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/bwrap"); err != nil {
		t.Skipf("bwrap not available: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	herdrDir := home + "/.config/herdr-core"
	if err := os.MkdirAll(herdrDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfgPath := herdrDir + "/config.toml"
	if err := os.WriteFile(cfgPath, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	wsDir := home + "/Projects/ws"
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	dataDir := home + "/.local/share/alma"
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	walPath := dataDir + "/chat_threads.db-wal"
	if err := os.WriteFile(walPath, []byte("WALSECRET"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := sandbox.DefaultConfig(sandbox.ModeBwrap, home)
	for _, cwd := range []string{herdrDir, wsDir} {
		_, args, _, err := sandbox.Wrap(cfg, sandbox.WrapInput{Shell: "/bin/bash", ShellArgs: []string{"-c", "true"}, CWD: cwd, ExtraRW: []string{herdrDir}})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--bind" && args[i+1] == herdrDir {
				t.Fatalf("herdr-core got a writable --bind when CWD=%s: %v", cwd, args)
			}
		}
	}

	script := "echo ok > '" + wsDir + "/writable_proof.txt'; "
	script += "head -c 50 '" + walPath + "' > '" + wsDir + "/leaked_wal.txt'; "
	script += "echo tampered > '" + cfgPath + "' 2>/dev/null || echo HERDR_RO_OK"
	file, args, sb, err := sandbox.Wrap(cfg, sandbox.WrapInput{
		Shell: "/bin/bash", ShellArgs: []string{"-c", script}, CWD: wsDir, Env: []string{"HOME=" + home, "PATH=/usr/bin:/bin"},
	})
	if err != nil || !sb {
		t.Fatalf("Wrap failed: sb=%v err=%v", sb, err)
	}
	cmd := exec.Command(file, args...)
	cmd.Dir = wsDir
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox command failed: %v\n%s", err, out)
	}
	if proof, rerr := os.ReadFile(wsDir + "/writable_proof.txt"); rerr != nil || strings.TrimSpace(string(proof)) != "ok" {
		t.Fatalf("positive control: workspace write did not land on host: %q err=%v", proof, rerr)
	}
	if !strings.Contains(string(out), "HERDR_RO_OK") {
		t.Fatalf("herdr config write not blocked: %s", out)
	}
	leakedWal, err := os.ReadFile(wsDir + "/leaked_wal.txt")
	if err != nil || strings.Contains(string(leakedWal), "WALSECRET") || len(leakedWal) != 0 {
		t.Fatalf("WAL sidecar not masked (want 0-byte read via /dev/null): %q err=%v", leakedWal, err)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil || string(b) != "original" {
		t.Fatalf("host herdr config changed: %q err=%v", b, err)
	}
}
