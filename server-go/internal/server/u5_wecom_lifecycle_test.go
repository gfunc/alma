package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/nodechild"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/wecom"
)

func u5Poll(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func u5SeedSettingsDB(t *testing.T, dataDir, settingsJSON string) {
	t.Helper()
	p := filepath.Join(dataDir, store.DBFile)
	if _, err := schema.Migrate(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, settingsJSON); err != nil {
		t.Fatal(err)
	}
}

func u5NewTCPWecomServer(t *testing.T, gwURL, settingsRootJSON, routes string) (*Server, string, *http.Client) {
	t.Helper()
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("ALMA_PLUGINS_DIR", filepath.Join(t.TempDir(), "plugins"))
	if gwURL == "" {
		gwURL = "ws://127.0.0.1:1/u5-unused-fake-gateway"
	}
	t.Setenv("ALMA_WECOM_BOT_WS_URL", gwURL)
	if err := os.MkdirAll(filepath.Join(home, ".config", "alma"), 0o755); err != nil {
		t.Fatal(err)
	}
	u5SeedSettingsDB(t, dataDir, settingsRootJSON)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s := New(Config{
		DataDir:    dataDir,
		PublicPort: port,
		Routes:     routes,
		Child:      nodechild.Config{Lazy: true},
	})
	if s.MCP != nil {
		s.MCP.Publish = nil
	}
	s.openDB()
	s.markStartupDone(true)

	ts := httptest.NewUnstartedServer(http.HandlerFunc(s.ServeHTTP))
	_ = ts.Listener.Close()
	ts.Listener = ln
	ts.Start()
	t.Cleanup(func() {
		ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if s.Wecom != nil {
			_ = s.Wecom.Close(ctx)
		}
		if s.MCP != nil {
			s.MCP.StopAll()
		}
		if db := s.DB(); db != nil {
			_ = db.Close()
		}
	})
	return s, ts.URL, &http.Client{Timeout: 15 * time.Second}
}

func u5HTTP(client *http.Client, method, url, body string) (int, string, time.Duration) {
	start := time.Now()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return 0, err.Error(), time.Since(start)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error(), time.Since(start)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), time.Since(start)
}

func u5WecomSection(enabled bool) string {
	return `{"enabled":` + map[bool]string{true: "true", false: "false"}[enabled] +
		`,"botId":"u5-fake-bot-1","secret":"u5-fake-secret-NOT-REAL","defaultModel":"",` +
		`"allowlistOnly":true,"allowedUserIds":["A205820"],"allowedChatIds":[],"ownerId":"A205820","mentionOnly":true}`
}

func u5StateOf(statusBody string) string {
	var m map[string]any
	_ = json.Unmarshal([]byte(statusBody), &m)
	s, _ := m["state"].(string)
	return s
}

func TestU5WecomLifecycleAndRoutesOnRealTCPServer(t *testing.T) {
	gw := newU5FakeGW(t)
	s, base, client := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")

	// Boot apply with enabled=false performs zero dialing to fake gateway.
	bctx, bcancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := s.Wecom.ApplySettings(bctx); err != nil {
		t.Fatalf("boot ApplySettings: %v", err)
	}
	bcancel()
	time.Sleep(150 * time.Millisecond)
	if gw.dialCount() != 0 {
		t.Fatalf("disabled wecom dialed fake gateway %d times at boot, want 0", gw.dialCount())
	}
	code, body, _ := u5HTTP(client, http.MethodGet, base+"/api/wecom/status", "")
	if code != http.StatusOK || u5StateOf(body) != string(wecom.StateStopped) {
		t.Fatalf("GET /api/wecom/status = %d %s, want 200 stopped", code, body)
	}

	// Enable via real PUT /api/settings -> AfterWrite async apply -> fake gateway auth -> connected.
	enBody := `{"wecom":` + u5WecomSection(true) + `}`
	code, body, dur := u5HTTP(client, http.MethodPut, base+"/api/settings", enBody)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/settings enable wecom = %d %s", code, body)
	}
	if dur >= 2*time.Second {
		t.Errorf("PUT /api/settings took %v, must not block HTTP on WS connect", dur)
	}
	if !u5Poll(8*time.Second, func() bool {
		c, b, _ := u5HTTP(client, http.MethodGet, base+"/api/wecom/status", "")
		return c == 200 && u5StateOf(b) == string(wecom.StateConnected)
	}) {
		_, b, _ := u5HTTP(client, http.MethodGet, base+"/api/wecom/status", "")
		t.Fatalf("wecom never reached connected after settings PUT, last status %s", b)
	}
	subs := gw.rawList("aibot_subscribe")
	if len(subs) == 0 || !strings.Contains(subs[0], `"bot_id":"u5-fake-bot-1"`) {
		t.Fatalf("fake gateway subscribe frames = %v, want bot_id u5-fake-bot-1", subs)
	}
	t.Logf("disabled boot dials=0; enabled via PUT in %v -> connected; subscribe auth frame received", dur.Round(time.Millisecond))

	// Group kill-switch default on: Go routes answer directly over real TCP without lazy Node catch-all shadowing.
	code, body, _ = u5HTTP(client, http.MethodPost, base+"/api/wecom/chats/A205820/send", `{"text":"route hello u5"}`)
	if code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("POST /api/wecom/chats/A205820/send = %d %s, want 200 ok:true", code, body)
	}

	code, body, _ = u5HTTP(client, http.MethodPost, base+"/api/chat/A205820/send-text", `{"text":"cli ping","platform":"wecom"}`)
	if code != http.StatusOK {
		t.Fatalf("send-text platform=wecom = %d %s, want 200", code, body)
	}

	// File send via send-document: SendFile uploads chunks and sends caption once plus media message.
	pdfPath := filepath.Join(t.TempDir(), "u5-brief.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n"+strings.Repeat("u5 fake pdf payload ", 30)), 0o644); err != nil {
		t.Fatal(err)
	}
	capBefore := 0
	for _, r := range gw.rawList("aibot_send_msg") {
		if strings.Contains(r, "cap once u5") {
			capBefore++
		}
	}
	code, body, _ = u5HTTP(client, http.MethodPost, base+"/api/chat/A205820/send-document", `{"filePath":`+strconv.Quote(pdfPath)+`,"caption":"cap once u5","platform":"wecom"}`)
	if code != http.StatusOK {
		t.Fatalf("send-document platform=wecom = %d %s, want 200 (never Invalid chatId)", code, body)
	}
	if len(gw.rawList("aibot_upload_media_init")) == 0 || len(gw.rawList("aibot_upload_media_chunk")) == 0 || len(gw.rawList("aibot_upload_media_finish")) == 0 {
		t.Errorf("SendFile did not run upload init/chunk/finish on fake gateway")
	}
	capAfter := 0
	mediaSeen := false
	for _, r := range gw.rawList("aibot_send_msg") {
		if strings.Contains(r, "cap once u5") {
			capAfter++
		}
		if strings.Contains(r, `"media_id"`) {
			mediaSeen = true
		}
	}
	if capAfter-capBefore != 1 || !mediaSeen {
		t.Errorf("caption count delta = %d (want exactly 1), media_id aibot_send_msg seen = %v", capAfter-capBefore, mediaSeen)
	}
	for _, r := range gw.rawList("aibot_send_msg") {
		if strings.Contains(r, "route hello u5") || strings.Contains(r, "cli ping") {
			if !strings.Contains(r, `"chatid":"A205820"`) {
				t.Errorf("proactive send frame missing string chatid A205820: %s", r)
			}
		}
	}

	// Mapping-only wecom without body platform reaches WeCom too.
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := s.DB().Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES ('th-u5-live-map', 't', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, created_at, updated_at) VALUES ('cm-u5-lm', 'wecom', 'A205820', 'A205820', 'th-u5-live-map', 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	code, body, _ = u5HTTP(client, http.MethodPost, base+"/api/chat/A205820/send-text", `{"text":"mapping push u5"}`)
	if code != http.StatusOK {
		t.Fatalf("send-text via wecom mapping = %d %s, want 200", code, body)
	}

	// Disable via PUT stops connection cleanly and gateway sees close.
	code, _, dur = u5HTTP(client, http.MethodPut, base+"/api/settings", `{"wecom":`+u5WecomSection(false)+`}`)
	if code != http.StatusOK || dur >= 2*time.Second {
		t.Errorf("disable PUT = %d in %v", code, dur)
	}
	if !u5Poll(5*time.Second, func() bool {
		_, b, _ := u5HTTP(client, http.MethodGet, base+"/api/wecom/status", "")
		return u5StateOf(b) == string(wecom.StateStopped)
	}) {
		t.Errorf("status after disable did not become stopped")
	}
	if !u5Poll(3*time.Second, func() bool { return len(gw.closeCodesSeen()) > 0 }) {
		t.Errorf("fake gateway saw no close frame after disable")
	}

	// Reconnect route is served by Go (not 404); on stopped disabled bot returns JSON with ok field.
	code, body, _ = u5HTTP(client, http.MethodPost, base+"/api/wecom/reconnect", "")
	if code == http.StatusNotFound || !strings.Contains(body, `"ok"`) {
		t.Errorf("POST /api/wecom/reconnect = %d %s, want non-404 JSON with ok key", code, body)
	}
}

func TestU5WecomNonBlockingSettingsPutWhenSubscribeHeld(t *testing.T) {
	gw := newU5FakeGW(t)
	gw.setAuthBehavior(false, 0, true, false) // hold subscribe ack forever until cancelled
	s, base, client := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")

	_, body, dur := u5HTTP(client, http.MethodPut, base+"/api/settings", `{"wecom":`+u5WecomSection(true)+`}`)
	if dur >= 2*time.Second {
		t.Errorf("settings PUT blocked %v while WS subscribe unacked; must be async (<2s)", dur)
	}
	if gw.dialCount() == 0 && !u5Poll(3*time.Second, func() bool { return gw.dialCount() > 0 }) {
		t.Fatal("expected WeCom to dial fake gateway after enable PUT")
	}
	time.Sleep(200 * time.Millisecond)
	_, body, _ = u5HTTP(client, http.MethodGet, base+"/api/wecom/status", "")
	if u5StateOf(body) == string(wecom.StateConnected) {
		t.Errorf("status reported connected while subscribe ack held: %s", body)
	}
	closeStart := time.Now()
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.Wecom.Close(cctx)
	if time.Since(closeStart) >= 5*time.Second {
		t.Errorf("Close with held subscribe took %v", time.Since(closeStart))
	}
}

func TestU5WecomForgedOrMissingErrcodeNeverConnected(t *testing.T) {
	cases := []struct {
		name     string
		omitErr  bool
		authCode int
		wrongReq bool
	}{
		{"missing-errcode", true, 0, false},
		{"nonzero-errcode", false, 846001, false},
		{"forged-wrong-req-id-errcode-0", false, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := newU5FakeGW(t)
			gw.setAuthBehavior(tc.omitErr, tc.authCode, false, tc.wrongReq)
			s, _, _ := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(true)+`}`, "")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.Wecom.ApplySettings(ctx)
			if !u5Poll(5*time.Second, func() bool { return len(gw.rawList("aibot_subscribe")) >= 1 }) {
				t.Fatal("gateway received no subscribe frame")
			}
			time.Sleep(800 * time.Millisecond)
			if st := s.Wecom.Status().State; st == wecom.StateConnected {
				t.Errorf("state = connected on %s, must never report connected without genuine subscribe errcode=0 ack", st)
			}
		})
	}
}

func TestU5WecomGroupKillSwitchDisablesGoRoutes(t *testing.T) {
	s, _, _ := u5NewTCPWecomServer(t, "", `{"wecom":`+u5WecomSection(false)+`}`, "-wecom")
	if s.Registry.Enabled(wecom.Group) {
		t.Fatal("ALMA_GO_ROUTES=-wecom should disable wecom group in registry")
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/wecom/status", nil)
	if rt := s.Registry.Lookup(req); rt != nil {
		t.Fatalf("with -wecom, /api/wecom/status must not match Go registry (got group %s)", rt.Group)
	}
}

func TestU5WecomTranscribeTextHelper(t *testing.T) {
	calls := []string{}
	cloud := func(_ context.Context, p string) (string, error) {
		calls = append(calls, "cloud")
		return "  cloud text  ", nil
	}
	local := func(_ context.Context, p string) (string, error) {
		calls = append(calls, "local")
		return "local text", nil
	}
	got, err := wecomTranscribeText(context.Background(), "/tmp/a.amr", cloud, local)
	if err != nil || got != "cloud text" || len(calls) != 1 || calls[0] != "cloud" {
		t.Fatalf("cloud hit = %q %v calls=%v", got, err, calls)
	}

	calls = nil
	cloudMiss := func(context.Context, string) (string, error) {
		calls = append(calls, "cloud")
		return "", errors.New("no cloud")
	}
	got, err = wecomTranscribeText(context.Background(), "/tmp/a.amr", cloudMiss, local)
	if err != nil || got != "local text" || len(calls) != 2 || calls[1] != "local" {
		t.Fatalf("cloud miss fallback = %q %v calls=%v", got, err, calls)
	}

	got, err = wecomTranscribeText(context.Background(), "/tmp/a.amr", cloudMiss, func(context.Context, string) (string, error) { return "", nil })
	if err != nil || got != "" {
		t.Fatalf("missing model empty local = %q %v, want empty nil", got, err)
	}
}

func TestU5WecomVoiceCallbacksWithStubTranscribe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outText string
	}{
		{"transcribed voice text in prompt", "voice text from u5"},
		{"empty transcript sends brief notice not path prompt", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := newU5FakeGW(t)
			threads := newU5ThreadsWSRecorder(t)
			audioBytes := make([]byte, 4096)
			for i := range audioBytes {
				audioBytes[i] = byte(i%250 + 1)
			}
			audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/amr")
				w.Header().Set("Content-Disposition", `attachment; filename="voice.amr"`)
				_, _ = w.Write(audioBytes)
			}))
			defer audioSrv.Close()

			dataDir := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			dbPath := filepath.Join(dataDir, store.DBFile)
			if _, err := schema.Migrate(context.Background(), dbPath); err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			section, _ := jsonx.Parse([]byte(u5WecomSection(true)))
			sectionObj, _ := jsonx.AsObject(section)
			sectionObj.Set("defaultModel", "u5-voice-model")
			root := jsonx.NewObject()
			root.Set("wecom", sectionObj)

			var transcribePaths []string
			var trMu = make(chan struct{}, 1)
			trMu <- struct{}{}
			svc := wecom.New(wecom.Config{
				DB:       func() *sql.DB { return db },
				Settings: func(context.Context) (*jsonx.Object, error) { return root, nil },
				DataDir:  dataDir,
				WSURL:    func() string { return threads.URL },
				HTTP:     func() *http.Client { return &http.Client{Timeout: 10 * time.Second} },
				Logf:     func(string, ...any) {},
				BotWSURL: gw.URL,
				Transcribe: func(ctx context.Context, audioPath string) (string, error) {
					<-trMu
					transcribePaths = append(transcribePaths, audioPath)
					trMu <- struct{}{}
					return tc.outText, nil
				},
			})
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = svc.Close(ctx)
			}()
			actx, acancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer acancel()
			if err := svc.ApplySettings(actx); err != nil {
				t.Fatal(err)
			}
			if !u5Poll(5*time.Second, func() bool { return svc.Status().State == wecom.StateConnected }) {
				t.Fatal("voice test wecom bot did not connect to fake gateway")
			}
			pushed := gw.pushCallback(map[string]any{
				"msgid": "m-u5-voice-1", "chattype": "single", "chatid": "A205820", "msgtype": "voice",
				"from":  map[string]any{"userid": "A205820"},
				"voice": map[string]any{"url": audioSrv.URL + "/voice.amr", "content": ""},
			})
			if !pushed {
				t.Fatal("fake gateway had no current connection to push callback")
			}
			ok := u5Poll(8*time.Second, func() bool {
				<-trMu
				n := len(transcribePaths)
				trMu <- struct{}{}
				if n == 0 {
					return false
				}
				if tc.outText != "" {
					return len(threads.framesContaining("generate_response")) > 0
				}
				for _, raw := range gw.rawList("aibot_respond_msg") {
					if strings.Contains(raw, "语音") {
						return true
					}
				}
				return false
			})
			if !ok {
				t.Fatalf("voice callback did not complete transcribe/dispatch: calls=%d threadsFrames=%d respond=%v",
					len(transcribePaths), len(threads.allRaw()), len(gw.rawList("aibot_respond_msg")))
			}

			<-trMu
			audioPath := transcribePaths[0]
			trMu <- struct{}{}
			if st, err := os.Stat(audioPath); err != nil || st.IsDir() {
				t.Errorf("Transcribe hook was not given downloaded local audio file: %s %v", audioPath, err)
			}

			if tc.outText != "" {
				frames := threads.framesContaining("generate_response")
				joined := strings.Join(frames, "\n")
				if !strings.Contains(joined, tc.outText) {
					t.Errorf("generate_response prompt does not contain transcript %q: %s", tc.outText, joined)
				}
				if strings.Contains(joined, audioPath) {
					t.Errorf("prompt leaked local audio path instead of clean transcript: %s", joined)
				}
			} else {
				foundNotice := false
				for _, raw := range gw.rawList("aibot_respond_msg") {
					if strings.Contains(raw, "语音") {
						foundNotice = true
						if strings.Contains(raw, "wecom/downloads") || strings.Contains(raw, audioPath) {
							t.Errorf("voice notice leaked local file path: %s", raw)
						}
					}
				}
				if !foundNotice {
					t.Errorf("no brief voice notice sent for empty transcript; respond frames=%v", gw.rawList("aibot_respond_msg"))
				}
				if len(threads.framesContaining("generate_response")) != 0 {
					t.Errorf("empty transcript should not start model turn; got generate_response frames")
				}
			}
		})
	}
}
