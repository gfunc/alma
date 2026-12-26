//go:build linux

package terminal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/router"
)

type secProbeHTTPReq struct {
	Label       string `json:"label"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Body        string `json:"body"`
	ContentType string `json:"contentType"`
}

func TestTerminalPeerProbeSubprocess(t *testing.T) {
	if os.Getenv("ALMA_TERMINAL_PEER_PROBE") != "1" {
		return
	}
	base := os.Getenv("ALMA_TERMINAL_PEER_BASE")
	switch os.Getenv("ALMA_TERMINAL_PEER_MODE") {
	case "http":
		var specs []secProbeHTTPReq
		if err := json.Unmarshal([]byte(os.Getenv("ALMA_TERMINAL_PEER_SPECS")), &specs); err != nil {
			fmt.Println("SPEC-ERR", err)
			os.Exit(2)
		}
		tr := &http.Transport{Proxy: nil}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 8 * time.Second}
		for _, s := range specs {
			var body io.Reader
			if s.Body != "" {
				body = strings.NewReader(s.Body)
			}
			req, err := http.NewRequest(s.Method, base+s.Path, body)
			if err != nil {
				fmt.Printf("RESULT\t%s\t-1\t%s\n", s.Label, base64.StdEncoding.EncodeToString([]byte(err.Error())))
				continue
			}
			if s.ContentType != "" {
				req.Header.Set("Content-Type", s.ContentType)
			}
			resp, err := client.Do(req)
			if err != nil {
				fmt.Printf("RESULT\t%s\t-1\t%s\n", s.Label, base64.StdEncoding.EncodeToString([]byte(err.Error())))
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			fmt.Printf("RESULT\t%s\t%d\t%s\n", s.Label, resp.StatusCode, base64.StdEncoding.EncodeToString(b))
		}
		os.Exit(0)
	case "ws":
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		opts := &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 8 * time.Second}}
		c, resp, err := websocket.Dial(ctx, base+os.Getenv("ALMA_TERMINAL_PEER_WS_PATH"), opts)
		if err == nil {
			fmt.Println("WS\t101")
			c.CloseNow()
			os.Exit(0)
		}
		st := -1
		if resp != nil {
			st = resp.StatusCode
		}
		fmt.Printf("WS\t%d\n", st)
		os.Exit(0)
	default:
		fmt.Println("unknown probe mode")
		os.Exit(3)
	}
}

type secHTTPOut struct {
	status int
	body   string
}

func runSecProbeChild(t *testing.T, insideBwrap bool, env map[string]string) (map[string]secHTTPOut, int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	baseEnv := []string{"ALMA_TERMINAL_PEER_PROBE=1", "PATH=/usr/bin:/bin", "HOME=/tmp"}
	for k, v := range env {
		baseEnv = append(baseEnv, k+"="+v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if insideBwrap {
		bwrap, err := exec.LookPath("/usr/bin/bwrap")
		if err != nil {
			t.Fatalf("bwrap required: %v", err)
		}
		args := []string{"--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--", exe, "-test.run=^TestTerminalPeerProbeSubprocess$"}
		cmd = exec.CommandContext(ctx, bwrap, args...)
	} else {
		cmd = exec.CommandContext(ctx, exe, "-test.run=^TestTerminalPeerProbeSubprocess$")
	}
	cmd.Env = baseEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe child failed (inside=%v): %v\n%s", insideBwrap, err, out)
	}
	res := map[string]secHTTPOut{}
	wsStatus := -2
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.HasPrefix(line, "RESULT\t") {
			parts := strings.SplitN(line, "\t", 4)
			if len(parts) != 4 {
				t.Fatalf("malformed result line %q in %s", line, out)
			}
			var st int
			_, _ = fmt.Sscanf(parts[2], "%d", &st)
			dec, _ := base64.StdEncoding.DecodeString(parts[3])
			res[parts[1]] = secHTTPOut{status: st, body: string(dec)}
		} else if strings.HasPrefix(line, "WS\t") {
			_, _ = fmt.Sscanf(strings.TrimPrefix(line, "WS\t"), "%d", &wsStatus)
		} else if line != "" {
			t.Fatalf("unexpected probe output line: %q (full: %s)", line, out)
		}
	}
	return res, wsStatus
}

func TestSecTerminalPeerNamespaceGuardHTTPAndWS(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/bwrap"); err != nil {
		t.Fatalf("bwrap required at /usr/bin/bwrap: %v", err)
	}

	m := NewManager(nil)
	defer m.Shutdown()
	var specCalls atomic.Int32
	m.IdleSpec = func(ctx context.Context, kind string, workspaceID, threadID any) (*jsonx.Object, string) {
		specCalls.Add(1)
		o := jsonx.NewObject()
		o.Set("error", "handler-reached-spec")
		return o, ""
	}
	sess, err := m.create(shSpec(t), "ws-sec", nil, nil, false, false)
	if err != nil {
		t.Fatalf("create real session: %v", err)
	}
	sessKill, err := m.create(shSpec(t), "ws-sec", nil, nil, false, false)
	if err != nil {
		t.Fatalf("create kill-target session: %v", err)
	}

	reg := router.New("all")
	Register(reg, m)
	termWS := &WS{M: m, WaitReady: func(context.Context) error { return nil }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("pong"))
			return
		}
		if IsTerminalSocket(r) {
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
				http.Error(w, "deferred to upstream", http.StatusBadGateway)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	insideSpecs := []secProbeHTTPReq{
		{Label: "ping", Method: "GET", Path: "/ping"},
		{Label: "exec", Method: "POST", Path: "/api/terminal/exec", Body: `{"command":"echo hi","workspaceId":"w1"}`, ContentType: "application/json"},
		{Label: "exec-form", Method: "POST", Path: "/api/terminal/exec", Body: "command=echo+hi&workspaceId=w1", ContentType: "application/x-www-form-urlencoded"},
		{Label: "create", Method: "POST", Path: "/api/terminal/create", Body: `{"workspaceId":"w1"}`, ContentType: "application/json"},
		{Label: "input", Method: "POST", Path: "/api/terminal/" + sess.id + "/input", Body: `{"data":"x"}`, ContentType: "application/json"},
		{Label: "kill", Method: "DELETE", Path: "/api/terminal/" + sessKill.id},
		{Label: "sessions", Method: "GET", Path: "/api/terminal/sessions"},
		{Label: "output", Method: "GET", Path: "/api/terminal/" + sess.id + "/output"},
	}
	outsideSpecs := []secProbeHTTPReq{
		{Label: "ping", Method: "GET", Path: "/ping"},
		{Label: "exec", Method: "POST", Path: "/api/terminal/exec", Body: `{"command":"echo hi","workspaceId":"w1"}`, ContentType: "application/json"},
		{Label: "create", Method: "POST", Path: "/api/terminal/create", Body: `{"workspaceId":"w1"}`, ContentType: "application/json"},
		{Label: "input", Method: "POST", Path: "/api/terminal/nonexistent-id/input", Body: `{"data":"x"}`, ContentType: "application/json"},
		{Label: "kill", Method: "DELETE", Path: "/api/terminal/nonexistent-id"},
		{Label: "sessions", Method: "GET", Path: "/api/terminal/sessions"},
	}
	outsideJSON, _ := json.Marshal(outsideSpecs)
	insideJSON, _ := json.Marshal(insideSpecs)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	wsPath := "/ws/terminal/" + sess.id

	outsideHTTP, _ := runSecProbeChild(t, false, map[string]string{
		"ALMA_TERMINAL_PEER_BASE":  srv.URL,
		"ALMA_TERMINAL_PEER_MODE":  "http",
		"ALMA_TERMINAL_PEER_SPECS": string(outsideJSON),
	})
	if outsideHTTP["ping"].status != 200 || outsideHTTP["exec"].status != 500 || outsideHTTP["create"].status != 500 {
		t.Fatalf("outside host HTTP not reaching handlers: %+v", outsideHTTP)
	}
	for _, label := range []string{"input", "kill", "sessions"} {
		if st := outsideHTTP[label].status; st != 404 && st != 200 {
			t.Fatalf("outside host %s unexpected status: %d", label, st)
		}
	}
	_, wsOutside := runSecProbeChild(t, false, map[string]string{
		"ALMA_TERMINAL_PEER_BASE":    wsBase,
		"ALMA_TERMINAL_PEER_MODE":    "ws",
		"ALMA_TERMINAL_PEER_WS_PATH": wsPath,
	})
	if wsOutside != 101 {
		t.Fatalf("outside host WS upgrade status=%d, want 101", wsOutside)
	}

	specBefore := specCalls.Load()
	insideHTTP, _ := runSecProbeChild(t, true, map[string]string{
		"ALMA_TERMINAL_PEER_BASE":  srv.URL,
		"ALMA_TERMINAL_PEER_MODE":  "http",
		"ALMA_TERMINAL_PEER_SPECS": string(insideJSON),
	})
	if insideHTTP["ping"].status != 200 || insideHTTP["ping"].body != "pong" {
		t.Fatalf("inside sandbox lost shared loopback ping: %+v", insideHTTP["ping"])
	}
	const wantErr = "terminal endpoints are unavailable inside the sandbox"
	for _, label := range []string{"exec", "exec-form", "create", "input", "kill"} {
		got := insideHTTP[label]
		if got.status != 403 {
			t.Errorf("inside sandbox %s: status=%d want 403 body=%q", label, got.status, got.body)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(got.body), &obj); err != nil || obj["error"] != wantErr {
			t.Errorf("inside sandbox %s: body=%q want JSON error %q (parse err %v)", label, got.body, wantErr, err)
		}
	}
	if insideHTTP["sessions"].status != 200 || insideHTTP["output"].status != 200 {
		t.Fatalf("read-only diagnostics blocked inside sandbox: sessions=%d output=%d", insideHTTP["sessions"].status, insideHTTP["output"].status)
	}
	if after := specCalls.Load(); after != specBefore {
		t.Errorf("guarded handler ran for inside-sandbox requests: spec calls before=%d after=%d", specBefore, after)
	}
	if m.get(sessKill.id) == nil || m.get(sess.id) == nil {
		t.Error("sandboxed requests removed a host terminal session")
	}

	_, wsInside := runSecProbeChild(t, true, map[string]string{
		"ALMA_TERMINAL_PEER_BASE":    wsBase,
		"ALMA_TERMINAL_PEER_MODE":    "ws",
		"ALMA_TERMINAL_PEER_WS_PATH": wsPath,
	})
	if wsInside != 403 {
		t.Fatalf("inside-sandbox WS upgrade status=%d, want 403", wsInside)
	}
}

func TestSecTerminalPeerNamespaceGuardIPv6(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/bwrap"); err != nil {
		t.Fatalf("bwrap required: %v", err)
	}
	m := NewManager(nil)
	defer m.Shutdown()
	var specCalls atomic.Int32
	m.IdleSpec = func(ctx context.Context, kind string, workspaceID, threadID any) (*jsonx.Object, string) {
		specCalls.Add(1)
		o := jsonx.NewObject()
		o.Set("error", "v6-handler-ran")
		return o, ""
	}
	reg := router.New("all")
	Register(reg, m)

	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen [::1]: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt := reg.Lookup(r)
		if rt == nil {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if err := rt.Handler(w, r, body, false); err != nil {
			http.Error(w, "deferred", http.StatusBadGateway)
		}
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	specs, _ := json.Marshal([]secProbeHTTPReq{
		{Label: "exec", Method: "POST", Path: "/api/terminal/exec", Body: `{"command":"echo hi","workspaceId":"w1"}`, ContentType: "application/json"},
	})
	env := map[string]string{
		"ALMA_TERMINAL_PEER_BASE":  srv.URL,
		"ALMA_TERMINAL_PEER_MODE":  "http",
		"ALMA_TERMINAL_PEER_SPECS": string(specs),
	}
	outside, _ := runSecProbeChild(t, false, env)
	if outside["exec"].status != 500 {
		t.Fatalf("outside IPv6 request should reach handler (500), got %+v", outside["exec"])
	}
	before := specCalls.Load()
	inside, _ := runSecProbeChild(t, true, env)
	if inside["exec"].status != 403 || specCalls.Load() != before {
		t.Fatalf("inside IPv6 request not blocked before handler: status=%d calls before=%d after=%d", inside["exec"].status, before, specCalls.Load())
	}
}
