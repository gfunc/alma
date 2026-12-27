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
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/nodechild"
	"github.com/yetone/alma/server-go/internal/turnprep"
	"github.com/yetone/alma/server-go/internal/wecom"
)

func TestU5FixSettingsResetClosesWecom(t *testing.T) {
	gw := newU5FakeGW(t)
	s, base, client := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")

	code, body, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", `{"wecom":`+u5WecomSection(true)+`}`)
	if code != 200 {
		t.Fatalf("PUT enable = %d %s", code, body)
	}
	if !u5Poll(8*time.Second, func() bool { return s.Wecom.Status().State == wecom.StateConnected }) {
		t.Fatalf("wecom did not reach connected, state=%s", s.Wecom.Status().State)
	}

	code, body, _ = u5HTTP(client, http.MethodPost, base+"/api/settings/reset", "")
	if code != 204 && code != 200 {
		t.Fatalf("POST /api/settings/reset = %d %s", code, body)
	}
	if !u5Poll(5*time.Second, func() bool {
		_, sb, _ := u5HTTP(client, http.MethodGet, base+"/api/wecom/status", "")
		return s.Wecom.Status().State == wecom.StateStopped && u5StateOf(sb) == string(wecom.StateStopped) && len(gw.closeCodesSeen()) > 0
	}) {
		t.Fatalf("after settings reset wecom state=%s closeCodes=%v, want stopped with closed gateway socket", s.Wecom.Status().State, gw.closeCodesSeen())
	}
}

func TestU5FixNodeSettingsSyncReconcilesWecom(t *testing.T) {
	gw := newU5FakeGW(t)
	s, base, client := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")
	code, body, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", `{"wecom":`+u5WecomSection(true)+`}`)
	if code != 200 {
		t.Fatalf("PUT enable = %d %s", code, body)
	}
	if !u5Poll(8*time.Second, func() bool { return s.Wecom.Status().State == wecom.StateConnected }) {
		t.Fatalf("wecom did not reach connected")
	}

	var raw string
	if err := s.DB().QueryRow(`SELECT settings_data FROM app_settings WHERE id = 'default'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	wc, _ := m["wecom"].(map[string]any)
	if wc == nil {
		wc = map[string]any{}
	}
	wc["enabled"] = false
	m["wecom"] = wc
	nextRaw, _ := json.Marshal(m)
	if _, err := s.DB().Exec(`UPDATE app_settings SET settings_data = ? WHERE id = 'default'`, string(nextRaw)); err != nil {
		t.Fatal(err)
	}
	msg, _ := json.Marshal(map[string]any{"type": "settings_updated", "data": m})
	s.onNodeSettingsSync(msg)

	if !u5Poll(5*time.Second, func() bool { return s.Wecom.Status().State == wecom.StateStopped }) {
		t.Fatalf("Node settings_updated sync disabling wecom left state=%s, want stopped", s.Wecom.Status().State)
	}
}

type u5fixSkillsBridge struct{ dir string }

func (b u5fixSkillsBridge) SkillsEnv(context.Context) (string, error) { return b.dir, nil }
func (b u5fixSkillsBridge) SkillsRemoteScan(context.Context, string, string) ([]any, error) {
	return nil, nil
}
func (b u5fixSkillsBridge) SkillsEffect(context.Context, *jsonx.Object) error { return nil }

func TestU5FixTurnAnalysesWecomSpeakerFromRowMetadata(t *testing.T) {
	home, dataDir := t.TempDir(), t.TempDir()
	s := u5NewBareServer(t, home, dataDir)
	if s.MCP != nil {
		s.MCP.Publish = nil
	}
	s.Skills.Bridge = u5fixSkillsBridge{dir: filepath.Join(home, "bundled-skills")}
	db := s.DB()
	if db == nil {
		t.Fatal("s.DB nil")
	}
	now := "2026-12-27T03:00:00.000Z"
	if _, err := db.Exec(`INSERT INTO chat_threads (id, title, model, metadata, created_at, updated_at) VALUES ('tw1', 'WeCom group', '', '{}', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, attached, created_at, updated_at) VALUES ('cmw1', 'wecom', 'wrG1', 'u2', 'tw1', 1, 0, ?, ?)`, now, now); err != nil {
		t.Fatalf("insert mapping: %v", err)
	}
	insMsg := func(storage, parent, inner, role, text, ext string, depth int, ts string) {
		t.Helper()
		msg := jsonx.NewObject()
		msg.Set("id", inner)
		msg.Set("role", role)
		part := jsonx.NewObject()
		part.Set("type", "text")
		part.Set("text", text)
		msg.Set("parts", []any{part})
		meta := jsonx.NewObject()
		if ext != "" {
			meta.Set("externalUserId", ext)
		}
		var par any
		if parent != "" {
			par = parent
		}
		if _, err := db.Exec(`INSERT INTO chat_messages (id, thread_id, parent_id, slot_id, depth, message, timestamp, metadata, created_at, updated_at) VALUES (?, 'tw1', ?, ?, ?, ?, ?, ?, ?, ?)`,
			storage, par, "slot-"+storage, depth, jsonx.MarshalString(msg), ts, jsonx.MarshalString(meta), ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	insMsg("tw1--u1store", "", "ui-u1", "user", "my favorite tea is oolong", "u1", 1, "2026-12-27T03:00:00.000Z")
	insMsg("tw1--a1store", "tw1--u1store", "ui-a1", "assistant", "noted", "", 2, "2026-12-27T03:00:01.000Z")
	if _, err := db.Exec(`UPDATE chat_threads SET metadata = ? WHERE id = 'tw1'`, `{"activePath":["tw1--u1store","tw1--a1store"],"_activePathRebuilt":true,"chronology":{"firstUserMessageAt":"2026-12-27T03:00:00.000Z","lastUserMessageAt":"2026-12-27T03:00:00.000Z","coverage":"active-path"}}`); err != nil {
		t.Fatal(err)
	}

	checkTurn := func(want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		a, why := s.analysesInputs(ctx, db, "tw1", turnprep.EnteredSend{HasText: true}, jsonx.NewObject())
		if why != "" {
			t.Fatalf("analysesInputs why = %q", why)
		}
		got, secWhy := turnprep.AnalysesSections(a)
		if secWhy != "" {
			t.Fatalf("AnalysesSections why = %q", secWhy)
		}
		mem, ok := jsonx.AsObject(got.Val("memory"))
		if !ok || mem == nil {
			t.Fatalf("memory section missing in %s", jsonx.MarshalString(got))
		}
		if uid := mem.Val("userId"); uid != want {
			t.Errorf("turnprep memory userId = %v, want %s (mapping was u2; must use turn's user row metadata)", uid, want)
		}
	}
	checkTurn("wecom:u1")

	insMsg("tw1--u2store", "tw1--a1store", "ui-u2", "user", "mine is coffee", "u2", 3, "2026-12-27T03:00:02.000Z")
	insMsg("tw1--a2store", "tw1--u2store", "ui-a2", "assistant", "ok", "", 4, "2026-12-27T03:00:03.000Z")
	if _, err := db.Exec(`UPDATE chat_threads SET metadata = ? WHERE id = 'tw1'`, `{"activePath":["tw1--u1store","tw1--a1store","tw1--u2store","tw1--a2store"],"_activePathRebuilt":true,"chronology":{"firstUserMessageAt":"2026-12-27T03:00:00.000Z","lastUserMessageAt":"2026-12-27T03:00:02.000Z","coverage":"active-path"}}`); err != nil {
		t.Fatal(err)
	}
	checkTurn("wecom:u2")
}

func TestU5FixOVStartupErrorInStatus(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedURL := "http://" + ln.Addr().String()
	_ = ln.Close()

	root := `{"memory":{"source":"builtin","openviking":{"baseUrl":"` + closedURL + `","apiKey":"u5fix-key"}}}`
	s, base, client := u5NewTCPWecomServer(t, "", root, "")
	_ = s
	putBody := `{"memory":{"enabled":true,"source":"openviking","openviking":{"baseUrl":"` + closedURL + `","apiKey":"u5fix-key"}}}`
	code, body, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", putBody)
	if code != 200 {
		t.Fatalf("PUT openviking switch = %d %s", code, body)
	}

	if !u5Poll(20*time.Second, func() bool {
		c, b, _ := u5HTTP(client, http.MethodGet, base+"/api/memories/ov-migrate/status", "")
		if c != 200 {
			return false
		}
		var m map[string]any
		if json.Unmarshal([]byte(b), &m) != nil {
			return false
		}
		le, _ := m["lastError"].(string)
		return m["running"] == false && strings.TrimSpace(le) != ""
	}) {
		_, b, _ := u5HTTP(client, http.MethodGet, base+"/api/memories/ov-migrate/status", "")
		t.Fatalf("startup OV health failure never surfaced lastError in /api/memories/ov-migrate/status: %s", b)
	}
}

func TestU5FixMCPMergeExplicitURLAndCleanRemoteEntry(t *testing.T) {
	t.Run("apiKeyOnlyDoesNotDefaultTo1933", func(t *testing.T) {
		s := u5NewBareServer(t, t.TempDir(), t.TempDir())
		if _, err := s.DB().Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', '{"memory":{"openviking":{"apiKey":"only-key"}}}', 'c', 'u')`); err != nil {
			t.Fatal(err)
		}
		merged := s.mergeOpenVikingMCPServer(jsonx.NewObject())
		if merged.Val("openviking") != nil {
			t.Fatalf("apiKey-only settings produced managed openviking entry %v, want absent without explicit baseUrl", jsonx.MarshalString(merged))
		}
	})

	t.Run("replacesCommandWithCleanHTTP", func(t *testing.T) {
		s := u5NewBareServer(t, t.TempDir(), t.TempDir())
		if _, err := s.DB().Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', '{"memory":{"openviking":{"baseUrl":"http://127.0.0.1:19401","apiKey":"k2"}}}', 'c', 'u')`); err != nil {
			t.Fatal(err)
		}
		in := jsonx.NewObject()
		prev := jsonx.NewObject()
		prev.Set("command", "npx")
		prev.Set("args", []any{"-y", "ov-mcp"})
		prev.Set("startupTimeoutSec", 33.0)
		in.Set("openviking", prev)
		merged := s.mergeOpenVikingMCPServer(in)
		entry, ok := jsonx.AsObject(merged.Val("openviking"))
		if !ok || entry == nil {
			t.Fatal("managed openviking entry missing")
		}
		if entry.Has("command") || entry.Has("args") {
			t.Errorf("managed openviking entry kept command/args selecting stdio: %s", jsonx.MarshalString(entry))
		}
		if entry.Val("url") != "http://127.0.0.1:19401/mcp" {
			t.Errorf("url = %v", entry.Val("url"))
		}
		h, _ := jsonx.AsObject(entry.Val("headers"))
		if h == nil || h.Val("X-API-Key") != "k2" {
			t.Errorf("headers = %s", jsonx.MarshalString(entry.Val("headers")))
		}
	})
}

func TestU5FixWecomTranscribeEmptyChildErrors(t *testing.T) {
	s := u5NewBareServer(t, t.TempDir(), t.TempDir())
	if s.MCP != nil {
		s.MCP.Publish = nil
	}
	s.Child = nodechild.New(nodechild.Config{Lazy: true})
	audio := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(audio, []byte("fake-ogg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	txt, err := s.wecomTranscribe(ctx, audio)
	if err == nil || txt != "" {
		t.Fatalf("empty child address with unreachable wake must return error not silent empty transcript, got text=%q err=%v", txt, err)
	}
}

func TestU5FixWecomTranscribeDecodeSkipCloudAndWakeSeams(t *testing.T) {
	s := u5NewBareServer(t, t.TempDir(), t.TempDir())
	if s.MCP != nil {
		s.MCP.Publish = nil
	}

	var bodies []map[string]any
	responses := []struct {
		status int
		body   string
	}{
		{200, "not json at all"},
		{200, `{"text":"  ok words  "}`},
		{502, `{"error":"whisper local down"}`},
	}
	idx := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		if idx >= len(responses) {
			w.WriteHeader(500)
			return
		}
		r0 := responses[idx]
		idx++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(r0.status)
		_, _ = io.WriteString(w, r0.body)
	}))
	defer srv.Close()
	stubAddr := strings.TrimPrefix(srv.URL, "http://")

	audio := filepath.Join(t.TempDir(), "v.ogg")
	if err := os.WriteFile(audio, []byte("ogg"), 0o600); err != nil {
		t.Fatal(err)
	}

	addr := ""
	s.wecomTranscribeAddr = func() string { return addr }
	wakeCalls := 0
	s.wecomTranscribeNeed = func(ctx context.Context) error {
		wakeCalls++
		addr = stubAddr
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	txt, err := s.wecomTranscribe(ctx, audio)
	if err == nil || txt != "" {
		t.Fatalf("HTTP 200 non-JSON body must return decode error, got text=%q err=%v", txt, err)
	}
	if wakeCalls != 1 || len(bodies) != 1 || bodies[0]["skipCloud"] != true || bodies[0]["path"] != audio {
		t.Fatalf("wake/skipCloud contract failed: wakeCalls=%d bodies=%v", wakeCalls, bodies)
	}

	txt, err = s.wecomTranscribe(ctx, audio)
	if err != nil || txt != "ok words" {
		t.Fatalf("valid JSON 200 = (%q, %v), want (ok words, nil)", txt, err)
	}
	if wakeCalls != 1 {
		t.Errorf("wake called %d times when child already reachable, want still 1", wakeCalls)
	}

	_, err = s.wecomTranscribe(ctx, audio)
	if err == nil || !strings.Contains(err.Error(), "whisper local down") {
		t.Fatalf("HTTP 502 error = %v, want upstream error message", err)
	}
}
