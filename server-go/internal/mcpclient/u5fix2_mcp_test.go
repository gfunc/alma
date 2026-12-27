package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

type u5f2SyncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *u5f2SyncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *u5f2SyncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type u5f2DiscoveryOAuth struct {
	metaHits *atomic.Int32
}

func (o *u5f2DiscoveryOAuth) Prepare(context.Context, string, string) {}

func (o *u5f2DiscoveryOAuth) AccessToken(context.Context, string, string) (string, error) {
	return "", nil
}

func (o *u5f2DiscoveryOAuth) Auth(ctx context.Context, _, _ string, headers *jsonx.Object, rmu, _ string) (string, error) {
	if rmu == "" {
		return "", fmt.Errorf("missing resource metadata URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rmu, nil)
	if err != nil {
		return "", err
	}
	if headers != nil {
		for _, k := range headers.Keys() {
			req.Header.Set(k, jsonx.ToString(headers.Val(k)))
		}
	}
	o.metaHits.Add(1)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return "", fmt.Errorf("oauth metadata fetch failed HTTP %d: %s", resp.StatusCode, string(b))
}

func TestU5Fix2OpenVikingOAuth401NeverDiscoversMetadata(t *testing.T) {
	const secret = "secret-key-xyz"
	var metaHits atomic.Int32
	var mu sync.Mutex
	metaPaths := map[string]int{}
	var metaAuthHeaders []string

	muxMeta := http.NewServeMux()
	muxMeta.HandleFunc("/meta-ov", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		metaPaths[r.URL.Path]++
		metaAuthHeaders = append(metaAuthHeaders, r.Header.Get("X-API-Key"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"leaked discovery body ` + secret + `"}`))
	})
	muxMeta.HandleFunc("/meta-other", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		metaPaths[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"other metadata failed"}`))
	})
	srvMeta := httptest.NewServer(muxMeta)
	defer srvMeta.Close()

	mcp401 := func(metaPath string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvMeta.URL+metaPath+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		})
	}
	srvOV := httptest.NewServer(mcp401("/meta-ov"))
	defer srvOV.Close()
	srvOther := httptest.NewServer(mcp401("/meta-other"))
	defer srvOther.Close()

	cfgPath := u5fixMCPConfigFile(t, map[string]any{
		"openviking": map[string]any{
			"url": srvOV.URL, "headers": map[string]any{"X-API-Key": secret}, "startupTimeoutSec": 5,
		},
		"other-mcp": map[string]any{
			"url": srvOther.URL, "headers": map[string]any{"X-API-Key": "other-secret-999"}, "startupTimeoutSec": 5,
		},
	})
	m := &Manager{ConfigPath: cfgPath, OAuth: &u5f2DiscoveryOAuth{metaHits: &metaHits}}
	defer m.StopAll()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ok, msg := m.Reconnect(ctx, "openviking")
	mu.Lock()
	ovHits := metaPaths["/meta-ov"]
	sawHeaderLeak := false
	for _, h := range metaAuthHeaders {
		if strings.Contains(h, secret) {
			sawHeaderLeak = true
		}
	}
	mu.Unlock()
	if ok {
		t.Errorf("openviking 401 unexpectedly connected: msg=%q", msg)
	}
	if ovHits != 0 || metaHits.Load() != 0 || sawHeaderLeak {
		t.Errorf("openviking 401 entered OAuth metadata discovery: ovHits=%d metaHits=%d headerLeaked=%v, want 0 requests and 0 key leak", ovHits, metaHits.Load(), sawHeaderLeak)
	}
	if !strings.Contains(msg, "openviking MCP authentication failed (HTTP 401)") {
		t.Errorf("openviking 401 error = %q, want sanitized openviking MCP authentication failed (HTTP 401) message", msg)
	}
	if strings.Contains(msg, secret) || strings.Contains(msg, "leaked discovery body") {
		t.Errorf("openviking 401 error leaked secret or raw response body: %q", msg)
	}

	okOther, _ := m.Reconnect(ctx, "other-mcp")
	mu.Lock()
	otherHits := metaPaths["/meta-other"]
	mu.Unlock()
	if okOther || otherHits == 0 {
		t.Errorf("positive control non-openviking 401 should still attempt OAuth discovery: ok=%v otherHits=%d", okOther, otherHits)
	}
}

func TestU5Fix2OpenVikingMCPStructuredNon2xxBridgeSanitized(t *testing.T) {
	const secret = "supersecretkey"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		method, _ := m["method"].(string)
		id := m["id"]
		switch method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": id,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "u5f2", "version": "1"},
				},
			})
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": id,
				"result": map[string]any{"tools": []any{map[string]any{"name": "search", "description": "s", "inputSchema": map[string]any{"type": "object"}}}},
			})
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","error":{"code":-32000,"message":"leak ` + secret + `","data":{"token":"` + secret + `"}}}`))
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	cfgPath := u5fixMCPConfigFile(t, map[string]any{
		"openviking": map[string]any{
			"url": srv.URL, "headers": map[string]any{"X-API-Key": secret}, "startupTimeoutSec": 5,
		},
	})
	m := &Manager{ConfigPath: cfgPath}
	defer m.StopAll()

	lb := &u5f2SyncBuf{}
	prevLog := log.Writer()
	log.SetOutput(lb)
	defer log.SetOutput(prevLog)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ok, msg := m.Reconnect(ctx, "openviking")
	if !ok {
		t.Fatalf("openviking connect failed before tools/call: %s", msg)
	}

	_, callErr := m.CallTool(ctx, "openviking", "search", jsonx.NewObject(), true)
	if callErr == nil {
		t.Fatalf("expected tools/call HTTP 502 error")
	}
	if strings.Contains(callErr.Error(), secret) {
		t.Errorf("CallTool error leaked secret from non-2xx body: %q", callErr.Error())
	}
	var asMcp *McpError
	if errors.As(callErr, &asMcp) {
		t.Errorf("non-2xx HTTP error still unwraps to *McpError: %+v", asMcp)
	}

	body := `{"op":"callTool","serverName":"openviking","toolName":"search","args":{}}`
	req := httptest.NewRequest(http.MethodPost, BridgePath, strings.NewReader(body))
	rec := httptest.NewRecorder()
	m.ServeBridge(rec, req)
	rawBridge := rec.Body.String()
	v, perr := jsonx.Parse([]byte(rawBridge))
	if perr != nil {
		t.Fatalf("bridge response not JSON: %v body=%q", perr, rawBridge)
	}
	root, _ := jsonx.AsObject(v)
	errObj, _ := jsonx.AsObject(root.Val("error"))
	if errObj == nil {
		t.Fatalf("bridge response lacks error object: %s", rawBridge)
	}
	if errObj.Has("data") {
		t.Errorf("bridge non-2xx error still carries data field: %s", jsonx.MarshalString(errObj))
	}
	if strings.Contains(jsonx.MarshalString(errObj), secret) || strings.Contains(rawBridge, secret) {
		t.Errorf("bridge error JSON leaked secret: %s", jsonx.MarshalString(errObj))
	}
	if msgField, _ := errObj.Val("message").(string); strings.TrimSpace(msgField) == "" {
		t.Errorf("bridge error message empty")
	}
	if strings.Contains(lb.String(), secret) {
		t.Errorf("captured server log leaked secret: %s", lb.String())
	}
}

func TestU5Fix2ReconnectWaitsOpMuWithContextCancel(t *testing.T) {
	m := &Manager{ConfigPath: u5fixMCPConfigFile(t, map[string]any{
		"openviking": map[string]any{"url": "http://127.0.0.1:1/mcp", "startupTimeoutSec": 5},
	})}
	m.opMu.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(func() { m.opMu.Unlock() }) }
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.Reconnect(ctx, "openviking")
	}()

	select {
	case <-done:
		unlock()
	case <-time.After(1200 * time.Millisecond):
		unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("Reconnect never returned even after opMu released")
		}
		t.Errorf("Reconnect blocked on opMu past its ctx deadline (still waiting after 1.2s with 150ms ctx)")
	}
}
