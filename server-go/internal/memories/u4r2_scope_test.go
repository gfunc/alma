package memories

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

func u4r2SaveAndRestoreOV(t *testing.T, f *u4fxFixture, scope memscope.Scope, rel string) string {
	t.Helper()
	uri, err := f.paths.ArchiveFileURI(scope, rel)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	fc, found, rerr := f.c.ReadFile(ctx, uri)
	if rerr != nil {
		t.Fatal(rerr)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		if found {
			_, _ = f.c.WriteFile(cctx, uri, fc.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(cctx, uri, false)
		}
	})
	return uri
}

func TestU4R2ExpectedVersionNullAndSourceSwitch(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	uriUser := u4r2SaveAndRestoreOV(t, f, scopeDef, "USER.md")
	uriMem := u4r2SaveAndRestoreOV(t, f, scopeDef, "MEMORY.md")

	if _, err := f.c.WriteFile(ctx, uriUser, "OV_ORIGINAL_USER_VERSIONED_R2", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.WriteFile(ctx, uriMem, "OV_ORIGINAL_MEMORY_VERSIONED_R2", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}

	st, body, _ := u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-user", map[string]any{"content": "NULL_SHOULD_NOT_WRITE", "expectedVersion": nil}, nil)
	if st != 400 {
		t.Errorf("PUT ov-user expectedVersion:null must be 400, got st=%d body=%s", st, body)
	}
	if fc, _, _ := f.c.ReadFile(ctx, uriUser); fc.Content != "OV_ORIGINAL_USER_VERSIONED_R2" {
		t.Errorf("expectedVersion:null PUT ov-user modified OV USER.md: %q", fc.Content)
	}

	st, body, _ = u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-file", map[string]any{"rel": "MEMORY.md", "content": "NULL_SHOULD_NOT_WRITE", "expectedVersion": nil}, nil)
	if st != 400 {
		t.Errorf("PUT ov-file expectedVersion:null must be 400, got st=%d body=%s", st, body)
	}
	if fc, _, _ := f.c.ReadFile(ctx, uriMem); fc.Content != "OV_ORIGINAL_MEMORY_VERSIONED_R2" {
		t.Errorf("expectedVersion:null PUT ov-file modified OV MEMORY.md: %q", fc.Content)
	}

	// Switch source to builtin: versioned drafts from OV must get 409 and never write local builtin files.
	builtinSettings := ovBaseSettings(f.rawURL, f.key)
	builtinSettings["source"] = "builtin"
	if err := ovWriteSettings(f.db, builtinSettings); err != nil {
		t.Fatal(err)
	}
	homeCfg := filepath.Join(f.home, ".config", "alma")
	if err := os.MkdirAll(homeCfg, 0o755); err != nil {
		t.Fatal(err)
	}
	localUser := filepath.Join(homeCfg, "USER.md")
	localMem := filepath.Join(homeCfg, "MEMORY.md")
	if err := os.WriteFile(localUser, []byte("BUILTIN_USER_SENTINEL_KEEP\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localMem, []byte("BUILTIN_MEM_SENTINEL_KEEP\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, body, _ = u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-user", map[string]any{"content": "OV_DRAFT_OVERWRITE_LOCAL", "expectedVersion": 99}, nil)
	if st != 409 {
		t.Errorf("versioned ov-user PUT after source switch to builtin must be 409, got st=%d body=%s", st, body)
	}
	if b, _ := os.ReadFile(localUser); string(b) != "BUILTIN_USER_SENTINEL_KEEP\n" {
		t.Errorf("source-changed versioned ov-user PUT overwrote local USER.md: %q", string(b))
	}

	st, body, _ = u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-file", map[string]any{"rel": "MEMORY.md", "content": "OV_DRAFT_OVERWRITE_LOCAL", "expectedVersion": 99}, nil)
	if st != 409 {
		t.Errorf("versioned ov-file PUT after source switch to builtin must be 409, got st=%d body=%s", st, body)
	}
	if b, _ := os.ReadFile(localMem); string(b) != "BUILTIN_MEM_SENTINEL_KEEP\n" {
		t.Errorf("source-changed versioned ov-file PUT overwrote local MEMORY.md: %q", string(b))
	}

	// Absent expectedVersion on builtin compatibility path still works.
	st, body, _ = u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-user", map[string]any{"content": "HOST_COMPAT_BUILTIN_OK"}, nil)
	if st != 200 {
		t.Errorf("absent expectedVersion on builtin PUT ov-user should stay 200 compat, got st=%d body=%s", st, body)
	}
	if b, _ := os.ReadFile(localUser); string(b) != "HOST_COMPAT_BUILTIN_OK" {
		t.Errorf("builtin compat write did not write expected content: %q", string(b))
	}
}

func TestU4R2GlobalUserReadOnlyTokenScope(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	botID := "botPartnerR2Global"
	ts := bots.NewTurnTokenStore()
	t.Cleanup(func() { turnauth.Unregister(ts); ts.Clear() })
	botTok := ts.Issue(bots.TurnTokenIdentity{BotID: botID, ThreadID: "th_partner_r2_global"})

	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	scopeBot := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	uriGlobal := u4r2SaveAndRestoreOV(t, f, scopeDef, "USER.md")
	uriBot, err := f.paths.ArchiveFileURI(scopeBot, "USER.md")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), uriBot, false) })

	if _, err := f.c.WriteFile(ctx, uriGlobal, "OWNER_GLOBAL_ID_U4R2\n", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.WriteFile(ctx, uriBot, "PARTNER_BOT_USER_U4R2\n", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	hdrTok := map[string]string{"X-Alma-Turn-Token": botTok}

	st, body, o := u4fxHTTP(t, f.srv, "GET", "/api/memories/ov-user?global=1", nil, hdrTok)
	if st != 200 || o == nil || o.Val("content") != "OWNER_GLOBAL_ID_U4R2\n" {
		t.Errorf("GET ov-user?global=1 with custom-bot token must return global owner USER.md: st=%d body=%s", st, body)
	}
	if strings.Contains(string(body), "PARTNER_BOT_USER_U4R2") {
		t.Errorf("global=1 response contains partner USER.md: %s", body)
	}

	st, body, o = u4fxHTTP(t, f.srv, "GET", "/api/memories/ov-user", nil, hdrTok)
	if st != 200 || o == nil || o.Val("content") != "PARTNER_BOT_USER_U4R2\n" {
		t.Errorf("plain GET ov-user with custom-bot token must return bot scope USER.md: st=%d body=%s", st, body)
	}

	cliEnv := []string{"ALMA_TURN_TOKEN=" + botTok, "ALMA_BOT_ID=" + botID}
	out, code := u4fxCLI(t, f.srv.URL, f.home, f.dataDir, cliEnv, "user", "show", "--global")
	if code != 0 || !strings.Contains(out, "OWNER_GLOBAL_ID_U4R2") || strings.Contains(out, "PARTNER_BOT_USER_U4R2") {
		t.Errorf("alma user show --global with bot token must print global owner text, code=%d out=%q", code, out)
	}
	out, code = u4fxCLI(t, f.srv.URL, f.home, f.dataDir, cliEnv, "user", "show")
	if code != 0 || !strings.Contains(out, "PARTNER_BOT_USER_U4R2") {
		t.Errorf("alma user show with bot token must print bot partner text, code=%d out=%q", code, out)
	}

	st, body, _ = u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-user?global=1", map[string]any{"content": "WRITE_BYPASS_ATTEMPT"}, hdrTok)
	if st != 403 && st != 401 {
		t.Errorf("PUT ov-user?global=1 with bot token must still be refused (403/401), got st=%d body=%s", st, body)
	}
	if fc, _, _ := f.c.ReadFile(ctx, uriGlobal); fc.Content != "OWNER_GLOBAL_ID_U4R2\n" {
		t.Errorf("PUT ov-user?global=1 modified global USER.md: %q", fc.Content)
	}

	st, _, _ = u4fxHTTP(t, f.srv, "GET", "/api/memories/ov-user?global=1&botId=otherBotR2", nil, hdrTok)
	if st != 400 && st != 403 {
		t.Errorf("GET ov-user?global=1 with conflicting botId must be 400/403, got st=%d", st)
	}
}

type u4r2ErrBatchReader struct{}

func (u4r2ErrBatchReader) ReadBatch(_ context.Context, uris []string) map[string]persona.FileResult {
	out := map[string]persona.FileResult{}
	for _, u := range uris {
		out[u] = persona.FileResult{Err: errors.New("injected degraded outage")}
	}
	return out
}

func TestU4R2APIKeyRotationAndSettingsSnapshot(t *testing.T) {
	t.Run("ConfigHash and cache dir and owner sidecar bind to apiKey", func(t *testing.T) {
		f := newU4fxFixture(t, "", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		setKey := func(k string) {
			s := ovBaseSettings(f.rawURL, k)
			if err := ovWriteSettings(f.db, s); err != nil {
				t.Fatal(err)
			}
		}
		setKey("key-alpha-u4r2")
		hashA := persona.ConfigHashForDB(f.db)
		dirA := persona.ConfigCacheDirForDB(f.dataDir, f.db)
		setKey("key-beta-u4r2")
		hashB := persona.ConfigHashForDB(f.db)
		dirB := persona.ConfigCacheDirForDB(f.dataDir, f.db)
		if hashA == hashB {
			t.Errorf("ConfigHashForDB did not change when only apiKey changed")
		}
		if dirA == dirB {
			t.Errorf("ConfigCacheDirForDB did not change when only apiKey changed")
		}

		// Warm a synced owner mirror and healthy snapshot under keyA.
		setKey(f.key)
		uriUser := u4r2SaveAndRestoreOV(t, f, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md")
		uriMem := u4r2SaveAndRestoreOV(t, f, memscope.Scope{Kind: memscope.ScopeDefault}, "MEMORY.md")
		if _, err := f.c.WriteFile(ctx, uriUser, "OWNER_KEY_A_USER_R2\n", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.c.WriteFile(ctx, uriMem, "MEMORY_KEY_A_SECRET_LONG_CONTENT_R2\n", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		st, body, _ := u4fxHTTP(t, f.srv, "GET", "/api/memories/ov-user", nil, nil)
		if st != 200 {
			t.Fatalf("warm GET ov-user failed: st=%d body=%s", st, body)
		}
		depsA, err := persona.OVDepsForDB(ctx, f.db, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := persona.LoadOV(ctx, persona.Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, depsA); err != nil {
			t.Fatal(err)
		}
		mirrorPath := filepath.Join(f.home, ".config", "alma", "USER.md")
		if !persona.OwnerMirrorAllowed(f.db, mirrorPath, f.dataDir) {
			t.Fatalf("precondition: owner mirror should be allowed right after confirmed sync under keyA")
		}

		setKey("rotated-key-beta-u4r2")
		if persona.OwnerMirrorAllowed(f.db, mirrorPath, f.dataDir) {
			t.Errorf("OwnerMirrorAllowed stayed true after apiKey rotation")
		}
		if persona.OwnerMirrorValid(mirrorPath, f.dataDir) {
			t.Errorf("OwnerMirrorValid stayed true after apiKey rotation")
		}
		degDeps := persona.OVDeps{
			Reader:   u4r2ErrBatchReader{},
			Paths:    depsA.Paths,
			Timeout:  200 * time.Millisecond,
			CacheDir: persona.ConfigCacheDirForDB(f.dataDir, f.db),
		}
		deg, err := persona.LoadOV(ctx, persona.Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, degDeps)
		if err != nil || !deg.Degraded {
			t.Fatalf("degraded LoadOV failed to run: err=%v degraded=%v", err, deg.Degraded)
		}
		if strings.Contains(deg.Context.FileMemoryContext, "MEMORY_KEY_A_SECRET_LONG_CONTENT_R2") || strings.Contains(deg.Context.UserContext, "OWNER_KEY_A_USER_R2") {
			t.Errorf("degraded LoadOV after apiKey rotation read keyA snapshot cache dir")
		}
	})

	t.Run("rotated apiKey client sends new X-API-Key on wire", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "data"))
		if err := os.MkdirAll(filepath.Join(home, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(filepath.Join(home, "data", store.DBFile))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var keysSeen []string
		fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keysSeen = append(keysSeen, r.Header.Get("X-API-Key"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/health" {
				io.WriteString(w, `{"status":"ok","account_id":"acc_wire","user_id":"u4r2wireuser"}`)
				return
			}
			io.WriteString(w, `{"status":"ok","result":"ok"}`)
		}))
		t.Cleanup(fakeSrv.Close)

		setCfg := func(k string) {
			s := ovBaseSettings(fakeSrv.URL, k)
			if err := ovWriteSettings(db, s); err != nil {
				t.Fatal(err)
			}
		}
		setCfg("wire-key-one-u4r2")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, _, _, err := persona.ResolveOVClient(ctx, db); err != nil {
			t.Fatalf("first ResolveOVClient failed: %v", err)
		}
		setCfg("wire-key-two-u4r2")
		c2, _, _, err := persona.ResolveOVClient(ctx, db)
		if err != nil {
			t.Fatalf("second ResolveOVClient failed: %v", err)
		}
		_, _, _ = c2.ReadFile(ctx, "viking://user/u4r2wireuser/resources/alma/default/USER.md")
		mu.Lock()
		allKeys := append([]string(nil), keysSeen...)
		mu.Unlock()
		if len(allKeys) == 0 || allKeys[len(allKeys)-1] != "wire-key-two-u4r2" {
			t.Errorf("second apiKey client sent stale X-API-Key on content read: keys=%v", allKeys)
		}
	})

	t.Run("mid-request settings switch never mixes client and cache namespace", func(t *testing.T) {
		var mu sync.Mutex
		var f *u4fxFixture
		armed := false
		fired := false
		hook := func(r *http.Request, _ []byte) (int, string) {
			if r.URL.Path != "/health" {
				return 0, ""
			}
			mu.Lock()
			defer mu.Unlock()
			if armed && !fired && f != nil {
				fired = true
				cfg := OpenVikingSettingsFromDB(f.db)
				s := ovBaseSettings(f.rawURL, cfg.APIKey)
				_ = ovWriteSettings(f.db, s)
			}
			return 0, ""
		}
		f = newU4fxFixture(t, "", hook)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
		uriUser := u4r2SaveAndRestoreOV(t, f, scopeDef, "USER.md")
		if _, err := f.c.WriteFile(ctx, uriUser, "PRE_RACE_USER_R2\n", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		origHash := persona.ConfigHashForDB(f.db)
		origCacheDir := persona.ConfigCacheDirForDB(f.dataDir, f.db)

		mu.Lock()
		armed = true
		mu.Unlock()

		stCode, body, _ := u4fxHTTP(t, f.srv, "PUT", "/api/memories/ov-user", map[string]any{"content": "MID_RACE_PROFILE_CONTENT_R2"}, nil)
		if stCode != 200 {
			t.Fatalf("PUT ov-user in race test failed: st=%d body=%s", stCode, body)
		}
		mu.Lock()
		didFire := fired
		mu.Unlock()
		if !didFire {
			t.Fatal("test hook did not fire during client resolution")
		}

		newHash := persona.ConfigHashForDB(f.db)
		if newHash == origHash {
			t.Fatal("test precondition expects settings switch to change cfgHash")
		}

		sidecarRaw, serr := os.ReadFile(filepath.Join(f.dataDir, "ov-cache", "user_md_sync.json"))
		if serr != nil {
			t.Fatalf("sidecar file missing after confirmed write: %v", serr)
		}
		var sf struct {
			Entries map[string]struct {
				CfgHash string `json:"cfgHash"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(sidecarRaw, &sf); err != nil {
			t.Fatal(err)
		}
		mirrorKey := filepath.Clean(filepath.Join(f.home, ".config", "alma", "USER.md"))
		e, hasEntry := sf.Entries[mirrorKey]
		if !hasEntry {
			t.Fatalf("no sidecar entry for mirror %s: %s", mirrorKey, string(sidecarRaw))
		}
		if e.CfgHash != origHash || e.CfgHash == newHash {
			t.Errorf("sidecar published with cfgHash=%s, want client A snapshot cfgHash=%s (not post-switch %s)", e.CfgHash, origHash, newHash)
		}

		manA, rerrA := os.ReadFile(filepath.Join(origCacheDir, "snapshots.json"))
		if rerrA != nil || !strings.Contains(string(manA), "MID_RACE_PROFILE_CONTENT_R2") {
			t.Errorf("snapshot manifest under original cfgHash cache dir missing confirmed write: err=%v", rerrA)
		}
		newCacheDir := persona.ConfigCacheDirForDB(f.dataDir, f.db)
		if manB, rerrB := os.ReadFile(filepath.Join(newCacheDir, "snapshots.json")); rerrB == nil && strings.Contains(string(manB), "MID_RACE_PROFILE_CONTENT_R2") {
			t.Errorf("client A's confirmed bytes were published into post-switch cfgHashB cache dir manifest: %s", string(manB))
		}
	})
}
