package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

type u5WecomFakeState struct {
	mu           sync.Mutex
	enabled      bool
	state        string
	lastError    string
	reconnects   int
	sendPaths    []string
	sendBodies   []string
	putBodies    []string
	failTestSend bool
}

func (f *u5WecomFakeState) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"wecom": map[string]any{
				"enabled": f.enabled, "botId": "u5-bot-id", "secret": "u5-secret-value", "defaultModel": "",
				"allowlistOnly": true, "allowedUserIds": []string{}, "allowedChatIds": []string{},
				"ownerId": "A205820", "mentionOnly": true, "noMentionChatIds": []string{},
			},
		})
	case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
		f.putBodies = append(f.putBodies, string(body))
		_, _ = io.WriteString(w, `{}`)
	case r.URL.Path == "/api/wecom/status" && r.Method == http.MethodGet:
		resp := map[string]any{"state": f.state, "lastError": f.lastError, "connectedAt": nil}
		_ = json.NewEncoder(w).Encode(resp)
	case r.URL.Path == "/api/wecom/reconnect" && r.Method == http.MethodPost:
		f.reconnects++
		f.state = "connected"
		f.lastError = ""
		_, _ = io.WriteString(w, `{"ok":true}`)
	case strings.HasPrefix(r.URL.Path, "/api/wecom/chats/") && strings.HasSuffix(r.URL.Path, "/send") && r.Method == http.MethodPost:
		f.sendPaths = append(f.sendPaths, r.URL.Path)
		f.sendBodies = append(f.sendBodies, string(body))
		if f.failTestSend {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"WeCom bot not connected"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}

func (f *u5WecomFakeState) snapshot() (int, []string, []string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconnects, append([]string(nil), f.sendPaths...), append([]string(nil), f.sendBodies...), append([]string(nil), f.putBodies...)
}

func u5OpenWecomTab(t *testing.T, a *App, tt *ui.Tester, ch chan func()) {
	t.Helper()
	pumpSettingsFrames(t, tt, ch, 3*time.Second, func() bool { return a.sw.local != nil })
	for i := 0; i < 100 && !tt.HasText("WeCom"); i++ {
		tt.Advance(30 * time.Millisecond)
		tt.Frame()
	}
	if !tt.HasText("WeCom") {
		t.Fatalf("Channels settings has no WeCom tab; texts=%v", tt.Texts())
	}
	if err := tt.Click("WeCom"); err != nil {
		t.Fatalf("click WeCom tab: %v", err)
	}
	pumpSettingsFrames(t, tt, ch, 3*time.Second, func() bool { return tt.HasText("Bot ID") && tt.HasText("Bot Secret") })
}

func u5WecomPutHas(puts []string, key string, want any) bool {
	for _, raw := range puts {
		var body map[string]any
		if json.Unmarshal([]byte(raw), &body) != nil {
			continue
		}
		if sec, ok := body["wecom"].(map[string]any); ok && sec[key] == want {
			return true
		}
	}
	return false
}

func TestU5WecomTabFieldsDefaultsHelpAndStatusReconnect(t *testing.T) {
	f := &u5WecomFakeState{state: "replaced", lastError: "kicked by another instance"}
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	tt := ui.NewTester(a.SettingsView, 1100, 3600)
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool { return a.sw.local != nil && tt.HasText("WeCom") })
	if err := tt.Click("WeCom"); err != nil {
		t.Fatalf("click WeCom tab: %v", err)
	}
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		return pageState[chState](&a.sw, "channels").tab == "wecom" && tt.HasText("WeCom bot")
	})

	if _, ok := tt.Find("Bot ID"); ok {
		t.Errorf("Bot ID row must stay hidden while WeCom is off")
	}
	if _, ok := tt.Find("Bot Secret"); ok {
		t.Errorf("Bot Secret row must stay hidden while WeCom is off")
	}

	wecomUnifyClickSwitch(t, tt, "WeCom bot")
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		_, _, _, puts := f.snapshot()
		return u5WecomPutHas(puts, "enabled", true) && tt.HasText("Bot ID") && tt.HasText("Bot Secret")
	})
	_, _, _, puts := f.snapshot()
	if !u5WecomPutHas(puts, "enabled", true) {
		t.Errorf("PUT /api/settings did not emit wecom enabled patch; puts=%v", puts)
	}

	for _, label := range []string{"Bot ID", "Bot Secret", "Owner User ID", "Allowlist", "Mention"} {
		if !tt.HasText(label) {
			t.Errorf("WeCom tab missing label %q; texts=%v", label, tt.Texts())
		}
	}
	allText := strings.ToLower(strings.Join(tt.Texts(), "\n"))
	if !strings.Contains(allText, "quote-only") || !strings.Contains(allText, "@-delivery") {
		t.Errorf("mentionOnly help text must explain upstream @-delivery and quote-only conservative drop; texts=%v", tt.Texts())
	}
	if !strings.Contains(allText, "rejected") || !strings.Contains(allText, "allowlist") {
		t.Errorf("allowlist help text must state empty allowlist rejects senders; texts=%v", tt.Texts())
	}

	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool { return tt.HasText("replaced") })
	if !tt.HasText("replaced") {
		t.Fatalf("status state 'replaced' not rendered from /api/wecom/status; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("Reconnect"); !ok {
		t.Fatal("Reconnect button not shown for replaced state")
	}
	clickLastLabelRect(tt, "Reconnect")
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		n, _, _, _ := f.snapshot()
		st := pageState[chState](&a.sw, "channels")
		return n >= 1 && st.wc.status != nil && st.wc.status.State == "connected"
	})
	if !tt.HasText("Connected") {
		t.Errorf("localized Connected status label not rendered after reconnect; texts=%v", tt.Texts())
	}
	n, _, _, _ := f.snapshot()
	if n != 1 {
		t.Errorf("POST /api/wecom/reconnect called %d times, want 1", n)
	}

	wecomUnifyFill(t, tt, ch, "Bot ID", "u5-bot-edited", func() string { return a.sw.str("wecom.botId") }, func() bool {
		_, _, _, ps := f.snapshot()
		return u5WecomPutHas(ps, "botId", "u5-bot-edited")
	})
	wecomUnifyFill(t, tt, ch, "Bot Secret", "u5-secret-edited", func() string { return a.sw.str("wecom.secret") }, func() bool {
		_, _, _, ps := f.snapshot()
		return u5WecomPutHas(ps, "secret", "u5-secret-edited")
	})
	_, _, _, puts = f.snapshot()
	if !u5WecomPutHas(puts, "botId", "u5-bot-edited") || !u5WecomPutHas(puts, "secret", "u5-secret-edited") {
		t.Errorf("editing Bot ID or Secret did not persist through PUT /api/settings; puts=%v", puts)
	}
}

func TestU5WecomTestSendPostsExpectedPathAndBodyAndSurfacesError(t *testing.T) {
	f := &u5WecomFakeState{state: "connected", enabled: true}
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	tt := ui.NewTester(a.SettingsView, 1100, 3600)
	u5OpenWecomTab(t, a, tt, ch)

	if !clickLastLabelRect(tt, "Send") {
		t.Fatal("Send button not found on WeCom tab")
	}
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		_, paths, _, _ := f.snapshot()
		return len(paths) >= 1
	})
	_, paths, bodies, _ := f.snapshot()
	if len(paths) == 0 || paths[0] != "/api/wecom/chats/A205820/send" {
		t.Fatalf("test send path = %v, want [/api/wecom/chats/A205820/send]", paths)
	}
	if len(bodies) == 0 || !strings.Contains(bodies[0], `"text"`) || !strings.Contains(bodies[0], "Hello") {
		t.Fatalf("test send body = %v, want JSON {text: ...} default message", bodies)
	}

	f.mu.Lock()
	f.failTestSend = true
	f.mu.Unlock()
	if !clickLastLabelRect(tt, "Send") {
		t.Fatal("Send button not found for second test send")
	}
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		return tt.HasText("WeCom bot not connected")
	})
	if !tt.HasText("WeCom bot not connected") {
		t.Errorf("400 error from test send not surfaced in UI; texts=%v", tt.Texts())
	}
}
