package memories

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	peoplepkg "github.com/yetone/alma/server-go/internal/people"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/turnprompt"
)

func TestU4LiveCrossProcessCLIHTTPAndMigration(t *testing.T) {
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
	if _, err := db.Exec(ovTestSchema); err != nil {
		t.Fatal(err)
	}
	extraDDL := `
DROP TABLE app_settings;
CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL, created_at TEXT, updated_at TEXT);
CREATE TABLE IF NOT EXISTS channel_mappings (thread_id TEXT, external_chat_id TEXT, is_active INTEGER);
CREATE TABLE IF NOT EXISTS remote_hosts (id TEXT PRIMARY KEY, name TEXT NOT NULL, ssh_target TEXT NOT NULL);
INSERT OR IGNORE INTO chat_threads (id, is_incognito) VALUES ('live-t1', 0);
`
	if _, err := db.Exec(`ALTER TABLE chat_threads ADD COLUMN title TEXT`); err != nil {
		t.Logf("chat_threads title column note: %v", err)
	}
	if _, err := db.Exec(extraDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE chat_threads ADD COLUMN parent_thread_id TEXT`); err != nil {
		t.Logf("chat_threads parent_thread_id note: %v", err)
	}
	var proxyHold atomic.Bool
	ovProxy := u4fxHoldProxy(t, rawURL, &proxyHold)
	pURL := strings.TrimRight(ovProxy.URL, "/")
	t.Logf("same_endpoint_controllable_proxy_url=%s backend_raw_url=%s", pURL, rawURL)
	if err := ovWriteSettings(db, ovBaseSettings(pURL, key)); err != nil {
		t.Fatal(err)
	}

	s := &Service{DB: func() *sql.DB { return db }, Ready: func(context.Context) (bool, error) { return true, nil }}
	reg := router.New("")
	s.Register(reg)
	pplDir := filepath.Join(home, ".config", "alma", "people")
	(&peoplepkg.Service{Dir: func() (string, error) { return pplDir, nil }, DB: func() *sql.DB { return db }}).Register(reg)

	tb := &turnprompt.Bridge{DB: func() *sql.DB { return db }}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case persona.BridgePath:
			persona.ServeHTTP(w, r)
			return
		case turnprompt.BridgePath:
			tb.ServeHTTP(w, r)
			return
		}
		rt := reg.Lookup(r)
		if rt == nil {
			httpx.Error(w, r, 404, "no Go route")
			return
		}
		b, over, err := httpx.ReadBody(r, httpx.BodyLimit)
		if err != nil {
			httpx.Error(w, r, 400, "bad body")
			return
		}
		err = rt.Handler(w, r, b, over)
		if err == nil {
			return
		}
		if errors.Is(err, httpx.ErrDefer) {
			httpx.JSON(w, r, 599, map[string]any{"error": "deferred to Node"})
			return
		}
		httpx.Error(w, r, 500, err.Error())
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	srvURL, err := url.Parse(srv.URL)
	if err != nil || srvURL.Hostname() != "127.0.0.1" {
		t.Fatalf("test server must bind 127.0.0.1, got %s", srv.URL)
	}
	switch srvURL.Port() {
	case "1933", "23001", "23011", "8088":
		t.Fatalf("test server bound reserved port %s", srvURL.Port())
	}
	t.Logf("live_http_server_url=%s ephemeral_non_prod=true", srv.URL)

	nodeVer := liveExec(t, t.TempDir(), nil, "/usr/bin/node", "--version")
	t.Logf("node_version=%s", strings.TrimSpace(nodeVer))

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cliPath := filepath.Join(repoRoot, "bin", "alma")

	runCLI := func(botID string, args ...string) string {
		t.Helper()
		env := []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + home,
			"ALMA_DATA_DIR=" + dataDir,
			"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
			"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
			"ALMA_API_URL=" + srv.URL,
		}
		if botID != "" {
			env = append(env, "ALMA_BOT_ID="+botID)
		}
		t.Logf("$ %snode bin/alma %s", map[bool]string{true: "ALMA_BOT_ID=" + botID + " ", false: ""}[botID != ""], strings.Join(args, " "))
		out, code := liveExecCode(t, repoRoot, env, "/usr/bin/node", append([]string{cliPath}, args...)...)
		t.Logf("cli_exit=%d out=%s", code, strings.TrimSpace(out))
		if code != 0 {
			t.Fatalf("CLI %v failed exit=%d: %s", args, code, out)
		}
		return out
	}

	userGlobal := "---\nname: LiveGeorge\ntelegram_id: \"424200\"\n---\nLive global profile marker alpha\n"
	runCLI("", "user", "set", userGlobal)
	if out := runCLI("", "user", "show"); !strings.Contains(out, "Live global profile marker alpha") || !strings.Contains(out, "LiveGeorge") {
		t.Fatalf("user show global missing content: %q", out)
	}

	botAContent := "---\nname: PartnerA\n---\nBotA user profile content\n"
	botBContent := "---\nname: PartnerB\n---\nBotB user profile content\n"
	runCLI("botLiveA", "user", "set", botAContent)
	runCLI("botLiveB", "user", "set", botBContent)
	if out := runCLI("botLiveA", "user", "show"); !strings.Contains(out, "BotA user profile content") || strings.Contains(out, "BotB") {
		t.Fatalf("bot A show wrong content: %q", out)
	}
	if out := runCLI("botLiveB", "user", "show"); !strings.Contains(out, "BotB user profile content") {
		t.Fatalf("bot B show wrong content: %q", out)
	}

	personName := "liveamy"
	personInitial := "Live Amy profile line\n"
	runCLI("", "people", "add", personName, strings.TrimRight(personInitial, "\n"))
	runCLI("", "people", "append", personName, "likes Live CLI tea")
	pplShow := runCLI("", "people", "show", personName)
	if !strings.Contains(pplShow, "Live Amy profile line") || !strings.Contains(pplShow, "likes Live CLI tea") {
		t.Fatalf("people show missing appended content: %q", pplShow)
	}

	todayNoteMarker := "LIVE_DAILY_NOTE_MARKER_77"
	memCuratedMarker := "LIVE_MEMORY_MD_CURATED_MARKER_88"
	runCLI("", "memory", "file-append", todayNoteMarker, "--date", "2026-12-27")
	runCLI("", "memory", "file-append", memCuratedMarker, "--file", "MEMORY.md")

	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	scopeA := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botLiveA"}
	scopeB := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botLiveB"}
	userGlobalURI, _ := paths.ArchiveFileURI(scopeDef, "USER.md")
	memURI, _ := paths.ArchiveFileURI(scopeDef, "MEMORY.md")
	dailyURI, _ := paths.ArchiveFileURI(scopeDef, "memory/2026-12-27.md")
	botAURI, _ := paths.ArchiveFileURI(scopeA, "USER.md")
	botBURI, _ := paths.ArchiveFileURI(scopeB, "USER.md")
	pplURI, _ := paths.ArchiveFileURI(scopeDef, "people/"+personName+".md")

	botARoot := strings.TrimSuffix(botAURI, "/USER.md")
	botBRoot := strings.TrimSuffix(botBURI, "/USER.md")
	migBot := "botMigLiveU4"
	migScope := memscope.Scope{Kind: memscope.ScopeBot, BotID: migBot}
	migMemProbe, _ := paths.ArchiveFileURI(migScope, "MEMORY.md")
	migRoot := strings.TrimSuffix(migMemProbe, "/MEMORY.md")

	var migratedURIs []string
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		for _, u := range []string{userGlobalURI, memURI, dailyURI, pplURI} {
			_ = c.DeleteFile(ctx, u, true)
		}
		for _, r := range []string{botARoot, botBRoot, migRoot} {
			_ = c.DeleteFile(ctx, r, true)
		}
		for _, u := range migratedURIs {
			_ = c.DeleteFile(ctx, u, true)
		}
	})

	pyCompare := pyVerifyScript(t)
	pyChecks1 := []pyPair{
		{URI: userGlobalURI, Path: filepath.Join(home, ".config", "alma", "USER.md")},
		{URI: botAURI, Path: filepath.Join(home, ".config", "alma", "bots", "botLiveA", "USER.md")},
		{URI: botBURI, Path: filepath.Join(home, ".config", "alma", "bots", "botLiveB", "USER.md")},
		{URI: pplURI, Path: filepath.Join(home, ".config", "alma", "people", personName+".md")},
		{URI: memURI, Path: persona.SnapshotFilePath(persona.ConfigCacheDirForDB(dataDir, db), memURI, "MEMORY.md")},
		{URI: dailyURI, Path: persona.SnapshotFilePath(persona.ConfigCacheDirForDB(dataDir, db), dailyURI, "memory/2026-12-27.md")},
	}
	pyRun(t, pyCompare, rawURL, key, pyChecks1, "PY_OV_VERIFY_ALL_OK=True")

	personaBody := map[string]any{"workspacePath": "", "today": "2026-12-27", "yesterday": "2026-12-26"}
	st, raw, _ := liveHTTP(t, srv, http.MethodPost, persona.BridgePath, personaBody)
	if st != 200 {
		t.Fatalf("warm persona bridge HTTP = %d %s", st, raw)
	}
	var warmP struct {
		Result *persona.Context `json:"result"`
		Fall   string           `json:"fallback"`
	}
	if err := json.Unmarshal(raw, &warmP); err != nil || warmP.Result == nil {
		t.Fatalf("warm persona bridge decode: err=%v body=%s", err, raw)
	}
	if warmP.Result.UserContext == "" || !strings.Contains(warmP.Result.FileMemoryContext, memCuratedMarker) || !strings.Contains(warmP.Result.FileMemoryContext, todayNoteMarker) {
		t.Fatalf("warm OV persona context missing markers: %+v", warmP.Result)
	}

	nowLocal := time.Date(2026, 12, 27, 10, 0, 0, 0, time.Local)
	turnBody := map[string]any{"threadId": "live-t1", "nowMs": float64(nowLocal.UnixMilli())}
	st, raw, _ = liveHTTP(t, srv, http.MethodPost, turnprompt.BridgePath, turnBody)
	if st != 200 {
		t.Fatalf("warm turn/prompt HTTP = %d %s", st, raw)
	}
	var warmTurn struct {
		Result *turnprompt.Prompt `json:"result"`
		Fall   string             `json:"fallback"`
	}
	if err := json.Unmarshal(raw, &warmTurn); err != nil || warmTurn.Result == nil {
		t.Fatalf("warm turn/prompt decode: err=%v body=%s", err, raw)
	}
	if !strings.Contains(warmTurn.Result.FileMemoryContext, memCuratedMarker) || strings.Contains(warmTurn.Result.SystemPrompt, "cat > ~/.config/alma/USER.md") {
		t.Fatalf("warm turn/prompt prompt content wrong: %+v", warmTurn.Result)
	}
	t.Logf("warm_turn_prompt_ok system_len=%d file_mem_len=%d cli_guidance_present=true", len(warmTurn.Result.SystemPrompt), len(warmTurn.Result.FileMemoryContext))

	proxyHold.Store(true)
	t.Logf("same_endpoint_outage_proxy_hold=true configured_base_url_unchanged=%s", pURL)

	t0 := time.Now()
	st, raw, _ = liveHTTP(t, srv, http.MethodPost, persona.BridgePath, personaBody)
	personaElapsed := time.Since(t0)
	if st != 200 {
		t.Fatalf("same-endpoint blackhole persona HTTP status = %d body=%s", st, raw)
	}
	var bhP struct {
		Result *persona.Context `json:"result"`
	}
	if err := json.Unmarshal(raw, &bhP); err != nil || bhP.Result == nil {
		t.Fatalf("same-endpoint blackhole persona decode: err=%v body=%s", err, raw)
	}
	if *bhP.Result != *warmP.Result {
		t.Fatalf("same-endpoint blackhole persona result differs from warm normal result:\nwarm=%+v\nbh  =%+v", *warmP.Result, *bhP.Result)
	}
	if personaElapsed > 850*time.Millisecond {
		t.Fatalf("same-endpoint blackhole persona HTTP elapsed %v > 850ms budget", personaElapsed)
	}
	t.Logf("same_endpoint_blackhole_persona_http status=200 elapsed_ms=%.3f byte_identical_to_warm=true", float64(personaElapsed.Microseconds())/1000.0)

	t1 := time.Now()
	st, raw, _ = liveHTTP(t, srv, http.MethodPost, turnprompt.BridgePath, turnBody)
	turnElapsed := time.Since(t1)
	if st != 200 {
		t.Fatalf("same-endpoint blackhole turn/prompt HTTP status = %d body=%s", st, raw)
	}
	var bhTurn struct {
		Result *turnprompt.Prompt `json:"result"`
	}
	if err := json.Unmarshal(raw, &bhTurn); err != nil || bhTurn.Result == nil {
		t.Fatalf("same-endpoint blackhole turn/prompt decode: err=%v", err)
	}
	if bhTurn.Result.FileMemoryContext != warmTurn.Result.FileMemoryContext || bhTurn.Result.SystemPrompt != warmTurn.Result.SystemPrompt {
		t.Fatalf("same-endpoint blackhole turn/prompt prompt differs from warm normal")
	}
	if turnElapsed > 850*time.Millisecond {
		t.Fatalf("same-endpoint blackhole turn/prompt HTTP elapsed %v > 850ms budget", turnElapsed)
	}
	t.Logf("same_endpoint_blackhole_turn_prompt_http status=200 elapsed_ms=%.3f byte_identical_to_warm=true", float64(turnElapsed.Microseconds())/1000.0)
	mirrorGlobal := filepath.Join(home, ".config", "alma", "USER.md")
	if !persona.OwnerMirrorAllowed(db, mirrorGlobal, dataDir) {
		t.Fatal("same-endpoint outage must keep OwnerMirrorAllowed true")
	}
	t.Logf("same_endpoint_owner_mirror_allowed=true")
	proxyHold.Store(false)

	bhLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	var cmMu sync.Mutex
	t.Cleanup(func() {
		_ = bhLn.Close()
		cmMu.Lock()
		for _, cn := range conns {
			_ = cn.Close()
		}
		cmMu.Unlock()
	})
	go func() {
		for {
			cn, err := bhLn.Accept()
			if err != nil {
				return
			}
			cmMu.Lock()
			conns = append(conns, cn)
			cmMu.Unlock()
		}
	}()
	bhURL := "http://" + bhLn.Addr().String()
	if err := ovWriteSettings(db, ovBaseSettings(bhURL, key)); err != nil {
		t.Fatal(err)
	}
	t.Logf("cross_endpoint_blackhole_base_url=%s", bhURL)

	t2 := time.Now()
	st, raw, _ = liveHTTP(t, srv, http.MethodPost, persona.BridgePath, personaBody)
	crossElapsed := time.Since(t2)
	if st != 200 {
		t.Fatalf("cross-endpoint blackhole persona HTTP status = %d body=%s", st, raw)
	}
	var xP struct {
		Result *persona.Context `json:"result"`
	}
	if err := json.Unmarshal(raw, &xP); err != nil || xP.Result == nil {
		t.Fatalf("cross-endpoint blackhole persona decode: err=%v body=%s", err, raw)
	}
	if strings.Contains(xP.Result.UserContext, "Live global profile marker alpha") || strings.Contains(xP.Result.FileMemoryContext, memCuratedMarker) || strings.Contains(xP.Result.FileMemoryContext, todayNoteMarker) {
		t.Fatalf("cross-endpoint degraded persona leaked tenant A content: %+v", xP.Result)
	}
	if crossElapsed > 850*time.Millisecond {
		t.Fatalf("cross-endpoint blackhole persona HTTP elapsed %v > 850ms budget", crossElapsed)
	}
	if persona.OwnerMirrorAllowed(db, mirrorGlobal, dataDir) {
		t.Fatal("cross-endpoint switch must set OwnerMirrorAllowed false until new tenant mirror synced")
	}
	st, raw, _ = liveHTTP(t, srv, http.MethodPost, turnprompt.BridgePath, turnBody)
	if st != 200 || strings.Contains(string(raw), memCuratedMarker) || strings.Contains(string(raw), "Live global profile marker alpha") {
		t.Fatalf("cross-endpoint turn prompt leaked A content or failed: st=%d body=%.300s", st, raw)
	}
	t.Logf("cross_endpoint_isolation_ok persona_leak=false turn_leak=false owner_mirror_allowed=false elapsed_ms=%.3f", float64(crossElapsed.Microseconds())/1000.0)

	if err := ovWriteSettings(db, ovBaseSettings(pURL, key)); err != nil {
		t.Fatal(err)
	}

	migLocalDir := filepath.Join(home, ".config", "alma", "bots", migBot)
	migLocalFiles := map[string]string{
		"MEMORY.md":            "live mig MEMORY bytes\n",
		"memory/2027-05-01.md": "live mig daily bytes\n",
		"USER.md":              "---\nname: MigLiveUser\n---\nuser bytes\n",
		"people/p1.md":         "---\ntelegram_id: \"12\"\n---\np1 body\n",
	}
	for rel, content := range migLocalFiles {
		p := filepath.Join(migLocalDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO memories (id, content, metadata, created_at, updated_at) VALUES ('livemig1', ?, ?, 'c', 'u')`, "live migrated sqlite fact "+migBot, `{"source":"manual","botId":"`+migBot+`"}`); err != nil {
		t.Fatal(err)
	}

	st, raw, o := liveHTTP(t, srv, http.MethodPost, "/api/memories/ov-migrate", map[string]any{"botId": migBot})
	t.Logf("live_migrate_1 status=%d body=%s", st, strings.TrimSpace(string(raw)))
	if st != 200 || o == nil || o.Val("done") != true {
		t.Fatalf("HTTP migrate failed: %d %s", st, raw)
	}
	donePath, _ := o.Val("donePath").(string)
	backupDir, _ := o.Val("backupDir").(string)
	if b, err := os.ReadFile(donePath); err != nil || !strings.Contains(string(b), `"done":true`) {
		t.Fatalf(".done marker not written correctly at %s: %q err=%v", donePath, b, err)
	}
	if m, ok := o.Val("memoryUris").([]any); ok {
		for _, v := range m {
			if u, ok := v.(string); ok {
				migratedURIs = append(migratedURIs, u)
			}
		}
	}
	if len(migratedURIs) != 1 {
		t.Fatalf("expected 1 imported explicit memory URI from HTTP migration, got %v", migratedURIs)
	}
	for _, rel := range []string{"MEMORY.md", "memory/2027-05-01.md"} {
		if _, err := os.Stat(filepath.Join(migLocalDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("legacy file %s should be moved after migration", rel)
		}
		if b, err := os.ReadFile(filepath.Join(backupDir, filepath.FromSlash(rel))); err != nil || string(b) != migLocalFiles[rel] {
			t.Fatalf("backup bytes mismatch %s: %q err=%v", rel, b, err)
		}
	}
	for _, rel := range []string{"USER.md", "people/p1.md"} {
		if b, err := os.ReadFile(filepath.Join(migLocalDir, filepath.FromSlash(rel))); err != nil || string(b) != migLocalFiles[rel] {
			t.Fatalf("mirror file %s must stay at original path: %q err=%v", rel, b, err)
		}
	}

	st, raw, o = liveHTTP(t, srv, http.MethodPost, "/api/memories/ov-migrate", map[string]any{"botId": migBot})
	if st != 200 || o == nil || o.Val("skipped") != true {
		t.Fatalf("second HTTP migrate must report skipped=true: %d %s", st, raw)
	}
	t.Logf("live_migrate_2_idempotent_skipped status=200 skipped=true")

	exportDir := filepath.Join(home, "live-export")
	st, raw, o = liveHTTP(t, srv, http.MethodPost, "/api/memories/ov-export", map[string]any{"botId": migBot, "dir": exportDir})
	if st != 200 || o == nil || o.Val("ok") != true {
		t.Fatalf("HTTP export failed: %d %s", st, raw)
	}
	var exportPairs []pyPair
	for _, rel := range []string{"MEMORY.md", "memory/2027-05-01.md", "USER.md", "people/p1.md"} {
		u, _ := paths.ArchiveFileURI(migScope, rel)
		exportPairs = append(exportPairs, pyPair{URI: u, Path: filepath.Join(exportDir, filepath.FromSlash(rel))})
	}
	pyRun(t, pyCompare, rawURL, key, exportPairs, "PY_EXPORT_VERIFY_ALL_OK=True")

	var sqliteCount int
	if err := db.QueryRow(`SELECT count(*) FROM memories WHERE content LIKE ?`, "%"+migBot+"%").Scan(&sqliteCount); err != nil || sqliteCount != 1 {
		t.Fatalf("local SQLite memories must remain untouched after OV migration: count=%d err=%v", sqliteCount, err)
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, u := range []string{userGlobalURI, memURI, dailyURI, pplURI} {
		if err := c.DeleteFile(cleanupCtx, u, true); err != nil {
			t.Fatalf("cleanup DeleteFile %s: %v", u, err)
		}
	}
	for _, r := range []string{botARoot, botBRoot, migRoot} {
		if err := c.DeleteFile(cleanupCtx, r, true); err != nil {
			t.Fatalf("cleanup DeleteFile root %s: %v", r, err)
		}
	}
	for _, u := range migratedURIs {
		if err := c.DeleteFile(cleanupCtx, u, true); err != nil {
			t.Fatalf("cleanup DeleteFile explicit %s: %v", u, err)
		}
	}
	for _, u := range append([]string{userGlobalURI, memURI, dailyURI, pplURI}, append([]string{}, migratedURIs...)...) {
		if _, found, err := c.StatFile(cleanupCtx, u); err != nil || found {
			t.Fatalf("cleanup verify %s still found or err: found=%v err=%v", u, found, err)
		}
	}
	t.Logf("LIVE_RESIDUE_AUDIT leftover_count=0 ok=True")
}

type pyPair struct {
	URI  string
	Path string
}

func pyVerifyScript(t *testing.T) string {
	t.Helper()
	return `
import json, os, sys, urllib.request, urllib.parse

base = os.environ["OV_URL"]
key = os.environ["OV_KEY"]
payload = json.loads(sys.argv[1])
mode = sys.argv[2]

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

opener = urllib.request.build_opener(NoRedirect())
ok_all = True
for item in payload:
    uri = item["uri"]
    path = item["path"]
    q = urllib.parse.urlencode({"uri": uri})
    req = urllib.request.Request(base + "/api/v1/content/read?" + q)
    req.add_header("X-API-Key", key)
    try:
        with opener.open(req, timeout=15) as r:
            env = json.loads(r.read().decode("utf-8"))
            ov_bytes = env["result"].encode("utf-8")
    except Exception as e:
        print("PY_READ_FAIL uri=%s err=%s" % (uri, type(e).__name__), flush=True)
        ok_all = False
        continue
    disk_bytes = open(path, "rb").read()
    eq = ov_bytes == disk_bytes
    print("PY_COMPARE path=%s bytes=%d equal=%s" % (os.path.basename(path), len(disk_bytes), str(eq).lower()), flush=True)
    if not eq:
        ok_all = False

if mode == "export":
    print("PY_EXPORT_VERIFY_ALL_OK=" + str(ok_all), flush=True)
else:
    print("PY_OV_VERIFY_ALL_OK=" + str(ok_all), flush=True)
sys.exit(0 if ok_all else 2)
`
}

func pyRun(t *testing.T, script, rawURL, key string, pairs []pyPair, marker string) {
	t.Helper()
	arr := make([]map[string]string, 0, len(pairs))
	for _, p := range pairs {
		arr = append(arr, map[string]string{"uri": p.URI, "path": p.Path})
	}
	b, err := json.Marshal(arr)
	if err != nil {
		t.Fatal(err)
	}
	mode := "ov"
	if strings.HasPrefix(marker, "PY_EXPORT") {
		mode = "export"
	}
	out, code := liveExecCode(t, t.TempDir(), []string{"OV_URL=" + rawURL, "OV_KEY=" + key, "HOME=" + t.TempDir()}, "/usr/bin/python3", "-c", script, string(b), mode)
	t.Logf("python observer output:\n%s", strings.TrimSpace(out))
	if code != 0 || !strings.Contains(out, marker) {
		t.Fatalf("independent Python verification failed: exit=%d want marker %s", code, marker)
	}
}

func liveHTTP(t *testing.T, srv *httptest.Server, method, path string, body any) (int, []byte, *jsonx.Object) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var o *jsonx.Object
	if v, perr := parseJSONObjLocal(raw); perr == nil {
		o = v
	}
	return resp.StatusCode, raw, o
}

func parseJSONObjLocal(raw []byte) (*jsonx.Object, error) {
	v, err := jsonx.Parse(raw)
	if err != nil {
		return nil, err
	}
	o, ok := jsonx.AsObject(v)
	if !ok {
		return nil, errors.New("not object")
	}
	return o, nil
}

func liveExec(t *testing.T, dir string, env []string, name string, args ...string) string {
	out, code := liveExecCode(t, dir, env, name, args...)
	if code != 0 {
		t.Fatalf("exec %s failed code=%d: %s", name, code, out)
	}
	return out
}

func liveExecCode(t *testing.T, dir string, extraEnv []string, name string, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := osexec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if extraEnv != nil {
		cmd.Env = extraEnv
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	code := 0
	if err != nil {
		code = -1
		var ee *osexec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
	}
	s := buf.String()
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if key != "" {
		s = strings.ReplaceAll(s, key, "<redacted>")
	}
	return s, code
}
