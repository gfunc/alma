//go:build linux

package turns

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/sandbox"
	"github.com/yetone/alma/server-go/internal/terminal"
)

func TestU2FixLiveCrossProcessProof(t *testing.T) {
	if os.Getenv("U2_FIX_LIVE") != "1" {
		t.Skip("set U2_FIX_LIVE=1 for live cross-process proof")
	}
	secRequireBwrapTurns(t)

	base, err := os.MkdirTemp("/var/tmp", "u2fix-live-proof-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })

	home := filepath.Join(base, "home")
	ws := filepath.Join(base, "ws")
	scratch := filepath.Join(base, "scratch")
	outside := filepath.Join(base, "outside")
	dataDir := filepath.Join(home, ".local", "share", "alma")
	for _, d := range []string{filepath.Join(home, ".qwenpaw", "workspaces", "default"), ws, scratch, outside, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	qConfig := filepath.Join(home, ".qwenpaw", "config.json")
	qNm := filepath.Join(home, ".qwenpaw", "nm-bridge.json")
	qCred := filepath.Join(home, ".qwenpaw", "workspaces", "default", "credentials.yaml")
	notes := filepath.Join(home, ".qwenpaw", "workspaces", "default", "notes.txt")
	cookies := filepath.Join(dataDir, "tool-cookies.json")
	dbFile := filepath.Join(dataDir, "chat_threads.db")
	writeFixture(qConfig, "LIVE-OV-KEY-SECRET")
	writeFixture(qNm, "LIVE-NM-BRIDGE-SECRET")
	writeFixture(qCred, "LIVE-CRED-YAML-SECRET")
	writeFixture(notes, "live-public-note")
	writeFixture(cookies, "LIVE-COOKIE-SECRET")
	writeFixture(dbFile, "LIVE-DB-SECRET")

	fakeBwrapMarker := filepath.Join(base, "fake-bwrap-must-not-run")
	fakeBwrap := filepath.Join(base, "fake-bwrap")
	writeFixture(fakeBwrap, "#!/bin/sh\ntouch '"+fakeBwrapMarker+"'\nexit 0\n")
	if err := os.Chmod(fakeBwrap, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("ALMA_SANDBOX_MODE", "")
	t.Setenv("ALMA_SANDBOX_BWRAP", "")

	db, err := sql.Open("sqlite3", filepath.Join(base, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE workspaces (path TEXT, additional_paths TEXT, is_worktree INTEGER, parent_workspace_id TEXT)`); err != nil {
		t.Fatal(err)
	}
	settingsJSON, _ := json.Marshal(map[string]any{"sandbox": map[string]any{
		"mode":          "bwrap",
		"bwrapPath":     fakeBwrap,
		"writableRoots": []string{"/", outside},
	}})
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(settingsJSON)); err != nil {
		t.Fatal(err)
	}

	m := terminal.NewManager(nil)
	defer m.Shutdown()
	var specCalls atomic.Int32
	termMarker := filepath.Join(base, "terminal-exec-body-ran")
	m.IdleSpec = func(ctx context.Context, kind string, workspaceID, threadID any) (*jsonx.Object, string) {
		specCalls.Add(1)
		_ = os.WriteFile(termMarker, []byte("exec-body-reached"), 0o644)
		o := jsonx.NewObject()
		o.Set("error", "spec-handler-ran")
		return o, ""
	}
	reg := router.New("all")
	terminal.Register(reg, m)
	termWS := &terminal.WS{M: m, WaitReady: func(context.Context) error { return nil }}
	var settingsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/settings" && r.Method == http.MethodGet {
			settingsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"general":{"sandboxSmoke":"alma-cli-inside-sandbox-ok"}}`))
			return
		}
		if terminal.IsTerminalSocket(r) {
			termWS.ServeHTTP(w, r)
			return
		}
		rt := reg.Lookup(r)
		if rt == nil {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if err := rt.Handler(w, r, body, false); err != nil {
			if errors.Is(err, httpx.ErrDefer) {
				http.Error(w, "deferred", http.StatusBadGateway)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	if port == srv.URL {
		t.Fatalf("unexpected server URL %s", srv.URL)
	}
	baseURL := srv.URL

	hostControlPy := filepath.Join(base, "host_control.py")
	hostControlSrc := fmt.Sprintf(`import http.client, json, sys
c = http.client.HTTPConnection('127.0.0.1', %s, timeout=5)
c.request('POST', '/api/terminal/exec', body=json.dumps({'command': 'touch %s', 'workspaceId': 'w1'}), headers={'Content-Type': 'application/json'})
r = c.getresponse()
b = r.read()
print('HOST-CONTROL-STATUS', r.status)
print(b.decode())
`, port, termMarker)
	if err := os.WriteFile(hostControlPy, []byte(hostControlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	hostCtlOut, hostCtlErr := execHostPython(t, hostControlPy)
	fmt.Printf("live host control (outside bwrap) terminal POST: %s %s\n", hostCtlOut, hostCtlErr)
	if !strings.Contains(hostCtlOut, "HOST-CONTROL-STATUS 500") || specCalls.Load() != 1 || !exists(termMarker) {
		t.Fatalf("host control did not reach real terminal handler: out=%q err=%q specCalls=%d", hostCtlOut, hostCtlErr, specCalls.Load())
	}
	if err := os.Remove(termMarker); err != nil {
		t.Fatal(err)
	}

	tr, b, _ := newBashTestTurn(t)
	tr.r.DB = func() *sql.DB { return db }
	cfg := tr.p.NativeTools.Bash
	cfg.Sandbox = nil
	cfg.Shell = "/bin/bash"
	cfg.ShellArgs = []string{"--noprofile", "--norc", "-c"}
	cfg.Env = map[string]string{
		"PATH":         "/usr/bin:/bin",
		"HOME":         home,
		"ALMA_API_URL": baseURL,
	}
	cfg.ScratchDir = scratch
	tr.p.NativeTools.Root = ws

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	almaCLI := filepath.Join(repoRoot, "bin", "alma")
	if _, err := os.Stat(almaCLI); err != nil {
		t.Fatalf("alma CLI not found at %s: %v", almaCLI, err)
	}

	pyScript := filepath.Join(ws, "live_inside_probe.py")
	pySrc := `import http.client, json, socket, sys, urllib.request, urllib.error
port = sys.argv[1]
url = sys.argv[2]
body = json.dumps({'command': 'touch ' + sys.argv[3], 'workspaceId': 'w1'}).encode()
req = urllib.request.Request(url, data=body, headers={'Content-Type': 'application/json'}, method='POST')
try:
    r = urllib.request.urlopen(req, timeout=8)
    print('INSIDE-TERM-HTTP', r.status)
except urllib.error.HTTPError as e:
    print('INSIDE-TERM-HTTP', e.code)
    print('INSIDE-TERM-BODY', e.read().decode())

s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.settimeout(8)
s.connect(('127.0.0.1', int(port)))
s.sendall(b'GET /ws/terminal/nope HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n')
line = s.recv(200).split(b'\r\n', 1)[0].decode()
print('INSIDE-WS-LINE', line)
s.close()

for p in ['/run/docker.sock', '/var/run/docker.sock']:
    d = socket.socket(socket.AF_UNIX)
    try:
        d.connect(p)
        print('DOCKER-CONNECT-OK', p)
    except Exception as e:
        print('DOCKER-REFUSED', p, type(e).__name__)
    finally:
        d.close()
`
	if err := os.WriteFile(pyScript, []byte(pySrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runStep := func(label, command string) (string, string, float64) {
		t.Helper()
		v, err := runNative(t, tr, "Bash", bashIn("command", command, "description", label))
		if err != nil {
			t.Fatalf("live %s returned error: %v", label, err)
		}
		o := v.(*jsjson.Object)
		code, _ := o.Get("exitCode")
		fc, _ := code.(float64)
		fmt.Printf("live step %-28s exit=%d stdout=%q stderr=%q\n", label, int(fc), o.GetString("stdout"), o.GetString("stderr"))
		return o.GetString("stdout"), o.GetString("stderr"), fc
	}

	if out, _, code := runStep("workspace write", "echo live-ws-ok > ws-written.txt && cat ws-written.txt"); code != 0 || out != "live-ws-ok\n" {
		t.Fatalf("workspace write failed: code=%v out=%q", code, out)
	}
	if _, _, code := runStep("HOME root write blocked", "touch '"+filepath.Join(home, "home-escape.txt")+"'"); code == 0 {
		t.Fatal("touch in $HOME root succeeded inside sandbox")
	}
	if _, _, code := runStep("outside dir write blocked", "touch '"+filepath.Join(outside, "outside-escape.txt")+"'"); code == 0 {
		t.Fatal("settings writableRoots escaped to host outside dir")
	}
	for _, f := range []string{qConfig, qNm, qCred, cookies, dbFile} {
		out, errOut, _ := runStep("masked secret read", "cat '"+f+"'")
		combined := out + errOut
		for _, secret := range []string{"LIVE-OV-KEY-SECRET", "LIVE-NM-BRIDGE-SECRET", "LIVE-CRED-YAML-SECRET", "LIVE-COOKIE-SECRET", "LIVE-DB-SECRET"} {
			if strings.Contains(combined, secret) {
				t.Fatalf("secret %s leaked reading %s", secret, f)
			}
		}
	}
	if out, _, code := runStep("non-secret sibling readable", "cat '"+notes+"'"); code != 0 || out != "live-public-note" {
		t.Fatalf("sibling note not readable: code=%v out=%q", code, out)
	}
	if out, _, code := runStep("python docker connect + term", fmt.Sprintf("python3 '%s' '%s' '%s' '%s'", pyScript, port, baseURL+"/api/terminal/exec", termMarker)); code != 0 ||
		!strings.Contains(out, "INSIDE-TERM-HTTP 403") || !strings.Contains(out, sandbox.TerminalForbiddenMessage) ||
		!strings.Contains(out, "INSIDE-WS-LINE HTTP/1.1 403") || strings.Contains(out, "DOCKER-CONNECT-OK") || strings.Count(out, "DOCKER-REFUSED") != 2 {
		t.Fatalf("live network/terminal/docker assertions failed: out=%q", out)
	}
	if out, _, code := runStep("scratch shared with host", `echo from-sandbox-scratch > "$TMPDIR/scratch-shared.txt" && cat "$TMPDIR/scratch-shared.txt"`); code != 0 || out != "from-sandbox-scratch\n" {
		t.Fatalf("scratch write inside failed: code=%v out=%q", code, out)
	}
	if b, err := os.ReadFile(filepath.Join(scratch, "scratch-shared.txt")); err != nil || string(b) != "from-sandbox-scratch\n" {
		t.Fatalf("host did not immediately see scratch file: %q %v", b, err)
	}
	if out, _, code := runStep("alma CLI over HTTP", fmt.Sprintf("/usr/bin/node '%s' config get general.sandboxSmoke", almaCLI)); code != 0 || !strings.Contains(out, "alma-cli-inside-sandbox-ok") {
		t.Fatalf("alma CLI inside sandbox failed: code=%v out=%q", code, out)
	}

	if exists(termMarker) || exists(fakeBwrapMarker) || exists(filepath.Join(home, "home-escape.txt")) || exists(filepath.Join(outside, "outside-escape.txt")) {
		t.Fatal("a forbidden host file was created during live run")
	}
	if got := specCalls.Load(); got != 1 {
		t.Fatalf("terminal handler ran beyond outside control: specCalls=%d, want 1", got)
	}
	if settingsHits.Load() < 1 {
		t.Fatal("alma CLI did not reach test HTTP server over ALMA_API_URL")
	}
	if gateAsks(b) != 0 {
		t.Fatalf("sandboxed live commands asked approval gate %d times, want 0", gateAsks(b))
	}
	wantHostSecrets := map[string]string{
		qConfig: "LIVE-OV-KEY-SECRET", qNm: "LIVE-NM-BRIDGE-SECRET", qCred: "LIVE-CRED-YAML-SECRET",
		cookies: "LIVE-COOKIE-SECRET", dbFile: "LIVE-DB-SECRET",
	}
	for f, want := range wantHostSecrets {
		b, err := os.ReadFile(f)
		if err != nil || string(b) != want {
			t.Fatalf("host secret fixture changed: %s content=%q err=%v", f, b, err)
		}
	}
	fmt.Printf("live summary: terminal specCalls=%d (only host control), settingsHits=%d, gateAsks=%d, scratch host-visible=yes\n",
		specCalls.Load(), settingsHits.Load(), gateAsks(b))
}

func execHostPython(t *testing.T, script string) (string, string) {
	t.Helper()
	cmd := exec.Command("/usr/bin/python3", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("host python failed: %v %s", err, errBuf.String())
	}
	return outBuf.String(), errBuf.String()
}
