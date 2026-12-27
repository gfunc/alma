package people

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
)

func u4fixPeopleRouterCall(t *testing.T, reg *router.Registry, method, target string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		switch v := body.(type) {
		case string:
			raw = []byte(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			raw = b
		}
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	rt := reg.Lookup(req)
	if rt == nil {
		return 404, []byte(`{"error":"route not found"}`)
	}
	err := rt.Handler(rec, req, raw, false)
	if err == nil {
		return rec.Code, rec.Body.Bytes()
	}
	if err == httpx.ErrDefer {
		return 599, []byte(`{"error":"deferred to Node"}`)
	}
	return 500, []byte(`{"error":"` + strings.ReplaceAll(err.Error(), `"`, `'`) + `"}`)
}

func TestU4FixFromTeamOVPreservesCurrentOVBodyAndBotScope(t *testing.T) {
	c, rawURL, key, paths := peopleOVTestClient(t)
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
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	settingBytes, _ := json.Marshal(map[string]any{
		"memory": map[string]any{
			"source": "openviking",
			"openviking": map[string]any{
				"baseUrl": rawURL,
				"apiKey":  key,
			},
		},
	})
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(settingBytes)); err != nil {
		t.Fatal(err)
	}
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })

	botID := "u4ftbot" + strings.ReplaceAll(time.Now().UTC().Format("150405.000"), ".", "")
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	name := "annft" + strings.ReplaceAll(time.Now().UTC().Format("150405.000"), ".", "")
	rel := "people/" + name + ".md"
	ovURI, err := paths.ArchiveFileURI(scope, rel)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), strings.TrimSuffix(ovURI, "/"+rel), true) })

	existingOV := "---\nrole: \"Lead\"\n---\nORIGINAL_OV_TEAM_NOTES_PRESERVE_ME\n"
	if _, err := c.WriteFile(ctx, ovURI, existingOV, "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	defaultPplDir := filepath.Join(home, ".config", "alma", "people")
	if err := os.MkdirAll(defaultPplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultPplDir, name+".md"), []byte("DEFAULT_STALE_LOCAL_NOTES"), 0o644); err != nil {
		t.Fatal(err)
	}

	teamMode := "host"
	teamFn := func(_ context.Context, what string, _ map[string]string) (*jsonx.Object, error) {
		if teamMode == "member" {
			v, _ := jsonx.Parse([]byte(`{"hosting":false,"member":true}`))
			return v.(*jsonx.Object), nil
		}
		raw := `{"hosting":true,"member":false,"value":{"organizer":{"id":"org1","name":"Org","avatar":null},"teamName":"Crew","members":[{"id":"m1","name":"` + name + `","avatar":"` + strings.Repeat("a", 64) + `"}]}}`
		v, _ := jsonx.Parse([]byte(raw))
		return v.(*jsonx.Object), nil
	}
	s := &Service{
		Dir:  func() (string, error) { return defaultPplDir, nil },
		Team: teamFn,
		Fetch: func(_ context.Context, _ string) ([]byte, bool) {
			return []byte("JPEG_BYTES_U4FIX"), true
		},
		DB: func() *sql.DB { return db },
	}
	reg := router.New("")
	s.Register(reg)

	st, body := u4fixPeopleRouterCall(t, reg, http.MethodPost, "/api/people/from-team",
		map[string]any{"memberId": "m1", "botId": botID}, nil)
	if st != 200 {
		t.Errorf("fromTeam OV bot-scoped request failed: st=%d body=%s", st, body)
	}
	fc, found, rerr := c.ReadFile(ctx, ovURI)
	if rerr != nil || !found {
		t.Errorf("fromTeam OV profile missing in bot scope after write: found=%v err=%v", found, rerr)
	}
	if !strings.Contains(fc.Content, "ORIGINAL_OV_TEAM_NOTES_PRESERVE_ME") || !strings.Contains(fc.Content, `role: "Lead"`) {
		t.Errorf("fromTeam clobbered existing OV body/frontmatter with local stub: %q", fc.Content)
	}
	if strings.Contains(fc.Content, "DEFAULT_STALE_LOCAL_NOTES") {
		t.Errorf("fromTeam copied default stale local notes into OV profile: %q", fc.Content)
	}
	if !strings.Contains(fc.Content, `team_member_id: "m1"`) || !strings.Contains(fc.Content, `team: "Crew"`) {
		t.Errorf("fromTeam did not merge team metadata into frontmatter: %q", fc.Content)
	}
	var outObj map[string]any
	_ = json.Unmarshal(body, &outObj)
	personObj, _ := outObj["person"].(map[string]any)
	if personObj == nil {
		t.Errorf("fromTeam response missing person object: %s", body)
	} else {
		pContent, _ := personObj["content"].(string)
		if !strings.Contains(pContent, "ORIGINAL_OV_TEAM_NOTES_PRESERVE_ME") {
			t.Errorf("fromTeam person response content not from confirmed OV result: %+v", personObj)
		}
		if personObj["hasAvatar"] != true {
			t.Errorf("fromTeam bot-scoped person avatar not found in bot avatar dir: %+v", personObj)
		}
	}
	botAvatar := filepath.Join(home, ".config", "alma", "bots", botID, "people", name+".avatar.team.jpg")
	if b, err := os.ReadFile(botAvatar); err != nil || string(b) != "JPEG_BYTES_U4FIX" {
		t.Errorf("bot scope team avatar not written to bot people dir: %q err=%v", b, err)
	}
	defURI, _ := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, rel)
	if _, defFound, _ := c.ReadFile(ctx, defURI); defFound {
		t.Error("bot-scoped fromTeam unexpectedly created default-scope OV person")
	}

	teamMode = "member"
	stM, bodyM := u4fixPeopleRouterCall(t, reg, http.MethodPost, "/api/people/from-team",
		map[string]any{"memberId": "m1", "botId": botID}, nil)
	if stM == 599 || stM == 200 || stM < 400 {
		t.Fatalf("fromTeam OV on member relay must return clean non-defer JSON error (not ErrDefer/599 or 200), got st=%d body=%s", stM, bodyM)
	}
}

func TestU4FixOVListErrorsReturn500NotEmpty200(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"memory":{"source":"openviking"}}')`); err != nil {
		t.Fatal(err)
	}

	t.Run("dir is a regular file not directory", func(t *testing.T) {
		fileDir := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(fileDir, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		reg := router.New("")
		(&Service{Dir: func() (string, error) { return fileDir, nil }, DB: func() *sql.DB { return db }}).Register(reg)
		st, body := u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people", nil, nil)
		if st != 500 {
			t.Fatalf("ovList on regular-file dir must return HTTP 500 not %d: body=%s", st, body)
		}
		if strings.TrimSpace(string(body)) == "[]" {
			t.Fatalf("ovList must never return [] for non-ENOENT directory error: %s", body)
		}
	})

	t.Run("readDirNames permission error returns 500", func(t *testing.T) {
		d := filepath.Join(t.TempDir(), "locked-people")
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
		if err := os.Chmod(d, 0o000); err != nil {
			t.Fatal(err)
		}
		reg := router.New("")
		(&Service{Dir: func() (string, error) { return d, nil }, DB: func() *sql.DB { return db }}).Register(reg)
		st, body := u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people", nil, nil)
		if st != 500 {
			t.Fatalf("ovList on unreadable directory must return HTTP 500 not %d: body=%s", st, body)
		}
	})

	t.Run("missing dir returns 200 empty array", func(t *testing.T) {
		reg := router.New("")
		(&Service{Dir: func() (string, error) { return filepath.Join(home, "missing-people"), nil }, DB: func() *sql.DB { return db }}).Register(reg)
		st, body := u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people", nil, nil)
		if st != 200 || strings.TrimSpace(string(body)) != "[]" {
			t.Fatalf("ovList on missing dir must return 200 []: st=%d body=%s", st, body)
		}
	})
}

func TestU4FixPeopleBuiltinScopeRawAppendAndCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	customDefaultDir := filepath.Join(home, "custom-default-people")

	s := &Service{Dir: func() (string, error) { return customDefaultDir, nil }}
	reg := router.New("")
	s.Register(reg)

	rawFM := "---\nrole: \"dev\"\n---\nDefault person body\n"
	st, body := u4fixPeopleRouterCall(t, reg, http.MethodPut, "/api/people/defaultp", map[string]any{"raw": rawFM}, nil)
	if st != 200 {
		t.Errorf("builtin PUT raw status=%d body=%s", st, body)
	}
	var putOut map[string]any
	_ = json.Unmarshal(body, &putOut)
	if putOut["raw"] != rawFM {
		t.Errorf("builtin PUT raw response missing exact raw field: %s", body)
	}

	st, body = u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people/defaultp", nil, nil)
	if st != 200 {
		t.Errorf("builtin GET status=%d", st)
	}
	var getOut map[string]any
	_ = json.Unmarshal(body, &getOut)
	if getOut["raw"] != rawFM {
		t.Errorf("builtin GET response missing raw field: %s", body)
	}

	st, body = u4fixPeopleRouterCall(t, reg, http.MethodPut, "/api/people/defaultp", map[string]any{"append": "second line"}, nil)
	if st != 200 {
		t.Errorf("builtin PUT {append} status=%d body=%s", st, body)
	}
	fb, ferr := os.ReadFile(filepath.Join(customDefaultDir, "defaultp.md"))
	if ferr != nil || !strings.Contains(string(fb), `role: "dev"`) || !strings.Contains(string(fb), "second line") || !strings.Contains(string(fb), "Default person body") {
		t.Errorf("builtin PUT {append} must append to file keeping frontmatter and existing body: bytes=%q err=%v", fb, ferr)
	}

	botID := "botBuiltinScope1"
	qs := "?botId=" + url.QueryEscape(botID)
	botRaw := "Bot Alice raw line one\n"
	st, body = u4fixPeopleRouterCall(t, reg, http.MethodPut, "/api/people/alice"+qs, map[string]any{"raw": botRaw}, nil)
	if st != 200 {
		t.Errorf("builtin bot PUT status=%d body=%s", st, body)
	}
	botFile := filepath.Join(home, ".config", "alma", "bots", botID, "people", "alice.md")
	if b, err := os.ReadFile(botFile); err != nil || string(b) != botRaw {
		t.Errorf("builtin bot PUT wrote wrong file (want bot dir file): content=%q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(customDefaultDir, "alice.md")); !os.IsNotExist(err) {
		t.Error("builtin bot PUT also wrote default people dir file")
	}

	st, body = u4fixPeopleRouterCall(t, reg, http.MethodPut, "/api/people/alice"+qs, map[string]any{"append": "bot appended line"}, nil)
	if st != 200 {
		t.Errorf("builtin bot PUT append status=%d body=%s", st, body)
	}
	if b, _ := os.ReadFile(botFile); string(b) != botRaw+"bot appended line\n" {
		t.Errorf("builtin bot PUT append bytes mismatch: %q want %q", string(b), botRaw+"bot appended line\n")
	}

	st, _ = u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people/alice", nil, nil)
	if st != 404 {
		t.Errorf("bot people must not appear in default scope GET: got %d", st)
	}
	st, body = u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people?botId="+botID, nil, nil)
	if st != 200 || !strings.Contains(string(body), `"alice"`) {
		t.Errorf("builtin bot list must list bot person: st=%d body=%s", st, body)
	}
	_, bodyDefList := u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people", nil, nil)
	if strings.Contains(string(bodyDefList), `"alice"`) {
		t.Errorf("builtin default list must not list bot person: %s", bodyDefList)
	}
	st, body = u4fixPeopleRouterCall(t, reg, http.MethodGet, "/api/people/alice"+qs, nil, nil)
	if st != 200 || !strings.Contains(string(body), "bot appended line") {
		t.Errorf("builtin bot get must return appended content: st=%d body=%s", st, body)
	}

	srv := httptest.NewServer(peopleTestHandler(reg))
	t.Cleanup(srv.Close)
	cliPath := filepath.Join("..", "..", "..", "bin", "alma")
	absCLI, err := filepath.Abs(cliPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := osexec.CommandContext(ctx, "/usr/bin/node", absCLI, "people", "show", "defaultp")
	cmd.Env = []string{
		"PATH=/usr/bin:/bin", "HOME=" + home, "ALMA_DATA_DIR=" + filepath.Join(home, "data"),
		"ALMA_API_URL=" + srv.URL,
	}
	outBytes, runErr := cmd.CombinedOutput()
	out := string(outBytes)
	if runErr != nil {
		t.Errorf("alma people show CLI failed: %v out=%s", runErr, out)
	}
	if !strings.Contains(out, `role: "dev"`) {
		t.Errorf("alma people show builtin dropped frontmatter (raw contract broken): out=%q", out)
	}

	st, _ = u4fixPeopleRouterCall(t, reg, http.MethodDelete, "/api/people/alice"+qs, nil, nil)
	if st != 200 {
		t.Errorf("builtin bot delete failed: st=%d", st)
	}
	if _, err := os.Stat(botFile); !os.IsNotExist(err) {
		t.Error("builtin bot delete did not remove bot-scope person file")
	}
}
