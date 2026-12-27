package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/bun"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memories"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/turnprep"
)

func u5f2WriteSettingsRow(t *testing.T, s *Server, root map[string]any) *jsonx.Object {
	t.Helper()
	b, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')`, string(b)); err != nil {
		t.Fatalf("upsert app_settings: %v", err)
	}
	o, err := jsonx.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := jsonx.AsObject(o)
	return obj
}

func u5f2WecomAnalysesSeed(t *testing.T, s *Server, threadID string, metaA string) {
	t.Helper()
	db := s.DB()
	now := "2026-12-27T04:00:00.000Z"
	if _, err := db.Exec(`INSERT INTO chat_threads (id, title, model, metadata, created_at, updated_at) VALUES (?, 'WeCom group', '', '{}', ?, ?)`, threadID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, attached, created_at, updated_at) VALUES (?, 'wecom', 'wrG2', 'uB', ?, 1, 0, ?, ?)`, "cm-"+threadID, threadID, now, now); err != nil {
		t.Fatal(err)
	}
	ins := func(storage, parent, inner, role, text, meta string, depth int) {
		t.Helper()
		msg := jsonx.NewObject()
		msg.Set("id", inner)
		msg.Set("role", role)
		msg.Set("parts", []any{map[string]any{"type": "text", "text": text}})
		if parent == "" {
			if _, err := db.Exec(`INSERT INTO chat_messages (id, thread_id, parent_id, slot_id, depth, message, timestamp, metadata, created_at, updated_at) VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?, ?)`, storage, threadID, "slot-"+storage, depth, jsonx.MarshalString(msg), now, meta, now, now); err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := db.Exec(`INSERT INTO chat_messages (id, thread_id, parent_id, slot_id, depth, message, timestamp, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, storage, threadID, parent, "slot-"+storage, depth, jsonx.MarshalString(msg), now, meta, now, now); err != nil {
			t.Fatal(err)
		}
	}
	ins("rowA-store", "", "ui-user-A", "user", "A original question", metaA, 1)
	ins("rowA-asst", "rowB-store", "ui-asst-A", "assistant", "reply linked elsewhere", `{}`, 2)
	ins("rowB-store", "rowA-asst", "ui-user-B", "user", "later steer from B", `{"externalUserId":"uB"}`, 3)
	ins("rowB-asst", "rowB-store", "ui-asst-B", "assistant", "reply to B", `{}`, 4)
	ap := `{"activePath":["rowA-store","rowA-asst","rowB-store","rowB-asst"],"_activePathRebuilt":true}`
	if _, err := db.Exec(`UPDATE chat_threads SET metadata = ? WHERE id = ?`, ap, threadID); err != nil {
		t.Fatal(err)
	}
}

func u5f2RunAnalysesMemoryUserID(t *testing.T, s *Server, threadID, rowID string) (any, bool) {
	t.Helper()
	s.Skills.Bridge = u5fixSkillsBridge{dir: filepath.Join(t.TempDir(), "bundled-skills")}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	frame := jsonx.NewObject()
	if rowID != "" {
		frame.Set("userMessageRowId", rowID)
	}
	a, why := s.analysesInputs(ctx, s.DB(), threadID, turnprep.EnteredSend{HasText: true}, frame)
	if why != "" {
		t.Fatalf("analysesInputs why=%q", why)
	}
	out, secWhy := turnprep.AnalysesSections(a)
	if secWhy != "" {
		t.Fatalf("AnalysesSections why=%q", secWhy)
	}
	mem, _ := jsonx.AsObject(out.Val("memory"))
	if mem == nil {
		t.Fatalf("memory section missing: %s", jsonx.MarshalString(out))
	}
	uid, has := mem.Get("userId")
	return uid, has
}

func TestU5Fix2AnalysesWecomRowIDAnchorAndErrorOmit(t *testing.T) {
	t.Run("initiating_row_id_wins_over_later_steer_tail", func(t *testing.T) {
		s := u5NewBareServer(t, t.TempDir(), t.TempDir())
		if s.MCP != nil {
			s.MCP.Publish = nil
		}
		u5f2WecomAnalysesSeed(t, s, "tw2-anchor", `{"externalUserId":"uA"}`)
		uid, has := u5f2RunAnalysesMemoryUserID(t, s, "tw2-anchor", "rowA-store")
		if !has || uid != "wecom:uA" {
			t.Errorf("with initiating rowA and later B steer in history, memory.userId = %v (present=%v), want wecom:uA", uid, has)
		}
	})

	t.Run("deep_metadata_over_1200_levels_resolves_without_sqlite_json1", func(t *testing.T) {
		s := u5NewBareServer(t, t.TempDir(), t.TempDir())
		if s.MCP != nil {
			s.MCP.Publish = nil
		}
		deep := strings.Repeat(`{"x":`, 1300) + "1" + strings.Repeat(`}`, 1300)
		u5f2WecomAnalysesSeed(t, s, "tw2-deep", `{"externalUserId":"uA","deep":`+deep+`}`)
		uid, has := u5f2RunAnalysesMemoryUserID(t, s, "tw2-deep", "rowA-store")
		if !has || uid != "wecom:uA" {
			t.Errorf("deep metadata memory.userId = %v (present=%v), want wecom:uA", uid, has)
		}
	})

	t.Run("lookup_error_omits_userid_never_mapping_fallback", func(t *testing.T) {
		s := u5NewBareServer(t, t.TempDir(), t.TempDir())
		if s.MCP != nil {
			s.MCP.Publish = nil
		}
		u5f2WecomAnalysesSeed(t, s, "tw2-err", `{"externalUserId":"uA"}`)
		if _, err := s.DB().Exec(`UPDATE chat_messages SET metadata = '{broken-json' WHERE id IN ('rowA-store','rowB-store')`); err != nil {
			t.Fatal(err)
		}
		uid, has := u5f2RunAnalysesMemoryUserID(t, s, "tw2-err", "")
		if has {
			t.Errorf("speaker lookup error must omit memory.userId, got %v (never wecom:uB from mapping)", uid)
		}
	})
}

func TestU5Fix2OnNodeSettingsSyncTriggersFirstSwitchMigration(t *testing.T) {
	ovURL, ovKey := u5MigrationOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	s := u5NewBareServer(t, home, dataDir)
	if s.MCP != nil {
		s.MCP.Publish = nil
		s.MCP = nil
	}
	localDir := filepath.Join(home, ".config", "alma")
	if err := os.WriteFile(filepath.Join(localDir, "USER.md"), []byte("legacy USER profile for node sync migration\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := map[string]any{
		"memory": map[string]any{
			"enabled": true, "source": "openviking",
			"openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey},
		},
	}
	u5f2WriteSettingsRow(t, s, root)
	cfg := memories.OpenVikingSettingsFromDB(s.DB())
	cfgHash := persona.ConfigHashForSettings(cfg.BaseURL, cfg.Account, cfg.User, cfg.APIKey)
	opts := ovmigrate.Options{DataDir: dataDir, DestinationKey: cfgHash, Scope: memscope.Scope{Kind: memscope.ScopeDefault}}

	partial, _ := json.Marshal(map[string]any{"type": "settings_updated", "data": map[string]any{"memory": map[string]any{"source": "openviking"}}})
	s.onNodeSettingsSync(partial)

	if !u5Poll(30*time.Second, func() bool { return ovmigrate.Status(opts).Done }) {
		t.Errorf("onNodeSettingsSync did not trigger first-switch migration to done:true (status done=%v running=%v)", ovmigrate.Status(opts).Done, ovmigrate.Status(opts).Running)
	}
	oc, err := openviking.New(openviking.Config{BaseURL: ovURL, APIKey: ovKey})
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		id, ierr := oc.Identity(ctx)
		if ierr == nil {
			uri, _ := (memscope.Paths{UserID: id.UserID}).ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md")
			fc, found, rerr := oc.ReadFile(ctx, uri)
			if rerr != nil || !found || !strings.Contains(fc.Content, "legacy USER profile for node sync migration") {
				t.Errorf("migrated USER.md missing on isolated OV after node sync: found=%v err=%v content=%q", found, rerr, fc.Content)
			}
		}
	}
}

func u5f2OVProxy(t *testing.T, ovURL string, hook func(w http.ResponseWriter, r *http.Request, body []byte, forward func()) bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		done := false
		forward := func() {
			if done {
				return
			}
			done = true
			target := strings.TrimRight(ovURL, "/") + r.URL.Path
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			u := r.URL
			req, err := http.NewRequestWithContext(r.Context(), r.Method, target, strings.NewReader(string(body)))
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			_ = u
			for k, vals := range r.Header {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				http.Error(w, err.Error(), 502)
				return
			}
			defer resp.Body.Close()
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}
		if hook != nil && hook(w, r, body, forward) {
			return
		}
		forward()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func u5f2FirstSwitchSettings(baseURL, apiKey string) map[string]any {
	return map[string]any{
		"memory": map[string]any{
			"enabled": true, "source": "openviking",
			"openviking": map[string]any{"baseUrl": baseURL, "apiKey": apiKey},
		},
	}
}

func TestU5Fix2FirstSwitchPendingDestinationAndPreUploadFence(t *testing.T) {
	ovURL, ovKey := u5MigrationOVEnv(t)

	t.Run("pending_latest_destination_processed_without_third_write", func(t *testing.T) {
		home, dataDir := t.TempDir(), t.TempDir()
		s := u5NewBareServer(t, home, dataDir)
		s.MCP = nil
		localDir := filepath.Join(home, ".config", "alma")
		if err := os.WriteFile(filepath.Join(localDir, "USER.md"), []byte("pending destination profile content\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Prefix-aware proxy: baseUrl /a and /b hash to distinct DestinationKeys.
		var batchGateOnce atomic.Int32
		gateAReached := make(chan struct{})
		releaseA := make(chan struct{})
		prefixSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			p := r.URL.Path
			upstreamPath := p
			if strings.HasPrefix(p, "/a/") {
				upstreamPath = strings.TrimPrefix(p, "/a")
			} else if strings.HasPrefix(p, "/b/") {
				upstreamPath = strings.TrimPrefix(p, "/b")
			}
			if upstreamPath == "/api/v1/content/batch-write" && batchGateOnce.CompareAndSwap(0, 1) {
				close(gateAReached)
				select {
				case <-releaseA:
				case <-time.After(25 * time.Second):
				}
			}
			req, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(ovURL, "/")+upstreamPath, strings.NewReader(string(body)))
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			for k, vals := range r.Header {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				http.Error(w, err.Error(), 502)
				return
			}
			defer resp.Body.Close()
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		defer prefixSrv.Close()

		baseA := prefixSrv.URL + "/a"
		baseB := prefixSrv.URL + "/b"
		objA := u5f2WriteSettingsRow(t, s, u5f2FirstSwitchSettings(baseA, ovKey))
		s.maybeTriggerFirstSwitchOVMigration(objA)

		select {
		case <-gateAReached:
		case <-time.After(20 * time.Second):
			t.Fatalf("migration A never reached first batch-write upload gate")
		}
		objB := u5f2WriteSettingsRow(t, s, u5f2FirstSwitchSettings(baseB, ovKey))
		s.maybeTriggerFirstSwitchOVMigration(objB)
		close(releaseA)

		memB, _ := jsonx.AsObject(objB.Val("memory"))
		ovB, _ := jsonx.AsObject(memB.Val("openviking"))
		cfgB := memories.ParseOpenVikingSettings(ovB)
		cfgHashB := persona.ConfigHashForSettings(cfgB.BaseURL, cfgB.Account, cfgB.User, cfgB.APIKey)
		optsB := ovmigrate.Options{DataDir: dataDir, DestinationKey: cfgHashB, Scope: memscope.Scope{Kind: memscope.ScopeDefault}}
		if !u5Poll(30*time.Second, func() bool { return ovmigrate.Status(optsB).Done }) {
			st := ovmigrate.Status(optsB)
			t.Errorf("destination B never migrated to done:true after A released (no third settings write): done=%v running=%v lastError=%q", st.Done, st.Running, st.LastError)
		}
	})

	t.Run("source_to_builtin_before_upload_fences_zero_content_writes", func(t *testing.T) {
		home, dataDir := t.TempDir(), t.TempDir()
		s := u5NewBareServer(t, home, dataDir)
		s.MCP = nil
		localDir := filepath.Join(home, ".config", "alma")
		legacyPath := filepath.Join(localDir, "USER.md")
		if err := os.WriteFile(legacyPath, []byte("must stay local when superseded\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var healthGateOnce atomic.Int32
		healthReached := make(chan struct{})
		releaseHealth := make(chan struct{})
		var writeCalls atomic.Int32
		proxy := u5f2OVProxy(t, ovURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward func()) bool {
			if r.Method == http.MethodGet && r.URL.Path == "/health" && healthGateOnce.CompareAndSwap(0, 1) {
				close(healthReached)
				select {
				case <-releaseHealth:
				case <-time.After(15 * time.Second):
				}
			}
			if r.Method == http.MethodPost && (r.URL.Path == "/api/v1/content/batch-write" || r.URL.Path == "/api/v1/content/write") {
				writeCalls.Add(1)
			}
			return false
		})

		objA := u5f2WriteSettingsRow(t, s, u5f2FirstSwitchSettings(proxy.URL, ovKey))
		optsA := ovmigrate.Options{DataDir: dataDir, DestinationKey: persona.ConfigHashForSettings(proxy.URL, "", "", ovKey), Scope: memscope.Scope{Kind: memscope.ScopeDefault}}
		cfgParsed := memories.OpenVikingSettingsFromDB(s.DB())
		optsA.DestinationKey = persona.ConfigHashForSettings(cfgParsed.BaseURL, cfgParsed.Account, cfgParsed.User, cfgParsed.APIKey)
		s.maybeTriggerFirstSwitchOVMigration(objA)

		select {
		case <-healthReached:
		case <-time.After(20 * time.Second):
			t.Fatalf("migration never reached pre-upload client resolution /health gate")
		}
		u5f2WriteSettingsRow(t, s, map[string]any{
			"memory": map[string]any{
				"enabled": true, "source": "builtin",
				"openviking": map[string]any{"baseUrl": proxy.URL, "apiKey": ovKey},
			},
		})
		close(releaseHealth)

		if !u5Poll(20*time.Second, func() bool { return !ovmigrate.Status(optsA).Running }) {
			t.Errorf("migration worker still running 20s after release gate")
		}
		// Give any non-fenced trailing upload goroutine a bounded moment to finish and count.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && writeCalls.Load() == 0 {
			time.Sleep(20 * time.Millisecond)
		}
		if got := writeCalls.Load(); got != 0 {
			t.Errorf("source switched to builtin before upload start, but OV content write requests = %d, want 0 (pre-upload fence missing)", got)
		}
		if b, err := os.ReadFile(legacyPath); err != nil || string(b) != "must stay local when superseded\n" {
			t.Errorf("local original moved or changed on superseded migration: content=%q err=%v", string(b), err)
		}
	})
}

func TestU5Fix2ShutdownStalledMCPReconnectSharedDeadline(t *testing.T) {
	s := u5NewBareServer(t, t.TempDir(), t.TempDir())
	if s.Bun == nil {
		s.Bun = &bun.Sandbox{}
	}
	if s.MCP == nil {
		t.Fatal("server MCP manager nil")
	}
	s.MCP.Publish = nil

	initSeen := make(chan struct{}, 1)
	doneTest := make(chan struct{})
	var closeDoneOnce sync.Once
	closeDone := func() { closeDoneOnce.Do(func() { close(doneTest) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["method"] == "initialize" {
			select {
			case initSeen <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-doneTest:
			case <-time.After(20 * time.Second):
			}
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(func() { closeDone(); srv.Close() })

	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	cfgRaw := `{"mcpServers":{"openviking":{"url":` + jsonx.MarshalString(srv.URL+"/mcp") + `,"headers":{"X-API-Key":"k"},"startupTimeoutSec":8}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	s.MCP.ConfigPath = cfgPath

	s.requestMCPReconcileIfChanged("u5f2-stalled-fp")
	select {
	case <-initSeen:
	case <-time.After(10 * time.Second):
		t.Fatalf("openviking MCP reconcile never sent initialize to hanging server")
	}

	start := time.Now()
	s.stopServices(3 * time.Second)
	elapsed := time.Since(start)
	closeDone()

	if elapsed >= 2500*time.Millisecond {
		t.Errorf("stopServices with stalled openviking MCP reconnect took %v, want < 2.5s under one shared shutdown deadline", elapsed)
	}
	if s.DB() != nil {
		t.Errorf("stopServices did not close database before returning")
	}
}

func TestU5Fix2WecomTranscribeWaitsForChildBridgeListener(t *testing.T) {
	s := u5NewBareServer(t, t.TempDir(), t.TempDir())
	if s.MCP != nil {
		s.MCP.Publish = nil
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	s.wecomTranscribeAddr = func() string { return addr }
	s.wecomTranscribeNeed = func(context.Context) error { return nil }

	var lnMu sync.Mutex
	var ln net.Listener
	startedCh := make(chan struct{})
	var postCount atomic.Int32
	go func() {
		time.Sleep(300 * time.Millisecond)
		l, lerr := net.Listen("tcp", addr)
		lnMu.Lock()
		ln = l
		lnMu.Unlock()
		close(startedCh)
		if lerr != nil {
			return
		}
		_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/__alma_go/feishu" {
				postCount.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"text":"ready words"}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
	}()
	t.Cleanup(func() {
		select {
		case <-startedCh:
		case <-time.After(2 * time.Second):
		}
		lnMu.Lock()
		if ln != nil {
			_ = ln.Close()
		}
		lnMu.Unlock()
	})

	audio := filepath.Join(t.TempDir(), "in.ogg")
	if err := os.WriteFile(audio, []byte("fake-ogg"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	txt, err := s.wecomTranscribe(ctx, audio)
	if err != nil || txt != "ready words" || postCount.Load() != 1 {
		t.Errorf("wecomTranscribe with non-empty Child.Addr before bridge listens failed: text=%q err=%v posts=%d, want ready words and 1 POST after listener accepts", txt, err, postCount.Load())
	}
}
