package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/nodechild"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func u5NewBareServer(t *testing.T, home, dataDir string) *Server {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("ALMA_PLUGINS_DIR", filepath.Join(t.TempDir(), "plugins"))
	t.Setenv("ALMA_WECOM_BOT_WS_URL", "ws://127.0.0.1:1/never-dial-in-this-test")
	if err := os.MkdirAll(filepath.Join(home, ".config", "alma"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := schema.Migrate(context.Background(), filepath.Join(dataDir, store.DBFile)); err != nil {
		t.Fatalf("schema.Migrate: %v", err)
	}
	s := New(Config{
		DataDir:    dataDir,
		PublicPort: 0,
		Child:      nodechild.Config{Lazy: true},
	})
	t.Cleanup(func() {
		if s.MCP != nil {
			s.MCP.StopAll()
		}
		if db := s.DB(); db != nil {
			_ = db.Close()
		}
	})
	s.openDB()
	s.markStartupDone(true)
	return s
}

func u5Serve(s *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	rt := s.Registry.Lookup(req)
	if rt == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"route not registered in Go registry"}`))
		return w
	}
	if err := rt.Handler(w, req, []byte(body), false); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(err.Error()))
	}
	return w
}

func TestU5WecomGoRoutesAndChatsendOnRealServer(t *testing.T) {
	home, dataDir := t.TempDir(), t.TempDir()
	s := u5NewBareServer(t, home, dataDir)

	stW := u5Serve(s, http.MethodGet, "/api/wecom/status", "")
	if stW.Code != http.StatusOK {
		t.Fatalf("GET /api/wecom/status on Go server = HTTP %d body=%s, want 200 status JSON from wecom.Service", stW.Code, strings.TrimSpace(stW.Body.String()))
	}
	var st map[string]any
	if err := json.Unmarshal(stW.Body.Bytes(), &st); err != nil || st["state"] != "stopped" {
		t.Errorf("initial wecom status = %s, want state stopped", stW.Body.String())
	}

	for _, tc := range [][2]string{
		{"/api/chat/A205820/send-text", `{"text":"ping from u5","platform":"wecom"}`},
		{"/api/chat/A205820/send-document", `{"filePath":"/tmp/u5-report.pdf","caption":"cap","platform":"wecom"}`},
		{"/api/chat/A205820/send-photo", `{"filePath":"/tmp/u5-pic.png","platform":"wecom"}`},
		{"/api/chat/A205820/send-video", `{"filePath":"/tmp/u5-clip.mp4","platform":"wecom"}`},
	} {
		w := u5Serve(s, http.MethodPost, tc[0], tc[1])
		body := w.Body.String()
		if w.Code != http.StatusBadRequest || !strings.Contains(body, "WeCom") || strings.Contains(body, "Invalid chatId") {
			t.Errorf("%s with explicit wecom while bot disconnected = HTTP %d body=%s; want clean 400 WeCom not-connected (never Invalid chatId or Unknown platform)", tc[0], w.Code, strings.TrimSpace(body))
		}
	}

	// Mapping platform=wecom without explicit body platform also reaches WeCom branch.
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := s.DB().Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES ('th-u5-map', 't', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, created_at, updated_at) VALUES ('cm-u5-map', 'wecom', 'A205820', 'A205820', 'th-u5-map', 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	w := u5Serve(s, http.MethodPost, "/api/chat/A205820/send-text", `{"text":"mapping push"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "WeCom") {
		t.Errorf("wecom mapping send-text without explicit platform = HTTP %d body=%s, want WeCom not-connected 400 (not telegram Invalid chatId)", w.Code, strings.TrimSpace(w.Body.String()))
	}
}

func u5FakeMCPServer(t *testing.T, toolNames []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		w.Header().Set("Content-Type", "application/json")
		if msg.ID == nil || strings.HasPrefix(msg.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch msg.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": msg.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "u5-fake", "version": "1"},
				},
			})
		case "tools/list":
			tools := make([]map[string]any, 0, len(toolNames))
			for _, n := range toolNames {
				tools = append(tools, map[string]any{"name": n, "description": n, "inputSchema": map[string]any{"type": "object"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": tools}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestU5OpenVikingMCPDiscoveryReadOnlyAndDefaultRegistration(t *testing.T) {
	all18 := []string{
		"read", "find", "search", "grep", "list", "tree", "glob", "download", "session_history",
		"remember", "write", "edit", "rm", "mv", "add_resource", "add_skill", "find_mcp_tools", "invoke_mcp_tool",
	}
	mcpSrv := u5FakeMCPServer(t, all18)
	home, dataDir := t.TempDir(), t.TempDir()
	mcpJSON := `{"mcpServers":{"openviking":{"url":"` + mcpSrv.URL + `"},"other-srv":{"url":"` + mcpSrv.URL + `"}}}`
	if err := os.MkdirAll(filepath.Join(home, ".config", "alma"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "alma", "mcp.json"), []byte(mcpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	s := u5NewBareServer(t, home, dataDir)
	if s.MCP == nil {
		t.Fatal("s.MCP is nil")
	}
	s.MCP.Publish = nil // unit test: never publish MCP state to a live Node child
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s.MCP.Initialize(ctx)

	byName := map[string][]string{}
	for _, sv := range s.MCP.View().Servers {
		for _, tool := range sv.Tools {
			name, _ := tool.Val("name").(string)
			byName[sv.Name] = append(byName[sv.Name], name)
		}
	}
	sort.Strings(byName["openviking"])
	want9 := []string{"download", "find", "glob", "grep", "list", "read", "search", "session_history", "tree"}
	sort.Strings(want9)
	if strings.Join(byName["openviking"], ",") != strings.Join(want9, ",") {
		t.Errorf("openviking discovered tools = %v, want exactly 9 read-only %v (remember/write/edit/rm/mv/invoke_mcp_tool/find_mcp_tools/add_* must be excluded)", byName["openviking"], want9)
	}
	if len(byName["other-srv"]) != len(all18) {
		t.Errorf("non-openviking MCP server was filtered: got %d tools, want %d unfiltered", len(byName["other-srv"]), len(all18))
	}
}
