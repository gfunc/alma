package people

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

func u4r2PeopleReq(t *testing.T, reg *router.Registry, method, target string, body any, headers map[string]string) (int, string) {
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
	rt := reg.Lookup(req)
	if rt == nil {
		return 404, `{"error":"route not found"}`
	}
	var passBody []byte
	if rt.WantBody {
		passBody = raw
	}
	rec := httptest.NewRecorder()
	err := rt.Handler(rec, req, passBody, false)
	if err != nil {
		if errors.Is(err, httpx.ErrDefer) {
			return 599, `{"error":"deferred"}`
		}
		return 500, `{"error":"handler error"}`
	}
	return rec.Code, rec.Body.String()
}

func u4r2PeopleOVSetup(t *testing.T, team TeamReadFunc) (*router.Registry, *openviking.Client, memscope.Paths, *sql.DB, string) {
	t.Helper()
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
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })

	u4r2WritePeopleSource(t, db, "openviking", rawURL, key)
	s := &Service{
		Dir:  func() (string, error) { return filepath.Join(home, ".config", "alma", "people"), nil },
		DB:   func() *sql.DB { return db },
		Team: team,
	}
	reg := router.New("")
	s.Register(reg)
	return reg, c, paths, db, home
}

func u4r2WritePeopleSource(t *testing.T, db *sql.DB, source, rawURL, key string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"memory": map[string]any{
			"source":     source,
			"openviking": map[string]any{"baseUrl": rawURL, "apiKey": key},
		},
	})
	if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(b)); err != nil {
		t.Fatal(err)
	}
}

func u4r2HasBackupWithBytes(t *testing.T, dataDir string, want []byte) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(filepath.Join(dataDir, "ov-backup"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, rerr := os.ReadFile(p); rerr == nil && bytes.Equal(b, want) {
			found = true
		}
		return nil
	})
	return found
}

func TestU4R2DeleteBodyTurnTokenScope(t *testing.T) {
	botA := "botAr2del" + strings.ToLower(time.Now().UTC().Format("150405"))
	botB := "botBr2del" + strings.ToLower(time.Now().UTC().Format("150405"))
	tokA := "u4r2-token-botA-" + botA

	vkey := &struct{ name string }{"u4r2peopledelete"}
	turnauth.Register(vkey, func(tok string) (turnauth.Identity, bool) {
		if tok == tokA {
			return turnauth.Identity{BotID: botA, ThreadID: "th_del_a"}, true
		}
		return turnauth.Identity{}, false
	})
	t.Cleanup(func() { turnauth.Unregister(vkey) })

	reg, c, paths, db, home := u4r2PeopleOVSetup(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	nameB := "personbr2del"
	scopeB := memscope.Scope{Kind: memscope.ScopeBot, BotID: botB}
	uriB, err := paths.ArchiveFileURI(scopeB, "people/"+nameB+".md")
	if err != nil {
		t.Fatal(err)
	}
	rootB := strings.TrimSuffix(uriB, "/people/")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), rootB, true) })
	if _, err := c.WriteFile(ctx, uriB, "BOT_B_OV_PERSON_SECRET_KEEP\n", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}

	st, body := u4r2PeopleReq(t, reg, "DELETE", "/api/people/"+nameB+"?botId="+botB, map[string]any{"turnToken": tokA}, nil)
	if st != 403 {
		t.Errorf("DELETE with body-only bot A token targeting bot B must be 403, got st=%d body=%s", st, body)
	}
	if _, found, rerr := c.ReadFile(ctx, uriB); rerr != nil || !found {
		t.Errorf("bot B OV person was deleted by bot A body token: found=%v err=%v", found, rerr)
	}

	st, body = u4r2PeopleReq(t, reg, "DELETE", "/api/people/"+nameB+"?botId="+botB, map[string]any{"turnToken": "forged-body-token-r2"}, nil)
	if st != 401 {
		t.Errorf("DELETE with forged body-only turnToken must be 401, got st=%d body=%s", st, body)
	}
	if _, found, rerr := c.ReadFile(ctx, uriB); rerr != nil || !found {
		t.Errorf("bot B OV person deleted by forged body token: found=%v err=%v", found, rerr)
	}

	scopeA := memscope.Scope{Kind: memscope.ScopeBot, BotID: botA}
	nameA := "personar2del"
	uriA, err := paths.ArchiveFileURI(scopeA, "people/"+nameA+".md")
	if err != nil {
		t.Fatal(err)
	}
	rootA := strings.TrimSuffix(uriA, "/people/")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), rootA, true) })
	if _, err := c.WriteFile(ctx, uriA, "BOT_A_OWN_PERSON_DELETE_ME\n", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	st, body = u4r2PeopleReq(t, reg, "DELETE", "/api/people/"+nameA, map[string]any{"turnToken": tokA}, nil)
	if st != 200 {
		t.Errorf("DELETE with body-only own token and omitted botId must use token scope and return 200, got st=%d body=%s", st, body)
	}
	if _, found, rerr := c.ReadFile(ctx, uriA); rerr != nil || found {
		t.Errorf("bot A own OV person should be deleted with own body token: found=%v err=%v", found, rerr)
	}

	// Builtin source: body-only token must scope local delete to token's bot dir, not default global people dir.
	u4r2WritePeopleSource(t, db, "builtin", "http://127.0.0.1:1", "unused")
	localBotA := filepath.Join(home, ".config", "alma", "bots", botA, "people", "localownr2.md")
	localGlobal := filepath.Join(home, ".config", "alma", "people", "localownr2.md")
	for _, p := range []string{localBotA, localGlobal} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("LOCAL_PERSON_MARKER_R2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, body = u4r2PeopleReq(t, reg, "DELETE", "/api/people/localownr2", map[string]any{"turnToken": tokA}, nil)
	if st != 200 {
		t.Errorf("builtin DELETE with own body token status = %d body=%s", st, body)
	}
	if _, err := os.Stat(localBotA); !os.IsNotExist(err) {
		t.Errorf("builtin DELETE with own body token left bot A local person file behind: err=%v", err)
	}
	if b, err := os.ReadFile(localGlobal); err != nil || string(b) != "LOCAL_PERSON_MARKER_R2\n" {
		t.Errorf("builtin DELETE with bot A body token touched default global person file: %q err=%v", b, err)
	}
}

func TestU4R2AppendBeforeMigrationPreservesLocal(t *testing.T) {
	reg, c, paths, _, home := u4r2PeopleOVSetup(t, nil)
	dataDir := filepath.Join(home, "alma-data")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	name1 := "annappendr2"
	rel1 := "people/" + name1 + ".md"
	uri1, err := paths.ArchiveFileURI(scopeDef, rel1)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.DeleteFile(ctx, uri1, false)
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri1, false) })

	mirror1 := filepath.Join(home, ".config", "alma", "people", name1+".md")
	localOrig1 := []byte("ORIGINAL_NOTES_PREMIG_R2\nlocal line two preserved\n")
	if err := os.MkdirAll(filepath.Dir(mirror1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mirror1, localOrig1, 0o644); err != nil {
		t.Fatal(err)
	}

	stCode, body := u4r2PeopleReq(t, reg, "PUT", "/api/people/"+name1, map[string]any{"append": "NEW_FACT_AFTER_APPEND_R2"}, nil)
	if stCode != 200 {
		t.Fatalf("append PUT before migration failed: st=%d body=%s", stCode, body)
	}
	fc, found, rerr := c.ReadFile(ctx, uri1)
	if rerr != nil || !found {
		t.Fatalf("OV person missing after append: found=%v err=%v", found, rerr)
	}
	if !strings.Contains(fc.Content, "ORIGINAL_NOTES_PREMIG_R2") || !strings.Contains(fc.Content, "NEW_FACT_AFTER_APPEND_R2") {
		t.Errorf("OV profile after pre-migration append lost original local notes: %q", fc.Content)
	}
	m1After, _ := os.ReadFile(mirror1)
	if !strings.Contains(string(m1After), "ORIGINAL_NOTES_PREMIG_R2") || !strings.Contains(string(m1After), "NEW_FACT_AFTER_APPEND_R2") {
		t.Errorf("local mirror after pre-migration append lost original notes: %q", string(m1After))
	}
	if !u4r2HasBackupWithBytes(t, dataDir, localOrig1) {
		t.Errorf("pre-preserve backup of divergent local bytes not found under ov-backup")
	}

	name2 := "bobrawr2"
	rel2 := "people/" + name2 + ".md"
	uri2, err := paths.ArchiveFileURI(scopeDef, rel2)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.DeleteFile(ctx, uri2, false)
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri2, false) })

	mirror2 := filepath.Join(home, ".config", "alma", "people", name2+".md")
	localOrig2 := []byte("EXPLICIT_ORIG_NOTES_R2_UNIQUE_BYTES\n")
	if err := os.WriteFile(mirror2, localOrig2, 0o644); err != nil {
		t.Fatal(err)
	}
	stCode, body = u4r2PeopleReq(t, reg, "PUT", "/api/people/"+name2, map[string]any{"raw": "EXPLICIT_FULL_REPLACEMENT_R2"}, nil)
	if stCode != 200 {
		t.Fatalf("explicit raw PUT failed: st=%d body=%s", stCode, body)
	}
	fc2, found2, rerr2 := c.ReadFile(ctx, uri2)
	if rerr2 != nil || !found2 || fc2.Content != "EXPLICIT_FULL_REPLACEMENT_R2" {
		t.Errorf("explicit raw PUT must not merge old local bytes into OV content: found=%v content=%q err=%v", found2, fc2.Content, rerr2)
	}
	m2After, _ := os.ReadFile(mirror2)
	if string(m2After) != "EXPLICIT_FULL_REPLACEMENT_R2" {
		t.Errorf("explicit raw PUT local mirror = %q", string(m2After))
	}
	if !u4r2HasBackupWithBytes(t, dataDir, localOrig2) {
		t.Errorf("explicit overwrite of unsynced local person must leave byte-identical backup under ov-backup")
	}
}

func TestU4R2FromTeamFrontmatterAndBotQuery(t *testing.T) {
	teamJSON := `{"hosting":true,"member":false,"value":{"organizer":{"id":"org1","name":"Boss","avatar":null},"members":[{"id":"m1","name":"CaseyR2","avatar":null}],"teamName":"CrewR2"}}`
	team := func(_ context.Context, _ string, _ map[string]string) (*jsonx.Object, error) {
		v, err := jsonx.Parse([]byte(teamJSON))
		if err != nil {
			return nil, err
		}
		o, ok := jsonx.AsObject(v)
		if !ok {
			return nil, errors.New("bad team fixture")
		}
		return o, nil
	}
	reg, c, paths, _, _ := u4r2PeopleOVSetup(t, team)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	botID := "botftqueryr2"
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	rel := "people/CaseyR2.md"
	uri, err := paths.ArchiveFileURI(scope, rel)
	if err != nil {
		t.Fatal(err)
	}
	rootURI := strings.TrimSuffix(uri, "/people/")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), rootURI, true) })

	cur := "---\nrole: \"Lead\"\ntags:\n  - alpha\n  - beta\n# keep this comment intact\nteam_member_id: \"old-id\"\n---\nBODY_NOTES_KEEP_BYTE_IDENTICAL\n"
	if _, err := c.WriteFile(ctx, uri, cur, "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}

	st, body := u4r2PeopleReq(t, reg, "POST", "/api/people/from-team?botId="+botID, map[string]any{"memberId": "m1"}, nil)
	if st != 200 {
		t.Fatalf("from-team with query-only botId failed: st=%d body=%s", st, body)
	}
	fc, found, rerr := c.ReadFile(ctx, uri)
	if rerr != nil || !found {
		t.Fatalf("from-team OV target not found in query botId scope: found=%v err=%v", found, rerr)
	}
	for _, want := range []string{
		"tags:\n  - alpha\n  - beta\n",
		"# keep this comment intact\n",
		"role: \"Lead\"\n",
		`team_member_id: "m1"`,
		`team: "CrewR2"`,
		"BODY_NOTES_KEEP_BYTE_IDENTICAL",
	} {
		if !strings.Contains(fc.Content, want) {
			t.Errorf("from-team merge output missing exact fragment %q; got content:\n%s", want, fc.Content)
		}
	}
	if strings.Contains(fc.Content, "old-id") {
		t.Errorf("from-team merge left stale team_member_id value: %s", fc.Content)
	}
}
