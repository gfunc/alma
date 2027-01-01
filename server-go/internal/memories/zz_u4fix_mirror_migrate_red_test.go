package memories

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/turnprompt"
)

func u4fxHoldProxy(t *testing.T, target string, hold *atomic.Bool) *httptest.Server {
	t.Helper()
	up := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold.Load() {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(4 * time.Second):
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
		}
		raw, _ := io.ReadAll(r.Body)
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(target, "/")+r.URL.RequestURI(), bytes.NewReader(raw))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k, vs := range r.Header {
			lk := strings.ToLower(k)
			if lk == "host" || lk == "connection" || lk == "content-length" {
				continue
			}
			for _, v := range vs {
				upReq.Header.Add(k, v)
			}
		}
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		for k, vs := range resp.Header {
			lk := strings.ToLower(k)
			if lk == "content-length" || lk == "connection" || lk == "transfer-encoding" {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func u4fxDecodePersonaResult(t *testing.T, raw []byte) *persona.Context {
	t.Helper()
	var out struct {
		Result *persona.Context `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Result == nil {
		t.Fatalf("persona bridge response missing result: err=%v body=%s", err, raw)
	}
	return out.Result
}

func u4fxInt64Val(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	}
	return -1
}

func TestU4FixP0_3CrossTenantCacheOwnerAndSameEndpointBlackhole(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx := context.Background()

	runID := ovRandHex(4)
	userMarker := "TENANT_A_USER_MARKER_" + runID
	memMarker := "TENANT_A_MEM_MARKER_" + runID
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	userURI, memURI := f.scopeURIs(scopeDef)
	prevU, prevUF, _ := f.c.ReadFile(ctx, userURI)
	prevM, prevMF, _ := f.c.ReadFile(ctx, memURI)
	t.Cleanup(func() {
		if prevUF {
			_, _ = f.c.WriteFile(context.Background(), userURI, prevU.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), userURI, false)
		}
		if prevMF {
			_, _ = f.c.WriteFile(context.Background(), memURI, prevM.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), memURI, false)
		}
	})

	var hold atomic.Bool
	p := u4fxHoldProxy(t, f.rawURL, &hold)
	f.setSettingsSource(p.URL, "openviking")
	if _, err := f.db.Exec(`INSERT OR IGNORE INTO chat_threads (id, is_incognito) VALUES ('th-u4fix-iso', 0)`); err != nil {
		t.Fatal(err)
	}

	wantUser := "---\nname: TenantAOwner\n---\n" + userMarker + "\n"
	wantMem := userMarker + " " + memMarker + " curated memory body line\n"
	st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": wantUser}, nil)
	if st != 200 {
		t.Fatalf("seed PUT ov-user failed: %d %s", st, raw)
	}
	st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file", map[string]any{"rel": "MEMORY.md", "content": wantMem}, nil)
	if st != 200 {
		t.Fatalf("seed PUT ov-file MEMORY.md failed: %d %s", st, raw)
	}

	personaBody := map[string]any{"workspacePath": "", "today": "2026-12-27", "yesterday": "2026-12-26"}
	nowMs := float64(time.Date(2026, 12, 27, 10, 0, 0, 0, time.Local).UnixMilli())
	turnBody := map[string]any{"threadId": "th-u4fix-iso", "nowMs": nowMs}

	st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPost, persona.BridgePath, personaBody, nil)
	if st != 200 {
		t.Fatalf("warm persona bridge status=%d body=%s", st, raw)
	}
	warmP := u4fxDecodePersonaResult(t, raw)
	if !strings.Contains(warmP.UserContext, userMarker) || !strings.Contains(warmP.FileMemoryContext, memMarker) {
		t.Fatalf("warm persona missing seeded OV markers: %+v", warmP)
	}

	st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPost, turnprompt.BridgePath, turnBody, nil)
	if st != 200 {
		t.Fatalf("warm turn bridge status=%d body=%s", st, raw)
	}
	var warmTurnRes struct {
		Result *struct {
			SystemPrompt      string `json:"systemPrompt"`
			FileMemoryContext string `json:"fileMemoryContext"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &warmTurnRes); err != nil || warmTurnRes.Result == nil {
		t.Fatalf("warm turn bridge result missing: err=%v body=%s", err, raw)
	}

	mirror := filepath.Join(f.home, ".config", "alma", "USER.md")
	if !persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) || !persona.OwnerMirrorValid(mirror, f.dataDir) {
		t.Fatal("warmed synced mirror must pass owner checks on same config")
	}

	t.Run("same endpoint proxy blackhole is byte-identical and owner stays valid", func(t *testing.T) {
		hold.Store(true)
		defer hold.Store(false)
		t0 := time.Now()
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPost, persona.BridgePath, personaBody, nil)
		dt := time.Since(t0)
		if st != 200 {
			t.Fatalf("same-endpoint blackhole persona status=%d body=%s", st, raw)
		}
		gotP := u4fxDecodePersonaResult(t, raw)
		if *gotP != *warmP {
			t.Fatalf("same-endpoint degraded Context differs from warm Context:\nwarm=%+v\ngot =%+v", *warmP, *gotP)
		}
		if dt > 850*time.Millisecond {
			t.Fatalf("same-endpoint blackhole elapsed %v > 850ms", dt)
		}
		t1 := time.Now()
		st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPost, turnprompt.BridgePath, turnBody, nil)
		dtTurn := time.Since(t1)
		if st != 200 {
			t.Fatalf("same-endpoint blackhole turn status=%d body=%s", st, raw)
		}
		var gotTurn struct {
			Result *struct {
				SystemPrompt      string `json:"systemPrompt"`
				FileMemoryContext string `json:"fileMemoryContext"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &gotTurn); err != nil || gotTurn.Result == nil {
			t.Fatalf("same-endpoint blackhole turn result missing: %v %s", err, raw)
		}
		if gotTurn.Result.SystemPrompt != warmTurnRes.Result.SystemPrompt || gotTurn.Result.FileMemoryContext != warmTurnRes.Result.FileMemoryContext {
			t.Fatal("same-endpoint blackhole turn prompt differs from warm")
		}
		if dtTurn > 850*time.Millisecond {
			t.Fatalf("same-endpoint blackhole turn elapsed %v > 850ms", dtTurn)
		}
		if !persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) {
			t.Fatal("owner mirror must stay valid during same-endpoint outage")
		}
	})

	t.Run("cross endpoint tenant switch never leaks A snapshots or owner trust", func(t *testing.T) {
		var holdB atomic.Bool
		holdB.Store(true)
		bhB := u4fxHoldProxy(t, f.rawURL, &holdB)
		f.setSettingsSource(bhB.URL, "openviking")

		t0 := time.Now()
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPost, persona.BridgePath, personaBody, nil)
		dt := time.Since(t0)
		if st != 200 {
			t.Fatalf("tenant B blackhole persona status=%d body=%s", st, raw)
		}
		gotP := u4fxDecodePersonaResult(t, raw)
		if strings.Contains(gotP.UserContext, userMarker) || strings.Contains(gotP.FileMemoryContext, memMarker) || strings.Contains(gotP.UserContext, memMarker) {
			t.Fatalf("cross-tenant degraded LoadOV leaked tenant A memory/user content: user=%q mem=%q", gotP.UserContext, gotP.FileMemoryContext)
		}
		if dt > 850*time.Millisecond {
			t.Fatalf("cross-endpoint blackhole persona elapsed %v > 850ms", dt)
		}

		st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPost, turnprompt.BridgePath, turnBody, nil)
		if st != 200 || strings.Contains(string(raw), memMarker) || strings.Contains(string(raw), userMarker) {
			t.Fatalf("cross-tenant GatherContext leaked A content or failed: st=%d body snippet=%.300s", st, raw)
		}
		if persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) {
			t.Fatal("cross-tenant switch must make OwnerMirrorAllowed false while mirror belongs to A")
		}
	})
}

func TestU4FixOwnerMirrorAllowedCfgHashAndSettingsErrorFailClosed(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	want := "---\nname: CfgOwner\n---\nCFG_OWNER_BODY\n"
	st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": want}, nil)
	if st != 200 {
		t.Fatalf("seed PUT ov-user failed: %d %s", st, raw)
	}
	mirror := filepath.Join(f.home, ".config", "alma", "USER.md")
	if !persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) {
		t.Fatal("synced mirror must be allowed on matching cfgHash")
	}
	ctx := context.Background()
	userURI, _ := f.scopeURIs(memscope.Scope{Kind: memscope.ScopeDefault})
	prev, prevF, _ := f.c.ReadFile(ctx, userURI)
	t.Cleanup(func() {
		if prevF {
			_, _ = f.c.WriteFile(context.Background(), userURI, prev.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), userURI, false)
		}
	})

	f.setSettingsSource("http://127.0.0.1:1", "openviking")
	t0 := time.Now()
	allowedOther := persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir)
	if time.Since(t0) > 50*time.Millisecond {
		t.Error("OwnerMirrorAllowed must be local-only (no network)")
	}
	if allowedOther {
		t.Error("OwnerMirrorAllowed must be false when endpoint/cfgHash changed from synced sidecar")
	}

	f.setSettingsSource(f.rawURL, "openviking")
	if !persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) {
		t.Error("restoring original cfgHash settings should restore OwnerMirrorAllowed true")
	}

	if _, err := f.db.Exec(`DROP TABLE app_settings`); err != nil {
		t.Fatal(err)
	}
	if persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) {
		t.Error("OwnerMirrorAllowed must fail closed on settings read error")
	}
	if got := persona.MemorySourceFromDB(f.db); got != "" {
		t.Fatalf("MemorySourceFromDB wrapper on error should return empty string, got %q", got)
	}
}

func u4fxVal(o *jsonx.Object, k string) any {
	if o == nil {
		return nil
	}
	return o.Val(k)
}

func TestU4FixP0_5SyncMirrorPreserveBackupAndMigrationNoClobber(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx := context.Background()

	t.Run("OV 404 never deletes local USER.md and alma user show prints local unsynced", func(t *testing.T) {
		botID := "u4p404" + ovRandHex(3)
		scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
		rootURI := strings.TrimSuffix(scopeBotURIStr(f, scope, "USER.md"), "/USER.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootURI, true) })

		localOrig := "---\nname: LocalOnlyPartner\n---\nLOCAL_UNSYNCED_USER_PRESERVE_ME\n"
		mirror := filepath.Join(f.home, ".config", "alma", "bots", botID, "USER.md")
		if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mirror, []byte(localOrig), 0o644); err != nil {
			t.Fatal(err)
		}

		st, raw, o := u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user?botId="+botID, nil, nil)
		if st != 200 || o == nil {
			t.Fatalf("GET ov-user 404 sync should still return HTTP 200 status JSON: st=%d body=%s", st, raw)
		}
		if o.Val("found") != false || o.Val("localUnsynced") != true || o.Val("content") != localOrig {
			t.Fatalf("ov-user 404 contract mismatch: %s", raw)
		}
		if b, err := os.ReadFile(mirror); err != nil || string(b) != localOrig {
			t.Fatalf("local USER.md mirror deleted or changed on OV 404: %q err=%v", b, err)
		}
		if persona.OwnerMirrorAllowed(f.db, mirror, f.dataDir) {
			t.Fatal("unsynced local mirror on OV 404 must fail owner check closed")
		}

		out, code := u4fxCLI(t, f.srv.URL, f.home, f.dataDir, []string{"ALMA_BOT_ID=" + botID}, "user", "show")
		if code != 0 || !strings.Contains(out, "LOCAL_UNSYNCED_USER_PRESERVE_ME") || strings.Contains(out, "No USER.md found") {
			t.Fatalf("alma user show on unsynced local profile must print local content not empty-loss notice: code=%d out=%q", code, out)
		}
	})

	t.Run("OV 200 divergent backs up local original before replacing and preserves on backup failure", func(t *testing.T) {
		botID := "u4p200" + ovRandHex(3)
		scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
		userURI := scopeBotURIStr(f, scope, "USER.md")
		rootURI := strings.TrimSuffix(userURI, "/USER.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootURI, true) })

		localOrig := "---\nname: LocalUnsyncedV1\n---\nLOCAL_UNSYNCED_DIVERGENT_V1\n"
		ovOther := "---\nname: OVConfirmedV2\n---\nOV_CONFIRMED_PROFILE_V2\n"
		if _, err := f.c.WriteFile(ctx, userURI, ovOther, "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		mirror := filepath.Join(f.home, ".config", "alma", "bots", botID, "USER.md")
		if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mirror, []byte(localOrig), 0o644); err != nil {
			t.Fatal(err)
		}

		st, raw, o := u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user?botId="+botID, nil, nil)
		if st != 200 || o == nil || o.Val("content") != ovOther {
			t.Fatalf("GET ov-user divergent sync failed: st=%d body=%s", st, raw)
		}
		foundBackup := false
		_ = filepath.WalkDir(filepath.Join(f.dataDir, "ov-backup"), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.Contains(p, "pre-sync-preserve-") {
				return nil
			}
			if b, rerr := os.ReadFile(p); rerr == nil && string(b) == localOrig {
				foundBackup = true
			}
			return nil
		})
		if !foundBackup {
			t.Error("divergent unsynced local USER.md was replaced without byte-identical pre-sync backup under ov-backup")
		}
		if b, _ := os.ReadFile(mirror); string(b) != ovOther {
			t.Errorf("mirror not updated to OV content after backup: %q", b)
		}

		botID2 := "u4p200b" + ovRandHex(3)
		scope2 := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID2}
		userURI2 := scopeBotURIStr(f, scope2, "USER.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), strings.TrimSuffix(userURI2, "/USER.md"), true) })
		if _, err := f.c.WriteFile(ctx, userURI2, "OV_DIFF_3", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		mirror2 := filepath.Join(f.home, ".config", "alma", "bots", botID2, "USER.md")
		orig2 := "LOCAL_MUST_SURVIVE_BACKUP_FAIL"
		if err := os.MkdirAll(filepath.Dir(mirror2), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mirror2, []byte(orig2), 0o644); err != nil {
			t.Fatal(err)
		}
		backupRoot := filepath.Join(f.dataDir, "ov-backup")
		_ = os.RemoveAll(backupRoot)
		if err := os.WriteFile(backupRoot, []byte("not a dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(backupRoot) })
		st2, raw2, _ := u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user?botId="+botID2, nil, nil)
		if st2 < 500 {
			t.Errorf("backup failure on divergent local USER.md must return 5xx not success: st=%d body=%s", st2, raw2)
		}
		if b, _ := os.ReadFile(mirror2); string(b) != orig2 {
			t.Errorf("failed backup must leave local original untouched, got %q", b)
		}
		if err := os.Remove(backupRoot); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("migration never clobbers local or OV divergent USER.md and people", func(t *testing.T) {
		botMig := "u4mcfg" + ovRandHex(3)
		scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botMig}
		rootURI := strings.TrimSuffix(scopeBotURIStr(f, scope, "MEMORY.md"), "/MEMORY.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootURI, true) })

		localDir := filepath.Join(f.home, ".config", "alma", "bots", botMig)
		localUser := "MIG_LOCAL_UNSYNCED_USER_D"
		localPpl := "MIG_LOCAL_UNSYNCED_PPL_D\n"
		for rel, content := range map[string]string{"USER.md": localUser, "people/p1.md": localPpl} {
			p := filepath.Join(localDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		uURI := scopeBotURIStr(f, scope, "USER.md")
		pURI := scopeBotURIStr(f, scope, "people/p1.md")
		if _, err := f.c.WriteFile(ctx, uURI, "MIG_OV_OTHER_USER_D", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.c.WriteFile(ctx, pURI, "MIG_OV_OTHER_PPL_D", "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}

		st, raw, o := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-migrate", map[string]any{"botId": botMig}, nil)
		if st != 200 || u4fxVal(o, "done") != true {
			t.Errorf("migration HTTP failed: st=%d body=%s", st, raw)
		}
		if b, _ := os.ReadFile(filepath.Join(localDir, "USER.md")); string(b) != localUser {
			t.Errorf("migration overwrote local USER.md original bytes: got=%q want=%q", string(b), localUser)
		}
		if b, _ := os.ReadFile(filepath.Join(localDir, "people", "p1.md")); string(b) != localPpl {
			t.Errorf("migration overwrote local people mirror original bytes: got=%q want=%q", string(b), localPpl)
		}
		fcU, _, _ := f.c.ReadFile(ctx, uURI)
		fcP, _, _ := f.c.ReadFile(ctx, pURI)
		if fcU.Content != "MIG_OV_OTHER_USER_D" || fcP.Content != "MIG_OV_OTHER_PPL_D" {
			t.Errorf("migration clobbered pre-existing OV files: user=%q ppl=%q", fcU.Content, fcP.Content)
		}
		cf, ok := u4fxVal(o, "conflictFiles").(float64)
		if !ok || cf < 2 {
			t.Errorf("migration result must report conflictFiles >= 2, got %v body=%s", u4fxVal(o, "conflictFiles"), raw)
		}
	})
}

func TestU4FixP1_3PutExpectedVersionHTTP409AndValidation(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx := context.Background()
	botID := "u4ed" + ovRandHex(3)
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	rootURI := strings.TrimSuffix(scopeBotURIStr(f, scope, "MEMORY.md"), "/MEMORY.md")
	t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootURI, true) })

	st, raw, o := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file", map[string]any{"botId": botID, "rel": "MEMORY.md", "content": "editor V1"}, nil)
	if st != 200 || o == nil {
		t.Fatalf("seed PUT failed: %d %s", st, raw)
	}
	v1 := u4fxInt64Val(o.Val("version"))
	if v1 <= 0 {
		t.Fatalf("PUT response missing positive version: %s", raw)
	}

	st, raw, o = u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file", map[string]any{"botId": botID, "rel": "MEMORY.md", "content": "editor V2", "expectedVersion": v1}, nil)
	if st != 200 || u4fxVal(o, "content") != "editor V2" {
		t.Errorf("PUT with matching expectedVersion must succeed: st=%d body=%s", st, raw)
	}

	if _, err := f.c.WriteFile(ctx, scopeBotURIStr(f, scope, "MEMORY.md"), "EXTERNAL_V3", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	st, raw, o = u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file", map[string]any{"botId": botID, "rel": "MEMORY.md", "content": "STALE_DRAFT", "expectedVersion": v1}, nil)
	if st != 409 || u4fxVal(o, "error") == nil {
		t.Errorf("stale expectedVersion PUT must return HTTP 409 with error JSON, got %d body=%s", st, raw)
	}
	if !strings.Contains(strings.ToLower(fmt.Sprint(u4fxVal(o, "error"))), "conflict") {
		t.Errorf("409 error body should describe conflict: %s", raw)
	}
	memURI := scopeBotURIStr(f, scope, "MEMORY.md")
	fc, found, err := f.c.ReadFile(ctx, memURI)
	if err != nil || !found || fc.Content != "EXTERNAL_V3" {
		t.Errorf("409 must preserve concurrent external OV edit: found=%v content=%q err=%v", found, fc.Content, err)
	}

	for _, badExp := range []any{"abc", -1, true} {
		st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file", map[string]any{"botId": botID, "rel": "MEMORY.md", "content": "x", "expectedVersion": badExp}, nil)
		if st != 400 {
			t.Errorf("expectedVersion=%v must return 400, got %d body=%s", badExp, st, raw)
		}
	}
	fcAfter, _, _ := f.c.ReadFile(ctx, memURI)
	if fcAfter.Content != "EXTERNAL_V3" {
		t.Error("invalid expectedVersion request changed OV content")
	}

	userURI := scopeBotURIStr(f, scope, "USER.md")
	st, raw, o = u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"botId": botID, "content": "user v1"}, nil)
	if st != 200 || o == nil {
		t.Errorf("seed user PUT failed: %d %s", st, raw)
	}
	uv1 := u4fxInt64Val(u4fxVal(o, "version"))
	if _, err := f.c.WriteFile(ctx, userURI, "user external V2", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	st, raw, _ = u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"botId": botID, "content": "user stale", "expectedVersion": uv1}, nil)
	if st != 409 {
		t.Errorf("ov-user stale expectedVersion must return 409, got %d body=%s", st, raw)
	}
	ufc, _, _ := f.c.ReadFile(ctx, userURI)
	if ufc.Content != "user external V2" {
		t.Error("ov-user 409 failed to preserve external OV edit")
	}
}

func TestU4FixP2_1CommittedUnsyncedHTTP200AndHeal(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx := context.Background()
	botID := "u4p21" + ovRandHex(3)
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	rootURI := strings.TrimSuffix(scopeBotURIStr(f, scope, "USER.md"), "/USER.md")
	t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootURI, true) })

	baseContent := "base synced user\n"
	st, raw, _ := u4fxHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"botId": botID, "content": baseContent}, nil)
	if st != 200 {
		t.Fatalf("seed user PUT failed: %d %s", st, raw)
	}
	mirrorDir := filepath.Join(f.home, ".config", "alma", "bots", botID)
	mirror := filepath.Join(mirrorDir, "USER.md")
	t.Cleanup(func() { _ = os.Chmod(mirrorDir, 0o755) })
	if err := os.Chmod(mirrorDir, 0o555); err != nil {
		t.Fatal(err)
	}

	st, raw, o := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-user/append", map[string]any{"botId": botID, "text": "committed append once"}, nil)
	if st != 200 {
		t.Errorf("confirmed OV append with failing local persist must return HTTP 200 not 502, got %d body=%s", st, raw)
	}
	if u4fxVal(o, "committed") != true || u4fxVal(o, "synced") != false {
		t.Errorf("committed-unsynced response must have committed:true synced:false, got body=%s", raw)
	}
	ovURI := scopeBotURIStr(f, scope, "USER.md")
	fc, found, err := f.c.ReadFile(ctx, ovURI)
	if err != nil || !found || strings.Count(fc.Content, "committed append once") != 1 {
		t.Errorf("OV must contain append exactly once: found=%v err=%v content=%q", found, err, fc.Content)
	}
	if b, rerr := os.ReadFile(mirror); rerr != nil || string(b) != baseContent {
		t.Errorf("failed local persist must not corrupt local mirror: %q err=%v", b, rerr)
	}

	if err := os.Chmod(mirrorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, raw, _ = u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user?botId="+botID, nil, nil)
	if st != 200 {
		t.Fatalf("healing SyncMirror GET failed: %d %s", st, raw)
	}
	if b, rerr := os.ReadFile(mirror); rerr != nil || string(b) != fc.Content {
		t.Fatalf("next SyncMirror did not heal mirror to confirmed OV bytes: disk=%q ov=%q err=%v", string(b), fc.Content, rerr)
	}
	afterFC, _, _ := f.c.ReadFile(ctx, ovURI)
	if strings.Count(afterFC.Content, "committed append once") != 1 {
		t.Fatalf("OV append duplicated after heal: %q", afterFC.Content)
	}

	t.Run("ArchiveStore.Append direct committed true err nil on local mirror failure", func(t *testing.T) {
		homeRO := t.TempDir()
		bot2 := botID + "r"
		sc2 := memscope.Scope{Kind: memscope.ScopeBot, BotID: bot2}
		rURI := strings.TrimSuffix(scopeBotURIStr(f, sc2, "USER.md"), "/USER.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rURI, true) })
		stRO := &persona.ArchiveStore{Client: f.c, Paths: f.paths, Namespace: "u4ro-" + bot2, DataDir: filepath.Join(homeRO, "data"), Home: homeRO}
		if _, err := stRO.Append(ctx, sc2, "USER.md", "line1", nil); err != nil {
			t.Fatalf("seed stRO.Append failed: %v", err)
		}
		mDir := filepath.Join(homeRO, ".config", "alma", "bots", bot2)
		t.Cleanup(func() { _ = os.Chmod(mDir, 0o755) })
		if err := os.Chmod(mDir, 0o555); err != nil {
			t.Fatal(err)
		}
		_, err := stRO.Append(ctx, sc2, "USER.md", "line2", nil)
		if err != nil {
			t.Fatalf("ArchiveStore.Append with confirmed OV write and failed local mirror write must return err == nil (Committed=true, Synced=false), got %v", err)
		}
	})
}

func TestU4FixP1_4MigrationHTTPBodyAndDestinationIsolation(t *testing.T) {
	f := newU4fxFixture(t, "", nil)

	t.Run("strict malformed and unknown-key migration bodies return 400", func(t *testing.T) {
		badBodies := []string{"null", "[1,2]", "{bad", `{"botId":123}`, `{"workspacePath":5}`, `{"unknownKey":1}`, `"str"`}
		for i, bb := range badBodies {
			st, raw, o := u4fxHTTP(t, f.srv, http.MethodPost, fmt.Sprintf("/api/memories/ov-migrate?botId=strict%d", i), bb, nil)
			if st != 400 {
				t.Errorf("malformed/unknown-field migration body %q must return HTTP 400, got %d body=%s", bb, st, raw)
			}
			if u4fxVal(o, "done") == true {
				t.Errorf("malformed body must not run migration: %s", raw)
			}
		}

		botOK := "u4mbok" + ovRandHex(3)
		rootOK := strings.TrimSuffix(scopeBotURIStr(f, memscope.Scope{Kind: memscope.ScopeBot, BotID: botOK}, "USER.md"), "/USER.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootOK, true) })
		for _, validBody := range []string{"", "{}"} {
			st, raw, o := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-migrate?botId="+botOK, validBody, nil)
			if st != 200 || u4fxVal(o, "done") != true {
				t.Errorf("valid migration body %q must return 200 done=true: st=%d body=%s", validBody, st, raw)
			}
		}
	})

	t.Run("different baseUrl destinations do not share .done or .progress", func(t *testing.T) {

		p1 := newMemNarrowProxy(t, f.rawURL, func(r *http.Request, body []byte) (int, string) { return 0, "" })
		p2 := newMemNarrowProxy(t, f.rawURL, func(r *http.Request, body []byte) (int, string) { return 0, "" })
		botDest := "u4mdst" + ovRandHex(3)
		scopeDest := memscope.Scope{Kind: memscope.ScopeBot, BotID: botDest}
		rootDest := strings.TrimSuffix(scopeBotURIStr(f, scopeDest, "MEMORY.md"), "/MEMORY.md")
		t.Cleanup(func() { _ = f.c.DeleteFile(context.Background(), rootDest, true) })
		localDir := filepath.Join(f.home, ".config", "alma", "bots", botDest)
		writeMem := func(s string) {
			t.Helper()
			p := filepath.Join(localDir, "MEMORY.md")
			if err := os.MkdirAll(localDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		f.setSettingsSource(p1.URL(), "openviking")
		writeMem("dest MEMORY content v1\n")
		st, raw, o := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-migrate", map[string]any{"botId": botDest}, nil)
		if st != 200 || o == nil || o.Val("done") != true {
			t.Fatalf("destination 1 migrate failed: st=%d body=%s", st, raw)
		}
		donePath1, _ := o.Val("donePath").(string)
		if donePath1 == "" {
			t.Fatal("migrate response missing donePath")
		}

		f.setSettingsSource(p2.URL(), "openviking")
		writeMem("dest MEMORY content v2 for second destination\n")
		st, raw, o = u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-migrate", map[string]any{"botId": botDest}, nil)
		if st != 200 || o == nil || o.Val("done") != true {
			t.Fatalf("destination 2 migrate failed: st=%d body=%s", st, raw)
		}
		if u4fxVal(o, "skipped") == true {
			t.Errorf("destination 2 must NOT inherit destination 1 .done marker (skipped=true): %s", raw)
		}
		donePath2, _ := u4fxVal(o, "donePath").(string)
		if donePath2 == donePath1 || donePath2 == "" {
			t.Errorf("destination 1 and 2 donePath must differ: p1=%s p2=%s", donePath1, donePath2)
		}
		if _, err := os.Stat(donePath1); err != nil {
			t.Errorf("destination 1 .done missing: %v", err)
		}
		if _, err := os.Stat(donePath2); err != nil {
			t.Errorf("destination 2 .done missing: %v", err)
		}

		_, _, oSt := u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-migrate/status?botId="+botDest, nil, nil)
		if u4fxVal(oSt, "donePath") != donePath2 || u4fxVal(oSt, "done") != true {
			t.Errorf("status donePath must match current destination donePath2: %v", oSt)
		}
		f.setSettingsSource(p1.URL(), "openviking")
		_, _, oSt1 := u4fxHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-migrate/status?botId="+botDest, nil, nil)
		if u4fxVal(oSt1, "donePath") != donePath1 || u4fxVal(oSt1, "done") != true {
			t.Errorf("status after switching back to destination 1 must report donePath1: %v", oSt1)
		}
	})
}

func u4fxOVTags(t *testing.T, baseURL, key, uri string) []string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/fs/attrs?uri="+url.QueryEscape(uri), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", key)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Result struct {
			Attrs struct {
				Tags []string `json:"tags"`
			} `json:"attrs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode attrs: %v %s", err, raw)
	}
	return out.Result.Attrs.Tags
}

func u4fxTagVal(tags []string, k string) string {
	for _, t := range tags {
		if strings.HasPrefix(t, k+"=") {
			return strings.TrimPrefix(t, k+"=")
		}
	}
	return ""
}

func u4fxMemoryURIs(t *testing.T, o *jsonx.Object, raw []byte) []string {
	t.Helper()
	arr, ok := u4fxVal(o, "memoryUris").([]any)
	if !ok {
		t.Errorf("memoryUris missing or not array in response: %s", raw)
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		s, _ := v.(string)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func TestU4FixP1_5MigrationMemoryScopeTTLBotDedupAndRecall(t *testing.T) {
	f := newU4fxFixture(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	var nRows int
	if err := f.db.QueryRow(`SELECT count(*) FROM memories`).Scan(&nRows); err != nil || nRows != 0 {
		t.Fatalf("expected fresh empty memories table, count=%d err=%v", nRows, err)
	}
	runID := ovRandHex(5)
	botA := "bAm" + runID
	botB := "bBm" + runID
	sharedText := "Shared duplicate tea fact " + runID

	type row struct {
		id, content, meta string
		uid               any
	}
	botAUniqueText := "BotA unique espresso fact " + runID
	botBUniqueText := "BotB unique matcha fact " + runID
	rows := []row{
		{"d1", "Default global preference " + runID, `{"source":"manual"}`, nil},
		{"a1", sharedText, `{"source":"manual","botId":"` + botA + `"}`, nil},
		{"b1", sharedText, `{"source":"manual","botId":"` + botB + `"}`, nil},
		{"a2", botAUniqueText, `{"source":"manual","botId":"` + botA + `"}`, nil},
		{"b2", botBUniqueText, `{"source":"manual","botId":"` + botB + `"}`, nil},
		{"sec", "SECRET_WECOM_USER_FACT " + runID, `{"source":"manual","botId":"` + botA + `"}`, "wecom:u1"},
		{"tmp1", "TEMP_DURABILITY_FACT " + runID, `{"source":"manual","botId":"` + botA + `","durability":"temporary"}`, nil},
		{"tmp2", "EXPIRES_AT_FACT " + runID, `{"source":"manual","botId":"` + botA + `","expiresAt":"2099-01-01T00:00:00Z"}`, nil},
	}
	for _, r := range rows {
		if _, err := f.db.Exec(`INSERT INTO memories (id, content, metadata, user_id, created_at, updated_at) VALUES (?, ?, ?, ?, 'c', 'u')`, r.id, r.content, r.meta, r.uid); err != nil {
			t.Fatal(err)
		}
	}

	var allURIs []string
	migrateScope := func(body map[string]any) (*jsonx.Object, []byte) {
		t.Helper()
		st, raw, o := u4fxHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-migrate", body, nil)
		if st != 200 || o == nil || o.Val("done") != true {
			t.Fatalf("HTTP migrate body=%v failed: st=%d body=%s", body, st, raw)
		}
		allURIs = append(allURIs, u4fxMemoryURIs(t, o, raw)...)
		return o, raw
	}
	t.Cleanup(func() {
		cctx, cc := context.WithTimeout(context.Background(), 60*time.Second)
		defer cc()
		for _, u := range allURIs {
			_ = f.c.DeleteFile(cctx, u, true)
		}
	})

	oDef, rawDef := migrateScope(map[string]any{})
	defURIs := u4fxMemoryURIs(t, oDef, rawDef)
	if u4fxVal(oDef, "importedMemories") != float64(1) || len(defURIs) != 1 {
		t.Errorf("default migration expected importedMemories=1 and 1 URI: %s", rawDef)
	}

	oA, rawA := migrateScope(map[string]any{"botId": botA})
	if u4fxVal(oA, "skippedUserScoped") != float64(1) {
		t.Errorf("bot A migration skippedUserScoped must be 1: %s", rawA)
	}
	if u4fxVal(oA, "skippedTemporary") != float64(2) {
		t.Errorf("bot A migration skippedTemporary must be 2: %s", rawA)
	}
	if u4fxVal(oA, "importedMemories") != float64(2) {
		t.Errorf("bot A migration importedMemories must count only newly created (2): %s", rawA)
	}
	urisA := u4fxMemoryURIs(t, oA, rawA)
	if len(urisA) != 2 {
		t.Errorf("bot A migration expected exactly 2 memoryUris, got %d: %s", len(urisA), rawA)
	}

	oB, rawB := migrateScope(map[string]any{"botId": botB})
	if u4fxVal(oB, "importedMemories") != float64(2) {
		t.Errorf("bot B migration importedMemories must be 2: %s", rawB)
	}
	urisB := u4fxMemoryURIs(t, oB, rawB)
	if len(urisB) != 2 {
		t.Errorf("bot B migration expected 2 memoryURIs, got %d: %s", len(urisB), rawB)
	}

	setA := map[string]bool{}
	sharedA := ""
	botAUniqueURI := ""
	for _, u := range urisA {
		setA[u] = true
		fa, _, _ := f.c.ReadFile(ctx, u)
		if fa.Content == sharedText {
			sharedA = u
		}
		if fa.Content == botAUniqueText {
			botAUniqueURI = u
		}
	}
	sharedB := ""
	botBUniqueURI := ""
	for _, u := range urisB {
		fb, _, _ := f.c.ReadFile(ctx, u)
		if fb.Content == sharedText {
			sharedB = u
		}
		if fb.Content == botBUniqueText {
			botBUniqueURI = u
		}
	}
	if sharedB == "" || sharedB == sharedA || setA[sharedB] {
		t.Errorf("bot B must have its own distinct URI for shared text (bot B shared URI=%q bot A=%q)", sharedB, sharedA)
	}
	for _, u := range urisB {
		if setA[u] {
			t.Errorf("bot A and bot B migrations shared an OV URI (dedup not bot-keyed): %s", u)
		}
		if got := u4fxTagVal(u4fxOVTags(t, f.rawURL, f.key, u), "bot"); got != botB {
			t.Errorf("bot B migrated memory missing bot tag bot=%s: got %q", botB, got)
		}
	}
	if sharedA == "" {
		t.Error("bot A migrated URIs did not include shared text content")
	} else if got := u4fxTagVal(u4fxOVTags(t, f.rawURL, f.key, sharedA), "bot"); got != botA {
		t.Errorf("bot A shared memory missing bot=%s tag: got %q", botA, got)
	}
	if len(defURIs) > 0 {
		if got := u4fxTagVal(u4fxOVTags(t, f.rawURL, f.key, defURIs[0]), "bot"); got != "" {
			t.Errorf("default migrated memory must not carry non-default bot tag: got bot=%q", got)
		}
	}

	for _, u := range append(append([]string{}, urisA...), urisB...) {
		fc, _, err := f.c.ReadFile(ctx, u)
		if err != nil {
			t.Errorf("ReadFile migrated URI %s err=%v", u, err)
			continue
		}
		for _, forbidden := range []string{"SECRET_WECOM_USER_FACT", "TEMP_DURABILITY_FACT", "EXPIRES_AT_FACT"} {
			if strings.Contains(fc.Content, forbidden) {
				t.Errorf("sender-scoped or temporary memory leaked into OV explicit pool at %s: %q", u, fc.Content)
			}
		}
	}

	doneA, _ := oA.Val("donePath").(string)
	if doneA == "" {
		t.Fatal("missing donePath in bot A response")
	}
	progA := strings.TrimSuffix(doneA, ".json") + ".progress.json"
	if err := os.Remove(doneA); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(progA); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	oA2, rawA2 := migrateScope(map[string]any{"botId": botA})
	if u4fxVal(oA2, "importedMemories") != float64(0) || u4fxVal(oA2, "skippedExistingMemories") != float64(2) {
		t.Errorf("rerun after deleting done/progress must report 0 newly imported and 2 skippedExistingMemories: %s", rawA2)
	}

	for _, tid := range []string{"t-recA", "t-recB", "t-recDef"} {
		if _, err := f.db.Exec(`INSERT OR IGNORE INTO chat_threads (id, is_incognito) VALUES (?, 0)`, tid); err != nil {
			t.Fatal(err)
		}
	}
	f.threadBots["t-recA"] = botA
	f.threadBots["t-recB"] = botB
	f.threadBots["t-recDef"] = ""
	noopProg := func(string, string, []Memory, ...any) {}

	recA, rerr := f.s.retrieve(ctx, retrieveRequest{Message: botAUniqueText, ThreadID: "t-recA"}, noopProg)
	if rerr != nil {
		t.Fatalf("recall bot A error: %v", rerr)
	}
	recB, rerr := f.s.retrieve(ctx, retrieveRequest{Message: botBUniqueText, ThreadID: "t-recB"}, noopProg)
	if rerr != nil {
		t.Fatalf("recall bot B error: %v", rerr)
	}
	recDef, rerr := f.s.retrieve(ctx, retrieveRequest{Message: sharedText, ThreadID: "t-recDef"}, noopProg)
	if rerr != nil {
		t.Fatalf("recall default error: %v", rerr)
	}
	usedURIs := func(r retrieval) map[string]bool {
		m := map[string]bool{}
		for _, mem := range r.used {
			rawID := strings.TrimPrefix(mem.ID, "ov_")
			if b, err := base64.RawURLEncoding.DecodeString(rawID); err == nil {
				m[string(b)] = true
			}
		}
		return m
	}
	ua, ub, ud := usedURIs(recA), usedURIs(recB), usedURIs(recDef)
	if botAUniqueURI != "" && !ua[botAUniqueURI] {
		t.Errorf("bot A recall did not return bot A's own migrated memory: context=%q used=%v", recA.context, ua)
	}
	if botBUniqueURI != "" && (!ub[botBUniqueURI] || ub[botAUniqueURI]) {
		t.Errorf("bot B recall must return bot B's own migrated memory and not bot A's: usedB=%v wantB=%s notA=%s", ub, botBUniqueURI, botAUniqueURI)
	}
	if botAUniqueURI != "" && ub[botAUniqueURI] {
		t.Errorf("bot B recall leaked bot A's unique memory: usedB=%v", ub)
	}
	for u := range ud {
		if setA[u] {
			t.Errorf("default recall leaked bot A's migrated memory: %s", u)
		}
	}
	if ud[botBUniqueURI] {
		t.Errorf("default recall leaked bot B's unique memory")
	}
	recBShared, _ := f.s.retrieve(ctx, retrieveRequest{Message: sharedText, ThreadID: "t-recB"}, noopProg)
	ubShared := usedURIs(recBShared)
	if sharedA != "" && ubShared[sharedA] {
		t.Errorf("bot B recall of shared text leaked bot A's URI: used=%v", ubShared)
	}
	recSecret, _ := f.s.retrieve(ctx, retrieveRequest{Message: "SECRET_WECOM_USER_FACT " + runID, ThreadID: "t-recA"}, noopProg)
	if strings.Contains(recSecret.context, "SECRET_WECOM_USER_FACT") {
		t.Errorf("bot A recall leaked sender-scoped secret memory: %q", recSecret.context)
	}
}
