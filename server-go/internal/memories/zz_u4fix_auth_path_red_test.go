package memories

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	peoplepkg "github.com/yetone/alma/server-go/internal/people"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/turnauth"
	"github.com/yetone/alma/server-go/internal/turnprompt"
)

type u4fxFixture struct {
	t          *testing.T
	home       string
	dataDir    string
	db         *sql.DB
	s          *Service
	srv        *httptest.Server
	c          *openviking.Client
	rawURL     string
	key        string
	paths      memscope.Paths
	peopleDir  string
	threadBots map[string]string
}

func newU4fxFixture(t *testing.T, baseURL string, proxyHook func(r *http.Request, body []byte) (int, string)) *u4fxFixture {
	t.Helper()
	c, rawURL, key, paths := liveOVTestEnv(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "alma-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	extra := `
CREATE TABLE IF NOT EXISTS workspaces (id TEXT PRIMARY KEY, path TEXT NOT NULL, name TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS channel_mappings (thread_id TEXT, external_chat_id TEXT, is_active INTEGER);
CREATE TABLE IF NOT EXISTS remote_hosts (id TEXT PRIMARY KEY, name TEXT NOT NULL, ssh_target TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS bot_rooms (thread_id TEXT PRIMARY KEY);
`
	if _, err := db.Exec(ovTestSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(extra); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`ALTER TABLE chat_threads ADD COLUMN title TEXT`)
	_, _ = db.Exec(`ALTER TABLE chat_threads ADD COLUMN parent_thread_id TEXT`)

	if proxyHook != nil {
		proxy := newMemNarrowProxy(t, rawURL, proxyHook)
		if baseURL == "" {
			baseURL = proxy.URL()
		}
	}
	if baseURL == "" {
		baseURL = rawURL
	}
	settings := ovBaseSettings(baseURL, key)
	settings["maxRetrievedMemories"] = float64(50)
	if err := ovWriteSettings(db, settings); err != nil {
		t.Fatal(err)
	}

	threadBots := map[string]string{}
	s := &Service{
		DB:    func() *sql.DB { return db },
		Ready: func(context.Context) (bool, error) { return true, nil },
		ThreadBot: func(_ context.Context, tid string) (string, string) {
			return threadBots[tid], ""
		},
	}
	reg := router.New("")
	s.Register(reg)
	pplDir := filepath.Join(home, ".config", "alma", "people")
	(&peoplepkg.Service{Dir: func() (string, error) { return pplDir, nil }, DB: func() *sql.DB { return db }}).Register(reg)
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })

	tb := &turnprompt.Bridge{DB: func() *sql.DB { return db }}
	goHandler := ovHTTPHandler(reg)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case persona.BridgePath:
			persona.ServeHTTP(w, r)
			return
		case turnprompt.BridgePath:
			tb.ServeHTTP(w, r)
			return
		}
		goHandler.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &u4fxFixture{
		t: t, home: home, dataDir: dataDir, db: db, s: s, srv: srv,
		c: c, rawURL: rawURL, key: key, paths: paths, peopleDir: pplDir, threadBots: threadBots,
	}
}

func u4fxHTTP(t *testing.T, srv *httptest.Server, method, path string, body any, headers map[string]string) (int, []byte, *jsonx.Object) {
	t.Helper()
	var rdr io.Reader
	switch v := body.(type) {
	case nil:
	case string:
		rdr = strings.NewReader(v)
	case []byte:
		rdr = bytes.NewReader(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s transport error: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var o *jsonx.Object
	if v, perr := parseJSONObjLocal(raw); perr == nil {
		o = v
	}
	return resp.StatusCode, raw, o
}

func u4fxCLI(t *testing.T, srvURL, home, dataDir string, extraEnv []string, args ...string) (string, int) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(repoRoot, "bin", "alma")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := osexec.CommandContext(ctx, "/usr/bin/node", append([]string{cli}, args...)...)
	cmd.Dir = repoRoot
	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"ALMA_DATA_DIR=" + dataDir,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"ALMA_API_URL=" + srvURL,
	}
	env = append(env, extraEnv...)
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err = cmd.Run()
	if ctx.Err() != nil {
		return buf.String() + " <CLI TIMED OUT>", -99
	}
	if err == nil {
		return buf.String(), 0
	}
	var ee *osexec.ExitError
	if errors.As(err, &ee) {
		return buf.String(), ee.ExitCode()
	}
	return buf.String() + " " + err.Error(), -1
}

func (f *u4fxFixture) setSettingsSourceErr(baseURL string, source string) error {
	s := ovBaseSettings(baseURL, f.key)
	if source != "" {
		s["source"] = source
	}
	s["maxRetrievedMemories"] = float64(50)
	return ovWriteSettings(f.db, s)
}

func (f *u4fxFixture) setSettingsSource(baseURL string, source string) {
	f.t.Helper()
	if err := f.setSettingsSourceErr(baseURL, source); err != nil {
		f.t.Fatal(err)
	}
}

func (f *u4fxFixture) scopeURIs(scope memscope.Scope) (string, string) {
	u, _ := f.paths.ArchiveFileURI(scope, "USER.md")
	m, _ := f.paths.ArchiveFileURI(scope, "MEMORY.md")
	return u, m
}

func TestU4FixP0_1TurnTokenScopeUserOnlyAndBotCLI(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ts := bots.NewTurnTokenStore()
	t.Cleanup(func() { turnauth.Unregister(ts); ts.Clear() })
	tokA := ts.Issue(bots.TurnTokenIdentity{BotID: "botFxA", ThreadID: "thA"})
	tokB := ts.Issue(bots.TurnTokenIdentity{BotID: "botFxB", ThreadID: "thB"})

	ctx := context.Background()
	scopeA := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botFxA"}
	scopeB := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botFxB"}
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	userA, memA := f.scopeURIs(scopeA)
	_, memB := f.scopeURIs(scopeB)
	userDef, memDef := f.scopeURIs(scopeDef)
	prevDefU, prevDefUF, _ := f.c.ReadFile(ctx, userDef)
	prevDefM, prevDefMF, _ := f.c.ReadFile(ctx, memDef)
	t.Cleanup(func() {
		_ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(userA, "/USER.md"), true)
		_ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(memB, "/MEMORY.md"), true)
		for _, u := range []string{scopeDefURI(f, "people/botsperson.md"), scopeBotURIStr(f, scopeA, "people/botsperson.md"), scopeDefURI(f, "people/amyfix.md"), scopeBotURIStr(f, scopeA, "people/amyfix.md"), scopeBotURIStr(f, scopeB, "people/amyfix.md")} {
			_ = f.c.DeleteFile(context.Background(), u, true)
		}
		_ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(userA, "/USER.md")+"/people", true)
		if prevDefUF {
			_, _ = f.c.WriteFile(context.Background(), userDef, prevDefU.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), userDef, false)
		}
		if prevDefMF {
			_, _ = f.c.WriteFile(context.Background(), memDef, prevDefM.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), memDef, false)
		}
		_ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(userA, "/USER.md"), true)
		_ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(memB, "/MEMORY.md"), true)
		_ = f.c.DeleteFile(context.Background(), memA, false)
		_ = f.c.DeleteFile(context.Background(), userA, false)
	})

	t.Run("bot B token omitting botId also writes bot B scope", func(t *testing.T) {
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file",
			map[string]any{"rel": "MEMORY.md", "content": "bot B own token mem\n"},
			map[string]string{"X-Alma-Turn-Token": tokB})
		if st != 200 {
			t.Fatalf("bot B own token MEMORY.md write status=%d body=%s want 200", st, raw)
		}
		fcB, foundB, _ := f.c.ReadFile(ctx, memB)
		if !foundB || !strings.Contains(fcB.Content, "bot B own token mem") {
			t.Fatalf("bot B own token write missing from bot B OV archive: %q", fcB.Content)
		}
	})

	t.Run("bot A token omitting botId writes bot A scope not global", func(t *testing.T) {
		marker := "BOT_A_FORCED_SCOPE_MEM_" + ovRandHex(4)
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file",
			map[string]any{"rel": "MEMORY.md", "content": marker + "\n"},
			map[string]string{"X-Alma-Turn-Token": tokA})
		if st != 200 {
			t.Fatalf("bot A MEMORY.md write status=%d body=%s want 200", st, raw)
		}
		fcA, foundA, errA := f.c.ReadFile(ctx, memA)
		if errA != nil || !foundA || !strings.Contains(fcA.Content, marker) {
			t.Fatalf("bot A MEMORY.md OV archive missing write: found=%v err=%v content=%q", foundA, errA, fcA.Content)
		}
		fcDef, _, _ := f.c.ReadFile(ctx, memDef)
		if strings.Contains(fcDef.Content, marker) {
			t.Fatalf("bot A token write leaked into global default MEMORY.md: %q", fcDef.Content)
		}
		fcB, _, _ := f.c.ReadFile(ctx, memB)
		if strings.Contains(fcB.Content, marker) {
			t.Fatalf("bot A token write leaked into bot B MEMORY.md: %q", fcB.Content)
		}
	})

	t.Run("bot A token requesting bot B botId is 403", func(t *testing.T) {
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file",
			map[string]any{"rel": "MEMORY.md", "content": "SPOOF", "botId": "botFxB"},
			map[string]string{"X-Alma-Turn-Token": tokA, "X-Alma-Tool-Call-Id": "tc-spoof"})
		if st != 403 {
			t.Fatalf("bot A token targeting bot B must return 403, got %d body=%s", st, raw)
		}
		fcB, _, _ := f.c.ReadFile(ctx, memB)
		if strings.Contains(fcB.Content, "SPOOF") {
			t.Fatal("403 spoof write still landed in bot B OV archive")
		}
	})

	t.Run("forged token is 401 on read and write", func(t *testing.T) {
		for _, tc := range [][3]string{
			{http.MethodPut, "/api/memories/ov-file", `{"rel":"MEMORY.md","content":"forged"}`},
			{http.MethodGet, "/api/memories/ov-user", ""},
			{http.MethodGet, "/api/people", ""},
		} {
			st, raw, _ := u4fxHTTP(t, f.srv, tc[0], tc[1], tc[2], map[string]string{"X-Alma-Turn-Token": "forged-invalid-token-abc"})
			if st != 401 {
				t.Errorf("forged token %s %s must be 401, got %d body=%s", tc[0], tc[1], st, raw)
			}
		}
	})

	t.Run("tool call with tool header and no token on non-default thread is 401", func(t *testing.T) {
		f.threadBots["thOther"] = "botFxB"
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-file-append",
			map[string]any{"text": "no token tool append", "file": "MEMORY.md"},
			map[string]string{"X-Alma-Tool-Call-Id": "tc-notoken", "X-Alma-Thread-Id": "thOther"})
		if st != 401 {
			t.Fatalf("tokenless tool call on bot thread must be 401, got %d body=%s", st, raw)
		}
	})

	t.Run("USER.md writes user-only 403 on all tool paths", func(t *testing.T) {
		cases := [][3]string{
			{http.MethodPut, "/api/memories/ov-user", `{"content":"tool user put"}`},
			{http.MethodPost, "/api/memories/ov-user/append", `{"text":"tool user append"}`},
			{http.MethodPut, "/api/memories/ov-file", `{"rel":"USER.md","content":"tool ov-file user"}`},
		}
		for _, cse := range cases {
			st, raw, _ := u4fxHTTP(t, f.srv, cse[0], cse[1], cse[2], map[string]string{"X-Alma-Turn-Token": tokA, "X-Alma-Tool-Call-Id": "tc-u"})
			if st != 403 {
				t.Errorf("%s %s with bot token must be 403 user-only, got %d body=%s", cse[0], cse[1], st, raw)
			}
		}
		fcUA, _, _ := f.c.ReadFile(ctx, userA)
		if strings.Contains(fcUA.Content, "tool ") {
			t.Errorf("tool USER.md write landed in OV: %q", fcUA.Content)
		}
		stMig, _, _ := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-migrate", `{}`, map[string]string{"X-Alma-Turn-Token": tokA})
		if stMig != 403 {
			t.Errorf("ov-migrate with bot token must be 403 user-only, got %d", stMig)
		}
		stExp, _, _ := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-export", map[string]any{"dir": filepath.Join(f.home, "exp")}, map[string]string{"X-Alma-Turn-Token": tokA})
		if stExp != 403 {
			t.Errorf("ov-export with bot token must be 403 user-only, got %d", stExp)
		}
	})

	t.Run("host user USER.md write writes OV and mirror and is owner-valid", func(t *testing.T) {
		want := "---\nname: HostOwnerFix\n---\nHOST_USER_WRITE_MARKER\n"
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": want}, nil)
		if st != 200 {
			t.Fatalf("host user PUT ov-user status=%d body=%s want 200", st, raw)
		}
		fc, found, _ := f.c.ReadFile(ctx, userDef)
		if !found || fc.Content != want {
			t.Fatalf("OV default USER.md != host write: found=%v content=%q", found, fc.Content)
		}
		mirror := filepath.Join(f.home, ".config", "alma", "USER.md")
		if b, err := os.ReadFile(mirror); err != nil || string(b) != want {
			t.Fatalf("local USER.md mirror mismatch: %q err=%v", b, err)
		}
		if !persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) || !persona.OwnerMirrorValid(mirror, f.dataDir) {
			t.Fatal("confirmed OV USER.md mirror must pass owner validation")
		}
	})

	t.Run("people token scope enforces bot caller and allows own scope writes", func(t *testing.T) {
		pName := "amyfix" + ovRandHex(3)
		uA := scopeBotURIStr(f, scopeA, "people/"+pName+".md")
		uDef := scopeDefURI(f, "people/"+pName+".md")
		t.Cleanup(func() {
			_ = f.c.DeleteFile(context.Background(), uA, true)
			_ = f.c.DeleteFile(context.Background(), uDef, true)
		})
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/people/"+pName+"?botId=botFxB",
			map[string]any{"raw": "SPOOF_PEOPLE\n"}, map[string]string{"X-Alma-Turn-Token": tokA})
		if st != 403 {
			t.Errorf("bot A token people PUT ?botId=botFxB must be 403, got %d body=%s", st, raw)
		}
		st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPut, "/api/people/"+pName,
			map[string]any{"raw": "bot A own person raw\n"}, map[string]string{"X-Alma-Turn-Token": tokA, "X-Alma-Tool-Call-Id": "tc-p"})
		if st != 200 {
			t.Errorf("bot A own people PUT omitting botId should be 200, got %d body=%s", st, raw)
		}
		fcA, foundA, errA := f.c.ReadFile(ctx, uA)
		if errA != nil || !foundA || !strings.Contains(fcA.Content, "bot A own person raw") {
			t.Errorf("bot A people OV file missing content: found=%v err=%v content=%q", foundA, errA, fcA.Content)
		}
		if fcD, foundD, _ := f.c.ReadFile(ctx, uDef); foundD {
			t.Errorf("bot A people write must not exist in default people scope: found=%v content=%q", foundD, fcD.Content)
		}
		stDel, _, _ := u4fxHTTP(t, f.srv, http.MethodDelete, "/api/people/"+pName+"?botId=botFxB", nil, map[string]string{"X-Alma-Turn-Token": tokA})
		if stDel != 403 {
			t.Errorf("bot A token DELETE bot B people must be 403, got %d", stDel)
		}
	})

	t.Run("real bin/alma subprocess with bot turn token env honors scope and user-only", func(t *testing.T) {
		envA := []string{"ALMA_TURN_TOKEN=" + tokA, "ALMA_TOOL_CALL_ID=tool-call-live-1", "ALMA_BOT_ID=botFxA"}
		out, code := u4fxCLI(t, f.srv.URL, f.home, f.dataDir, envA, "people", "append", "botsperson", "cli bot A fact")
		if code != 0 {
			t.Fatalf("bot A alma people append failed exit=%d out=%s", code, out)
		}
		botPplURI := scopeBotURIStr(f, scopeA, "people/botsperson.md")
		fcP, foundP, errP := f.c.ReadFile(ctx, botPplURI)
		if errP != nil || !foundP || !strings.Contains(fcP.Content, "cli bot A fact") {
			t.Fatalf("bot A people OV file missing CLI append: found=%v err=%v content=%q", foundP, errP, fcP.Content)
		}
		globalPplURI := scopeDefURI(f, "people/botsperson.md")
		if fcGP, foundGP, _ := f.c.ReadFile(ctx, globalPplURI); foundGP && strings.Contains(fcGP.Content, "cli bot A fact") {
			t.Fatal("bot A CLI people append leaked to global people URI")
		}

		beforeUser, _, _ := f.c.ReadFile(ctx, userDef)
		out, code = u4fxCLI(t, f.srv.URL, f.home, f.dataDir, envA, "user", "set", "CLI_BOT_SHOULD_FAIL_USER_SET")
		if code == 0 {
			t.Errorf("bot token alma user set must exit non-zero (403), got 0 out=%s", out)
		}
		afterUser, _, _ := f.c.ReadFile(ctx, userDef)
		if afterUser.Content != beforeUser.Content || strings.Contains(afterUser.Content, "CLI_BOT_SHOULD_FAIL_USER_SET") {
			t.Error("rejected alma user set changed OV USER.md")
		}

		envSpoofBot := []string{"ALMA_TURN_TOKEN=" + tokA, "ALMA_TOOL_CALL_ID=tool-call-live-2", "ALMA_BOT_ID=botFxB"}
		_, code = u4fxCLI(t, f.srv.URL, f.home, f.dataDir, envSpoofBot, "people", "append", "botsperson", "spoof via ALMA_BOT_ID")
		if code == 0 {
			t.Error("bot A token with spoof ALMA_BOT_ID=botFxB must exit non-zero")
		}
		_ = scopeB
	})
}

func TestU4FixP0_2BotIDWorkspaceContainmentAndExportSymlink(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx := context.Background()

	outsideDir := filepath.Join(f.home, ".config", "people")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secretMarker := "OUTSIDE_SCOPE_SECRET_LEAK"
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.md"), []byte("---\nx: 1\n---\n"+secretMarker), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("people botId traversal and invalid chars return 400 never scope escape", func(t *testing.T) {
		for _, badBot := range []string{"..%2F..", "..%2F..%2Fbots", "bad.bot", "bad%20bot", "a%2Fb"} {
			st, raw, _ := u4fxHTTP(t, f.srv, http.MethodGet, "/api/people?botId="+badBot, nil, nil)
			if st != 400 || strings.Contains(string(raw), secretMarker) {
				t.Errorf("GET /api/people?botId=%s must be 400 without leak, got %d body=%s", badBot, st, raw)
			}
			st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPut, "/api/people/badscope?botId="+badBot, map[string]any{"raw": "ESCAPE"}, nil)
			if st != 400 {
				t.Errorf("PUT people botId=%s must be 400, got %d body=%s", badBot, st, raw)
			}
		}
	})

	t.Run("archive invalid botId returns 400 in OV and builtin modes", func(t *testing.T) {
		for _, badBot := range []string{"..", "../..", "bad.bot", "bad bot"} {
			st, raw, _ := u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user?botId="+url.QueryEscape(badBot), nil, nil)
			if st != 400 {
				t.Errorf("OV ov-user invalid botId %q must be 400, got %d body=%s", badBot, st, raw)
			}
		}
		f.setSettingsSource(f.rawURL, "builtin")
		defer f.setSettingsSource(f.rawURL, "openviking")
		escapeBase := filepath.Join(f.home, ".config", "alma", "bots")
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file",
			map[string]any{"botId": "../escapebot", "rel": "MEMORY.md", "content": "BUILTIN_TRAVERSAL_WRITE"}, nil)
		if st != 400 {
			t.Errorf("builtin ov-file botId=../escapebot must be 400, got %d body=%s", st, raw)
		}
		if _, err := os.Stat(filepath.Join(escapeBase, "..", "escapebot")); !os.IsNotExist(err) {
			t.Errorf("builtin botId traversal created directory outside bots root: %v", err)
		}
	})

	t.Run("workspacePath must be registered clean absolute workspace in DB", func(t *testing.T) {
		unreg := filepath.Join(f.home, "unregistered-ws")
		if err := os.MkdirAll(unreg, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, ws := range []string{unreg, "relative/ws", "/tmp/../etc"} {
			st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user",
				map[string]any{"workspacePath": ws, "content": "WS_ESCAPE_PROFILE"}, nil)
			if st != 400 {
				t.Fatalf("unregistered/invalid workspacePath %q must be 400 in OV, got %d body=%s", ws, st, raw)
			}
		}
		f.setSettingsSource(f.rawURL, "builtin")
		defer f.setSettingsSource(f.rawURL, "openviking")
		stB, _ := u4fxHTTPStatusRaw(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"workspacePath": unreg, "content": "WS_BUILTIN_ESCAPE"})
		if stB != 400 {
			t.Fatalf("unregistered workspacePath must be 400 in builtin mode, got %d", stB)
		}
		if _, err := os.Stat(filepath.Join(unreg, "USER.md")); !os.IsNotExist(err) {
			t.Error("unregistered workspacePath write created USER.md on disk")
		}
		if err := f.setSettingsSourceErr(f.rawURL, "openviking"); err != nil {
			t.Fatal(err)
		}

		regWS := filepath.Join(f.home, "registered-ws")
		if err := os.MkdirAll(regWS, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(`INSERT INTO workspaces (id, path, name) VALUES ('ws-reg-1', ?, 'RegWS')`, regWS); err != nil {
			t.Fatal(err)
		}
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file",
			map[string]any{"workspacePath": regWS, "rel": "USER.md", "content": "REGISTERED_WS_USER_OK\n"}, nil)
		if st != 200 {
			t.Fatalf("registered workspace USER.md PUT must be 200, got %d body=%s", st, raw)
		}
		wsURI, _ := f.paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: regWS}, "USER.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(wsURI, "/USER.md"), true) })
		fc, found, err := f.c.ReadFile(ctx, wsURI)
		if err != nil || !found || fc.Content != "REGISTERED_WS_USER_OK\n" {
			t.Fatalf("registered workspace OV USER.md content mismatch: found=%v err=%v content=%q", found, err, fc.Content)
		}
	})
}

func u4fxHTTPStatusRaw(t *testing.T, srv *httptest.Server, method, path string, body any) (int, []byte) {
	t.Helper()
	st, raw, _ := u4fxHTTP(t, srv, method, path, body, nil)
	return st, raw
}

func scopeBotURIStr(f *u4fxFixture, s memscope.Scope, rel string) string {
	u, err := f.paths.ArchiveFileURI(s, rel)
	if err != nil {
		f.t.Fatal(err)
	}
	return u
}

func scopeDefURI(f *u4fxFixture, rel string) string {
	return scopeBotURIStr(f, memscope.Scope{Kind: memscope.ScopeDefault}, rel)
}
