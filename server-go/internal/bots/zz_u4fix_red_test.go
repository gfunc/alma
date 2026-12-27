package bots

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

func u4fixBotOVClient(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	rawURL := os.Getenv("ALMA_TEST_OV_URL")
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if rawURL == "" || key == "" {
		t.Skip("ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Port() == "" || u.Port() == "1933" {
		t.Fatalf("unsafe OV URL %q", rawURL)
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return c, strings.TrimRight(rawURL, "/"), key, memscope.Paths{UserID: id.UserID}
}

func u4fixBotsCall(t *testing.T, r *router.Registry, method, target string, body any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	rt := r.Lookup(req)
	if rt == nil {
		return 404, map[string]any{"error": "route not found"}
	}
	err := rt.Handler(rec, req, raw, false)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if err != nil {
		return 599, map[string]any{"error": err.Error()}
	}
	return rec.Code, out
}

func TestU4FixBotsMemoryAndUserConvergeOVAndAuth(t *testing.T) {
	ovc, rawURL, key, paths := u4fixBotOVClient(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "alma-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	db, _ := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	writeSettings := func(baseURL, source string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"memory": map[string]any{
				"source": source,
				"openviking": map[string]any{
					"baseUrl":          baseURL,
					"apiKey":           key,
					"personaTimeoutMs": float64(800),
				},
			},
		})
		if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	writeSettings(rawURL, "openviking")

	configDir := filepath.Join(home, ".config", "alma")
	reg := NewRegistry(func() *sql.DB { return db }, configDir)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	botA, err := reg.CreateBot(ctx, CreateBotInput{Name: "U4FixBotAlpha"})
	if err != nil {
		t.Fatal(err)
	}
	botB, err := reg.CreateBot(ctx, CreateBotInput{Name: "U4FixBotBeta"})
	if err != nil {
		t.Fatal(err)
	}
	orch := NewOrchestrator(reg)
	t.Cleanup(func() { turnauth.Unregister(orch.Tokens); orch.Tokens.Clear() })

	r := router.New("")
	Register(r, RoutesDeps{Orchestrator: orch})

	scopeA := memscope.Scope{Kind: memscope.ScopeBot, BotID: botA.ID}
	scopeB := memscope.Scope{Kind: memscope.ScopeBot, BotID: botB.ID}
	memAURI, _ := paths.ArchiveFileURI(scopeA, "MEMORY.md")
	memBURI, _ := paths.ArchiveFileURI(scopeB, "MEMORY.md")
	userAURI, _ := paths.ArchiveFileURI(scopeA, "USER.md")
	rootA := strings.TrimSuffix(memAURI, "/MEMORY.md")
	rootB := strings.TrimSuffix(memBURI, "/MEMORY.md")
	t.Cleanup(func() {
		_ = ovc.DeleteFile(context.Background(), rootA, true)
		_ = ovc.DeleteFile(context.Background(), rootB, true)
	})
	_ = userAURI

	t.Run("GET bot memory reads OV authority and PUT writes OV visible to LoadOV only for bot A", func(t *testing.T) {
		if _, err := ovc.WriteFile(ctx, memAURI, "DIRECT_OV_BOT_A_MEM_CONTENT long enough\n", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		idAPath := "/api/bots/" + url.PathEscape(botA.ID)
		st, out := u4fixBotsCall(t, r, http.MethodGet, idAPath+"/memory", nil, nil)
		if st != 200 || out["memory"] != "DIRECT_OV_BOT_A_MEM_CONTENT long enough\n" {
			t.Errorf("GET /api/bots/:id/memory in OV mode did not return OV MEMORY.md content: st=%d out=%v", st, out)
		}
		if out["memoryPath"] == nil || out["dir"] == nil {
			t.Errorf("GET bot memory must keep dir and memoryPath response keys: %v", out)
		}

		newMem := "API_WRITTEN_BOT_A_OV_MEMORY line body\n"
		st, out = u4fixBotsCall(t, r, http.MethodPut, idAPath+"/memory", map[string]any{"content": newMem}, nil)
		if st != 200 || out["memory"] != newMem {
			t.Errorf("PUT /api/bots/:id/memory OV write response wrong: st=%d out=%v", st, out)
		}
		fc, found, rerr := ovc.ReadFile(ctx, memAURI)
		if rerr != nil || !found || fc.Content != newMem {
			t.Errorf("PUT bot memory did not write OV archive file: found=%v err=%v content=%q", found, rerr, fc.Content)
		}
		localLegacy := filepath.Join(reg.MemoryDir(botA), "MEMORY.md")
		if b, err := os.ReadFile(localLegacy); err == nil && string(b) == newMem {
			t.Error("OV mode bot MEMORY.md write also wrote legacy local MEMORY.md")
		}

		pDeps := func() persona.OVDeps {
			return persona.OVDeps{Reader: persona.NewOVBatchReader(ovc), Paths: paths, Timeout: 3 * time.Second, CacheDir: t.TempDir()}
		}
		lA, errA := persona.LoadOV(ctx, persona.Request{BotID: botA.ID, MemoryDir: reg.MemoryDir(botA), Today: "2026-12-27", Yesterday: "2026-12-26"}, pDeps())
		if errA != nil || lA.Degraded || lA.Context == nil || !strings.Contains(lA.Context.FileMemoryContext, "API_WRITTEN_BOT_A_OV_MEMORY") {
			t.Errorf("LoadOV bot A must see bot A OV MEMORY.md write: err=%v degraded=%v ctx=%+v", errA, lA.Degraded, lA.Context)
		}
		lB, errB := persona.LoadOV(ctx, persona.Request{BotID: botB.ID, MemoryDir: reg.MemoryDir(botB), Today: "2026-12-27", Yesterday: "2026-12-26"}, pDeps())
		if errB != nil || lB.Context == nil || strings.Contains(lB.Context.FileMemoryContext, "API_WRITTEN_BOT_A_OV_MEMORY") {
			t.Errorf("LoadOV bot B must NOT see bot A OV MEMORY.md: err=%v ctx=%+v", errB, lB.Context)
		}
	})

	t.Run("bot USER.md GET detail user and PUT user converge OV while user-only enforced", func(t *testing.T) {
		idAPath := "/api/bots/" + url.PathEscape(botA.ID)
		if _, err := ovc.WriteFile(ctx, userAURI, "DIRECT_OV_BOT_USER_CONTENT", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		st, detail := u4fixBotsCall(t, r, http.MethodGet, idAPath, nil, nil)
		if st != 200 || detail["user"] != "DIRECT_OV_BOT_USER_CONTENT" {
			t.Errorf("GET /api/bots/:id user field must come from OV in OV mode: st=%d user=%v", st, detail["user"])
		}
		st, uout := u4fixBotsCall(t, r, http.MethodGet, idAPath+"/user", nil, nil)
		if st != 200 || uout["content"] != "DIRECT_OV_BOT_USER_CONTENT" {
			t.Errorf("GET /api/bots/:id/user must return 200 content from OV: st=%d out=%v", st, uout)
		}

		st, uput := u4fixBotsCall(t, r, http.MethodPut, idAPath+"/user", map[string]any{"content": "HOST_SET_BOT_USER_V2"}, nil)
		if st != 200 || uput["content"] != "HOST_SET_BOT_USER_V2" || uput["botId"] != botA.ID {
			t.Errorf("PUT /api/bots/:id/user OV response contract wrong: st=%d out=%v", st, uput)
		}
		ufc, ufound, _ := ovc.ReadFile(ctx, userAURI)
		if !ufound || ufc.Content != "HOST_SET_BOT_USER_V2" {
			t.Errorf("PUT bot user did not write bot OV USER.md URI: found=%v content=%q", ufound, ufc.Content)
		}

		tokA := orch.Tokens.Issue(TurnTokenIdentity{BotID: botA.ID, ThreadID: "tA"})
		stTool, _ := u4fixBotsCall(t, r, http.MethodPut, idAPath+"/user", map[string]any{"content": "tool user spoof"}, map[string]string{"X-Alma-Turn-Token": tokA})
		if stTool != 403 {
			t.Errorf("bot token PUT own /user must be 403 requireUserAction even in OV mode, got %d", stTool)
		}
		tokB := orch.Tokens.Issue(TurnTokenIdentity{BotID: botB.ID, ThreadID: "tB"})
		stCross, _ := u4fixBotsCall(t, r, http.MethodPut, idAPath+"/memory", map[string]any{"content": "cross bot"}, map[string]string{"X-Alma-Turn-Token": tokB})
		if stCross != 403 {
			t.Errorf("bot B token PUT bot A memory must be 403, got %d", stCross)
		}
		stOwnMem, ownOut := u4fixBotsCall(t, r, http.MethodPut, idAPath+"/memory", map[string]any{"content": "BOT_A_TOOL_OWN_MEM_OK\n"}, map[string]string{"X-Alma-Turn-Token": tokA, "X-Alma-Tool-Call-Id": "tc-own"})
		if stOwnMem != 200 || ownOut["memory"] != "BOT_A_TOOL_OWN_MEM_OK\n" {
			t.Errorf("bot A token PUT own /memory must succeed in OV mode: st=%d out=%v", stOwnMem, ownOut)
		}
	})

	t.Run("OV write error returns clean JSON error and never touches local file", func(t *testing.T) {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			raw, _ := io.ReadAll(req.Body)
			if req.Method == http.MethodPost && (strings.HasSuffix(req.URL.Path, "/api/v1/content/write") || strings.HasSuffix(req.URL.Path, "/api/v1/content/batch-write")) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(500)
				_, _ = io.WriteString(w, `{"status":"error","error":{"code":"BOT_MEM_OV_500"}}`)
				return
			}
			upReq, _ := http.NewRequestWithContext(req.Context(), req.Method, strings.TrimRight(rawURL, "/")+req.URL.RequestURI(), bytes.NewReader(raw))
			for k, vs := range req.Header {
				if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
					continue
				}
				for _, v := range vs {
					upReq.Header.Add(k, v)
				}
			}
			resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(upReq)
			if err != nil {
				w.WriteHeader(502)
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(b)
		}))
		t.Cleanup(proxy.Close)
		writeSettings(proxy.URL, "openviking")
		defer writeSettings(rawURL, "openviking")

		beforeFC, _, _ := ovc.ReadFile(ctx, memAURI)
		localMemPath := filepath.Join(reg.MemoryDir(botA), "MEMORY.md")
		_ = os.Remove(localMemPath)

		st, out := u4fixBotsCall(t, r, http.MethodPut, "/api/bots/"+url.PathEscape(botA.ID)+"/memory",
			map[string]any{"content": "MUST_NOT_LAND_ON_OV_500"}, nil)
		if st != 502 && st != 503 && st != 409 {
			t.Fatalf("bot memory OV 500 must return clean 502/503/409 JSON error, got %d out=%v", st, out)
		}
		if out["error"] == nil {
			t.Fatalf("bot memory OV error response missing error key: %v", out)
		}
		afterFC, _, _ := ovc.ReadFile(ctx, memAURI)
		if afterFC.Content != beforeFC.Content {
			t.Fatal("OV 500 changed OV MEMORY.md content")
		}
		if b, err := os.ReadFile(localMemPath); err == nil && strings.Contains(string(b), "MUST_NOT_LAND_ON_OV_500") {
			t.Fatal("failed OV bot memory write wrote failed bytes into local file")
		}
	})
}
