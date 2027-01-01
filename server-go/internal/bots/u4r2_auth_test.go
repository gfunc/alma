package bots

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

func u4r2BotReq(t *testing.T, r *router.Registry, method, target string, body any, headers map[string]string) (int, string) {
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
	rt := r.Lookup(req)
	if rt == nil {
		return 404, `{"error":"route not found"}`
	}
	rec := httptest.NewRecorder()
	var passBody []byte
	if rt.WantBody {
		passBody = raw
	}
	err := rt.Handler(rec, req, passBody, false)
	if err != nil {
		if errors.Is(err, httpx.ErrDefer) {
			return 599, `{"error":"deferred"}`
		}
		return 500, `{"error":` + string(mustJSONQuote(err.Error())) + `}`
	}
	return rec.Code, rec.Body.String()
}

func mustJSONQuote(s string) []byte {
	b, _ := json.Marshal(s)
	return b
}

func TestU4R2BotArchiveReadAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "alma-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	db, dir := migratedDB(t)
	reg := NewRegistry(func() *sql.DB { return db }, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = reg.EnsureDefaultBot(ctx, "th_u4r2_main")

	botA, err := reg.CreateBot(ctx, CreateBotInput{Name: "U4R2BotAlpha"})
	if err != nil {
		t.Fatal(err)
	}
	botB, err := reg.CreateBot(ctx, CreateBotInput{Name: "U4R2BotBeta"})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.WriteUser(botA, "BOT_A_USER_SECRET_R2\n"); err != nil {
		t.Fatal(err)
	}
	if err := reg.WriteUser(botB, "BOT_B_USER_SECRET_R2\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(reg.MemoryDir(botA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(reg.MemoryDir(botB), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reg.MemoryDir(botA), "MEMORY.md"), []byte("BOT_A_MEM_SECRET_R2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reg.MemoryDir(botB), "MEMORY.md"), []byte("BOT_B_MEM_SECRET_R2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	orch := NewOrchestrator(reg)
	t.Cleanup(func() { turnauth.Unregister(orch.Tokens); orch.Tokens.Clear() })
	tokA := orch.Tokens.Issue(TurnTokenIdentity{BotID: botA.ID, ThreadID: "th_bot_a_r2"})
	r := router.New("")
	Register(r, RoutesDeps{
		Orchestrator: orch,
		ThreadBot: func(_ context.Context, tid string) (string, bool, bool) {
			if tid == "th_plain_default_r2" {
				return "", false, true
			}
			if tid == "th_bot_b_room_r2" {
				return botB.ID, true, true
			}
			return "", false, false
		},
	})

	bPath := "/api/bots/" + botB.ID
	aPath := "/api/bots/" + botA.ID
	tokHdrA := map[string]string{"X-Alma-Turn-Token": tokA, "X-Alma-Tool-Call-Id": "tc-r2-a"}

	st, body := u4r2BotReq(t, r, "GET", bPath+"/user", nil, tokHdrA)
	if st != 403 || strings.Contains(body, "BOT_B_USER_SECRET_R2") {
		t.Errorf("bot A token GET bot B user must be 403 without B marker, got st=%d body=%s", st, body)
	}
	st, body = u4r2BotReq(t, r, "GET", bPath+"/memory", nil, tokHdrA)
	if st != 403 || strings.Contains(body, "BOT_B_MEM_SECRET_R2") {
		t.Errorf("bot A token GET bot B memory must be 403 without B marker, got st=%d body=%s", st, body)
	}

	forged := map[string]string{"X-Alma-Turn-Token": "forged-turn-token-u4r2-deadbeef", "X-Alma-Tool-Call-Id": "tc-forged"}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", bPath + "/user", nil},
		{"GET", bPath + "/memory", nil},
		{"PUT", bPath + "/user", map[string]any{"content": "forged write"}},
		{"PUT", bPath + "/memory", map[string]any{"content": "forged write"}},
	} {
		st, body = u4r2BotReq(t, r, tc.method, tc.path, tc.body, forged)
		if st != 401 {
			t.Errorf("forged token %s %s must be 401, got st=%d body=%s", tc.method, tc.path, st, body)
		}
		if strings.Contains(body, "BOT_B_USER_SECRET_R2") || strings.Contains(body, "BOT_B_MEM_SECRET_R2") {
			t.Errorf("forged token %s %s leaked bot B content: %s", tc.method, tc.path, body)
		}
	}

	// Body turnToken on PUT user/memory must also be verified and rejected 401 when forged.
	st, body = u4r2BotReq(t, r, "PUT", bPath+"/memory", map[string]any{"content": "x", "turnToken": "forged-body-token-r2"}, nil)
	if st != 401 {
		t.Errorf("forged body turnToken PUT memory must be 401, got st=%d body=%s", st, body)
	}

	st, body = u4r2BotReq(t, r, "PUT", bPath+"/memory", map[string]any{"content": "hijack"}, tokHdrA)
	if st != 403 {
		t.Errorf("bot A token PUT bot B memory must be 403, got st=%d body=%s", st, body)
	}
	st, body = u4r2BotReq(t, r, "PUT", bPath+"/user", map[string]any{"content": "x"}, tokHdrA)
	if st != 403 {
		t.Errorf("bot A token PUT bot B user (user-only) must be 403 after token verified, got st=%d body=%s", st, body)
	}

	// Tool call with only tool-call-id and non-plain thread must be 401, not anonymous.
	st, body = u4r2BotReq(t, r, "GET", bPath+"/user", nil, map[string]string{"X-Alma-Tool-Call-Id": "tc-no-token", "X-Alma-Thread-Id": "th_bot_b_room_r2"})
	if st != 401 || strings.Contains(body, "BOT_B_USER_SECRET_R2") {
		t.Errorf("tokenless non-plain tool GET bot B user must be 401 without leak, got st=%d body=%s", st, body)
	}
	// Tokenless plainChat tool is default Alma scope and cannot read custom bot B.
	st, body = u4r2BotReq(t, r, "GET", bPath+"/user", nil, map[string]string{"X-Alma-Tool-Call-Id": "tc-plain", "X-Alma-Thread-Id": "th_plain_default_r2"})
	if st != 403 || strings.Contains(body, "BOT_B_USER_SECRET_R2") {
		t.Errorf("plainChat default tool GET custom bot B user must be 403, got st=%d body=%s", st, body)
	}

	st, body = u4r2BotReq(t, r, "GET", aPath+"/memory", nil, tokHdrA)
	if st != 200 || !strings.Contains(body, "BOT_A_MEM_SECRET_R2") {
		t.Errorf("bot A token GET own memory must be 200 with A memory, got st=%d body=%s", st, body)
	}
	st, body = u4r2BotReq(t, r, "GET", bPath+"/user", nil, nil)
	if st != 200 || !strings.Contains(body, "BOT_B_USER_SECRET_R2") {
		t.Errorf("host no-token GET bot B user must be 200 with content, got st=%d body=%s", st, body)
	}
	st, body = u4r2BotReq(t, r, "GET", bPath+"/memory", nil, nil)
	if st != 200 || !strings.Contains(body, "BOT_B_MEM_SECRET_R2") {
		t.Errorf("host no-token GET bot B memory must be 200 with content, got st=%d body=%s", st, body)
	}

	st, body = u4r2BotReq(t, r, "GET", bPath, nil, tokHdrA)
	if st != 200 {
		t.Errorf("bot A token GET bot B detail status = %d body=%s", st, body)
	}
	var detail map[string]any
	_ = json.Unmarshal([]byte(body), &detail)
	if _, hasUser := detail["user"]; hasUser || strings.Contains(body, "BOT_B_USER_SECRET_R2") {
		t.Errorf("bot A token botDetail for bot B must omit user and not contain B USER.md, got body=%s", body)
	}
}

func TestU4R2BotUserOVErrorNoStale200(t *testing.T) {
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

	var failRead atomic.Int32
	up := &http.Client{Timeout: 10 * time.Second}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		if failRead.Load() == 1 && strings.Contains(req.URL.Path, "content/read") {
			b, _ := json.Marshal(map[string]any{
				"status": "error",
				"error":  map[string]any{"code": "OV_INJECTED_READ_FAIL", "message": "injected read failure for u4r2"},
			})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(502)
			_, _ = w.Write(b)
			return
		}
		upReq, err := http.NewRequestWithContext(req.Context(), req.Method, strings.TrimRight(rawURL, "/")+req.URL.RequestURI(), bytes.NewReader(raw))
		if err != nil {
			w.WriteHeader(502)
			return
		}
		for k, vs := range req.Header {
			lk := strings.ToLower(k)
			if lk == "host" || lk == "content-length" {
				continue
			}
			for _, v := range vs {
				upReq.Header.Add(k, v)
			}
		}
		resp, err := up.Do(upReq)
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

	settings := map[string]any{
		"memory": map[string]any{
			"source": "openviking",
			"openviking": map[string]any{
				"baseUrl":          proxy.URL,
				"apiKey":           key,
				"personaTimeoutMs": 800,
			},
		},
	}
	sb, _ := json.Marshal(settings)
	if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(sb)); err != nil {
		t.Fatal(err)
	}

	configDir := filepath.Join(home, ".config", "alma")
	reg := NewRegistry(func() *sql.DB { return db }, configDir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	botB, err := reg.CreateBot(ctx, CreateBotInput{Name: "U4R2OVBotBeta"})
	if err != nil {
		t.Fatal(err)
	}
	scopeB := memscope.Scope{Kind: memscope.ScopeBot, BotID: botB.ID}
	uriB, err := paths.ArchiveFileURI(scopeB, "USER.md")
	if err != nil {
		t.Fatal(err)
	}
	rootURI := strings.TrimSuffix(uriB, "/USER.md")
	t.Cleanup(func() { _ = ovc.DeleteFile(context.Background(), rootURI, true) })
	if _, err := ovc.WriteFile(ctx, uriB, "OV_BOT_B_USER_HEALTHY_R2", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}

	orch := NewOrchestrator(reg)
	t.Cleanup(func() { turnauth.Unregister(orch.Tokens) })
	r := router.New("")
	Register(r, RoutesDeps{Orchestrator: orch})

	st, body := u4r2BotReq(t, r, "GET", "/api/bots/"+botB.ID+"/user", nil, nil)
	if st != 200 || !strings.Contains(body, "OV_BOT_B_USER_HEALTHY_R2") {
		t.Fatalf("healthy OV bot B user GET must return 200 OV content, got st=%d body=%s", st, body)
	}

	localMirror := filepath.Join(home, ".config", "alma", "bots", botB.ID, "USER.md")
	if err := os.MkdirAll(filepath.Dir(localMirror), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localMirror, []byte("STALE_LOCAL_BOT_B_SECRET_R2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	failRead.Store(1)

	st, body = u4r2BotReq(t, r, "GET", "/api/bots/"+botB.ID+"/user", nil, nil)
	if st == 200 || st == 0 {
		t.Errorf("OV read failure on bot user GET must not return HTTP 200, got st=%d body=%s", st, body)
	}
	if st != 502 && st != 503 {
		t.Errorf("OV read failure on bot user GET should be 502/503, got st=%d body=%s", st, body)
	}
	if strings.Contains(body, "STALE_LOCAL_BOT_B_SECRET_R2") {
		t.Errorf("failed OV bot user GET leaked stale local marker: %s", body)
	}

	st, detailBody := u4r2BotReq(t, r, "GET", "/api/bots/"+botB.ID, nil, nil)
	if st != 200 {
		t.Errorf("botDetail on OV read failure status = %d body=%s", st, detailBody)
	}
	if strings.Contains(detailBody, "STALE_LOCAL_BOT_B_SECRET_R2") {
		t.Errorf("botDetail user field leaked stale unverified local content on OV failure: %s", detailBody)
	}
	var detail map[string]any
	_ = json.Unmarshal([]byte(detailBody), &detail)
	if u, ok := detail["user"].(string); !ok || u != "" {
		t.Errorf("botDetail user on OV failure should be empty string placeholder, got %v", detail["user"])
	}
}
