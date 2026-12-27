package mcpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

func TestU5ManagerFilterToolsHookAtDiscovery(t *testing.T) {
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
					"serverInfo":      map[string]any{"name": "u5-mcp", "version": "1"},
				},
			})
		case "tools/list":
			tools := []map[string]any{
				{"name": "read", "inputSchema": map[string]any{"type": "object"}},
				{"name": "remember", "inputSchema": map[string]any{"type": "object"}},
				{"name": "write", "inputSchema": map[string]any{"type": "object"}},
				{"name": "search", "inputSchema": map[string]any{"type": "object"}},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": tools}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	cfg := `{"mcpServers":{"openviking":{"url":"` + srv.URL + `"},"other":{"url":"` + srv.URL + `"}}}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seenNames []string
	m := &Manager{
		ConfigPath: cfgPath,
		HTTP:       srv.Client(),
		FilterTools: func(serverName string, tools []*jsonx.Object) []*jsonx.Object {
			mu.Lock()
			seenNames = append(seenNames, serverName)
			mu.Unlock()
			if serverName != "openviking" {
				return tools
			}
			var out []*jsonx.Object
			for _, t := range tools {
				n, _ := t.Val("name").(string)
				if n == "read" || n == "search" {
					out = append(out, t)
				}
			}
			return out
		},
	}
	t.Cleanup(func() { m.StopAll() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m.Initialize(ctx)

	check := func(stage string) {
		t.Helper()
		var ovTools, otherTools []string
		for _, sv := range m.View().Servers {
			for _, tl := range sv.Tools {
				n, _ := tl.Val("name").(string)
				if sv.Name == "openviking" {
					ovTools = append(ovTools, n)
				}
				if sv.Name == "other" {
					otherTools = append(otherTools, n)
				}
			}
		}
		sort.Strings(ovTools)
		sort.Strings(otherTools)
		if strings.Join(ovTools, ",") != "read,search" {
			t.Fatalf("%s openviking tools = %v, want [read search]", stage, ovTools)
		}
		if len(otherTools) != 4 {
			t.Fatalf("%s other server tools = %v, want unfiltered 4 tools", stage, otherTools)
		}
	}
	check("Initialize")
	if err := m.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	check("Refresh")
	if ok, msg := m.Reconnect(ctx, "openviking"); !ok {
		t.Fatalf("Reconnect openviking failed: %s", msg)
	}
	check("Reconnect")
	mu.Lock()
	if len(seenNames) < 3 {
		t.Errorf("FilterTools hook called %d times, want >=3", len(seenNames))
	}
	mu.Unlock()
}
