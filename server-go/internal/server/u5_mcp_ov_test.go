package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/mcpclient"
)

func u5OVEnv(t *testing.T) (string, string) {
	t.Helper()
	ovURL, ovKey := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_URL")), strings.TrimSpace(os.Getenv("ALMA_TEST_OV_API_KEY"))
	if envFile := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_ENV_FILE")); envFile != "" && (ovURL == "" || ovKey == "") {
		if b, err := os.ReadFile(envFile); err == nil {
			for _, ln := range strings.Split(string(b), "\n") {
				k, v, ok := strings.Cut(strings.TrimSpace(ln), "=")
				if !ok {
					continue
				}
				if k == "ALMA_TEST_OV_URL" && ovURL == "" {
					ovURL = v
				}
				if k == "ALMA_TEST_OV_API_KEY" && ovKey == "" {
					ovKey = v
				}
			}
		}
	}
	if ovURL == "" || ovKey == "" {
		t.Skip("set ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY for real OV /mcp test")
	}
	if strings.HasSuffix(strings.TrimRight(ovURL, "/"), ":1933") {
		t.Fatalf("refusing production OV %s", ovURL)
	}
	return strings.TrimRight(ovURL, "/"), ovKey
}

func TestU5OpenVikingDefaultMCPRealContainerReadOnlyDiscovery(t *testing.T) {
	ovURL, ovKey := u5OVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	mcpPath := filepath.Join(home, ".config", "alma", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
		t.Fatal(err)
	}
	initialMCP := []byte(`{"mcpServers":{}}`)
	if err := os.WriteFile(mcpPath, initialMCP, 0o600); err != nil {
		t.Fatal(err)
	}

	s := u5NewBareServer(t, home, dataDir)
	if s.MCP == nil {
		t.Fatal("s.MCP nil")
	}
	s.MCP.Publish = nil
	settingsB, _ := json.Marshal(map[string]any{
		"memory": map[string]any{"openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}},
	})
	if _, err := s.DB().Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(settingsB)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s.MCP.Initialize(ctx)

	ovTools := func() []string {
		for _, sv := range s.MCP.View().Servers {
			if sv.Name != "openviking" {
				continue
			}
			var names []string
			for _, tl := range sv.Tools {
				n, _ := tl.Val("name").(string)
				names = append(names, n)
			}
			sort.Strings(names)
			return names
		}
		return nil
	}
	want9 := []string{"download", "find", "glob", "grep", "list", "read", "search", "session_history", "tree"}
	got := ovTools()
	if strings.Join(got, ",") != strings.Join(want9, ",") {
		t.Fatalf("real OV /mcp discovered tools after filter = %v, want exactly %v (write/remember/meta tools excluded)", got, want9)
	}
	// Explicit tool keys derived from discovery cannot name excluded write/meta tools either.
	toolIDs := map[string]bool{}
	for _, n := range got {
		toolIDs[mcpclient.ToolID("openviking", n)] = true
	}
	for _, banned := range []string{"remember", "write", "edit", "rm", "mv", "add_resource", "add_skill", "find_mcp_tools", "invoke_mcp_tool"} {
		if toolIDs["openviking__"+banned] {
			t.Errorf("excluded tool key openviking__%s present after discovery filter", banned)
		}
	}
	if !u5Poll(2*time.Second, func() bool {
		for _, sv := range s.MCP.View().Servers {
			if sv.Name == "openviking" && sv.Initialized {
				return true
			}
		}
		return false
	}) {
		t.Fatal("openviking MCP server not marked initialized against real OV container")
	}

	afterMCP, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterMCP, initialMCP) {
		t.Errorf("mcp.json was modified on disk by default registration: %s, want unchanged %s", afterMCP, initialMCP)
	}
	if strings.Contains(string(afterMCP), ovKey) {
		t.Error("API key leaked into mcp.json on disk")
	}

	// Reconnect keeps default entry and discovery filter.
	if ok, msg := s.MCP.Reconnect(ctx, "openviking"); !ok {
		t.Fatalf("Reconnect openviking failed: %s", msg)
	}
	if got = ovTools(); strings.Join(got, ",") != strings.Join(want9, ",") {
		t.Errorf("after Reconnect tools = %v, want 9 read-only tools", got)
	}
}

func TestU5MergeOpenVikingMCPNonDestructiveAndFilterHelper(t *testing.T) {
	ovURL, ovKey := u5OVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	s := u5NewBareServer(t, home, dataDir)

	other := jsonx.NewObject()
	other.Set("url", "http://127.0.0.1:1/other-mcp")
	prevOV := jsonx.NewObject()
	prevOV.Set("startupTimeoutSec", 33.0)
	servers := jsonx.NewObject()
	servers.Set("other-srv", other)
	servers.Set("openviking", prevOV)

	// Seed settings with explicit apiKey so entry is merged in memory.
	b, _ := json.Marshal(map[string]any{"memory": map[string]any{"openviking": map[string]any{"baseUrl": ovURL + "/", "apiKey": ovKey}}})
	if _, err := s.DB().Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b)); err != nil {
		t.Fatal(err)
	}

	merged := s.mergeOpenVikingMCPServer(servers)
	if merged.Val("other-srv") != other {
		t.Error("other MCP server entry must be preserved by reference without modification")
	}
	if prevOV.Has("headers") {
		t.Error("mergeOpenVikingMCPServer mutated caller's original openviking entry")
	}
	gotOV, _ := jsonx.AsObject(merged.Val("openviking"))
	if gotOV == nil || gotOV.Val("url") != ovURL+"/mcp" || gotOV.Val("startupTimeoutSec") != 33.0 {
		t.Fatalf("merged openviking entry = %s, want url %s/mcp and preserved startupTimeoutSec 33", jsonx.MarshalString(merged.Val("openviking")), ovURL)
	}
	h, _ := jsonx.AsObject(gotOV.Val("headers"))
	if h == nil || h.Val("X-API-Key") != ovKey {
		t.Errorf("merged X-API-Key header not set from settings")
	}

	// Missing apiKey: no default openviking entry injected (never points to default 1933).
	b2, _ := json.Marshal(map[string]any{"memory": map[string]any{"openviking": map[string]any{"baseUrl": ovURL, "apiKey": ""}}})
	if _, err := s.DB().Exec(`UPDATE app_settings SET settings_data = ? WHERE id = 'default'`, string(b2)); err != nil {
		t.Fatal(err)
	}
	emptyIn := jsonx.NewObject()
	if out := s.mergeOpenVikingMCPServer(emptyIn); out.Has("openviking") {
		t.Errorf("missing apiKey must not inject openviking MCP entry: %s", jsonx.MarshalString(out))
	}

	// Pure filter closure semantics.
	var objs []*jsonx.Object
	for _, n := range []string{"read", "remember", "write", "invoke_mcp_tool", "search", "ls", "session_history"} {
		o := jsonx.NewObject()
		o.Set("name", n)
		o.Set("inputSchema", jsonx.NewObject())
		objs = append(objs, o)
	}
	if got := filterOpenVikingMCPToolObjects("other-server", objs); len(got) != len(objs) {
		t.Errorf("non-openviking tools filtered: %d", len(got))
	}
	got := filterOpenVikingMCPToolObjects("openviking", objs)
	var names []string
	for _, o := range got {
		names = append(names, o.Val("name").(string))
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "read,search,session_history" || got[0].Val("inputSchema") == nil {
		t.Errorf("filterOpenVikingMCPToolObjects = %v, want [read search session_history] preserving schemas", names)
	}
}
