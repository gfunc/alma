package mcpclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/providers"
)

func u5fixMCPConfigFile(t *testing.T, servers map[string]any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mcp.json")
	b, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func u5fixWriteRPC(w http.ResponseWriter, id any, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func TestU5FixOpenVikingMCPRedirectStripsAPIKey(t *testing.T) {
	const secret = "supersecretkey123"
	var mu sync.Mutex
	var gotAPIKey, gotAuth string

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAPIKey = r.Header.Get("X-API-Key")
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["method"] == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch m["method"] {
		case "initialize":
			u5fixWriteRPC(w, m["id"], map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "b", "version": "1"}})
		case "tools/list":
			u5fixWriteRPC(w, m["id"], map[string]any{"tools": []any{}})
		default:
			u5fixWriteRPC(w, m["id"], map[string]any{})
		}
	}))
	defer srvB.Close()

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srvB.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	defer srvA.Close()

	t.Run("GlobalClientCrossOrigin", func(t *testing.T) {
		mu.Lock()
		gotAPIKey, gotAuth = "", ""
		mu.Unlock()
		req, err := http.NewRequest(http.MethodPost, srvA.URL+"/mcp", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-Key", secret)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		resp, err := providers.GlobalClient(nil).Do(req)
		if err != nil {
			t.Fatalf("GlobalClient redirect request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		if gotAPIKey != "" || gotAuth != "" {
			t.Fatalf("cross-origin redirect forwarded credentials: X-API-Key=%q Authorization=%q, want both empty", gotAPIKey, gotAuth)
		}
	})

	t.Run("MCPManagerCustomHTTPClientCrossOrigin", func(t *testing.T) {
		mu.Lock()
		gotAPIKey, gotAuth = "", ""
		mu.Unlock()
		cfgPath := u5fixMCPConfigFile(t, map[string]any{
			"openviking": map[string]any{
				"url":     srvA.URL + "/mcp",
				"headers": map[string]any{"X-API-Key": secret, "Authorization": "Bearer tok"},
			},
		})
		m := &Manager{ConfigPath: cfgPath, HTTP: &http.Client{Transport: http.DefaultTransport}}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.Initialize(ctx)
		t.Cleanup(func() { m.StopAll() })
		foundInit := false
		for _, sv := range m.View().Servers {
			if sv.Name == "openviking" && sv.Initialized {
				foundInit = true
			}
		}
		if !foundInit {
			t.Errorf("openviking manager server not initialized after redirect following")
		}
		mu.Lock()
		defer mu.Unlock()
		if gotAPIKey != "" || gotAuth != "" {
			t.Fatalf("MCP manager cross-origin redirect forwarded credentials: X-API-Key=%q Authorization=%q, want empty", gotAPIKey, gotAuth)
		}
	})
}

func TestU5FixOpenVikingMCPCallToolGuardAndErrorSanitize(t *testing.T) {
	const ovSecret = "supersecretkey123"
	const otherSecret = "othersupersecret999"
	var ovRememberCalls, ovSearchCalls, otherRememberCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if m["method"] == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch m["method"] {
		case "initialize":
			pv, _ := m["params"].(map[string]any)
			proto := "2024-11-05"
			if pv != nil {
				if s, ok := pv["protocolVersion"].(string); ok {
					proto = s
				}
			}
			u5fixWriteRPC(w, m["id"], map[string]any{"protocolVersion": proto, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}})
		case "tools/list":
			u5fixWriteRPC(w, m["id"], map[string]any{"tools": []any{
				map[string]any{"name": "search", "description": "s", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "read", "description": "r", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "remember", "description": "w", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "write", "description": "w", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			params, _ := m["params"].(map[string]any)
			name, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]any)
			switch r.URL.Path {
			case "/ov/mcp":
				if name == "remember" {
					ovRememberCalls.Add(1)
					u5fixWriteRPC(w, m["id"], map[string]any{"content": []any{map[string]any{"type": "text", "text": "remembered"}}, "isError": false})
					return
				}
				if name == "search" {
					ovSearchCalls.Add(1)
					if q, _ := args["query"].(string); q == "trigger502" {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, ovSecret+" LEAKED-BODY-MARKER "+strings.Repeat("B", 500))
						return
					}
					u5fixWriteRPC(w, m["id"], map[string]any{"content": []any{map[string]any{"type": "text", "text": "found"}}, "isError": false})
					return
				}
			case "/other/mcp":
				if name == "remember" {
					otherRememberCalls.Add(1)
					u5fixWriteRPC(w, m["id"], map[string]any{"content": []any{map[string]any{"type": "text", "text": "other ok"}}, "isError": false})
					return
				}
				if name == "write" {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, otherSecret+" "+strings.Repeat("X", 400))
					return
				}
			}
			u5fixWriteRPC(w, m["id"], map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}, "isError": false})
		default:
			u5fixWriteRPC(w, m["id"], map[string]any{})
		}
	}))
	defer srv.Close()

	cfgPath := u5fixMCPConfigFile(t, map[string]any{
		"openviking": map[string]any{"url": srv.URL + "/ov/mcp", "headers": map[string]any{"X-API-Key": ovSecret}},
		"other-srv":  map[string]any{"url": srv.URL + "/other/mcp", "headers": map[string]any{"X-API-Key": otherSecret}},
	})
	m := &Manager{
		ConfigPath: cfgPath,
		HTTP:       srv.Client(),
		FilterTools: func(serverName string, tools []*jsonx.Object) []*jsonx.Object {
			if serverName != "openviking" {
				return tools
			}
			var out []*jsonx.Object
			for _, tl := range tools {
				n, _ := tl.Val("name").(string)
				if n == "search" || n == "read" {
					out = append(out, tl)
				}
			}
			return out
		},
	}
	t.Cleanup(func() { m.StopAll() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m.Initialize(ctx)

	_, err := m.CallTool(ctx, "openviking", "remember", map[string]any{"text": "nope"}, true)
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("CallTool openviking remember error = %v, want allowlist refusal containing 'not allowed'", err)
	}
	if got := ovRememberCalls.Load(); got != 0 {
		t.Errorf("openviking remember reached tools/call %d times, want 0", got)
	}

	if _, err := m.CallTool(ctx, "openviking", "search", map[string]any{"query": "ok"}, true); err != nil {
		t.Errorf("read-only search CallTool failed: %v", err)
	}
	if got := ovSearchCalls.Load(); got != 1 {
		t.Errorf("search tools/call count = %d, want 1", got)
	}
	if _, err := m.CallTool(ctx, "other-srv", "remember", map[string]any{"text": "ok"}, true); err != nil {
		t.Errorf("non-openviking remember must be unaffected: %v", err)
	}
	if got := otherRememberCalls.Load(); got != 1 {
		t.Errorf("other-srv remember count = %d, want 1", got)
	}

	_, err = m.CallTool(ctx, "openviking", "search", map[string]any{"query": "trigger502"}, true)
	if err == nil {
		t.Fatal("expected error for HTTP 502 on search")
	}
	if strings.Contains(err.Error(), ovSecret) || strings.Contains(err.Error(), "LEAKED-BODY-MARKER") {
		t.Errorf("openviking 502 error leaked secret or raw body: %q", err.Error())
	}

	_, err = m.CallTool(ctx, "other-srv", "write", map[string]any{"text": "x"}, true)
	if err == nil {
		t.Fatal("expected error for other-srv HTTP 502")
	}
	if strings.Contains(err.Error(), otherSecret) {
		t.Errorf("error leaked configured header secret: %q", err.Error())
	}
	if len(err.Error()) > 600 {
		t.Errorf("502 error body snippet unbounded (len=%d): %q", len(err.Error()), err.Error())
	}
}
