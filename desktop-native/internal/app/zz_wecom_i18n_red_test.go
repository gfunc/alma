package app

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/i18n"
	"github.com/yetone/alma/desktop-native/internal/theme"
)

type wecomI18nFake struct {
	mu        sync.Mutex
	lang      string
	state     string
	lastError string
	sendPaths []string
	sendBodys []string
}

func (f *wecomI18nFake) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"general": map[string]any{"language": f.lang},
			"wecom": map[string]any{
				"enabled": true, "botId": "bot123", "secret": "secret-value",
				"defaultModel": "", "allowlistOnly": true,
				"allowedUserIds": []string{"u1001"}, "allowedChatIds": []string{"c2002"},
				"ownerId": "owner-1", "mentionOnly": true,
			},
		})
	case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
		_, _ = io.WriteString(w, `{}`)
	case r.URL.Path == "/api/wecom/status" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"state": f.state, "lastError": f.lastError, "connectedAt": nil})
	case strings.HasPrefix(r.URL.Path, "/api/wecom/chats/") && strings.HasSuffix(r.URL.Path, "/send") && r.Method == http.MethodPost:
		f.sendPaths = append(f.sendPaths, r.URL.Path)
		f.sendBodys = append(f.sendBodys, string(body))
		_, _ = io.WriteString(w, `{"ok":true}`)
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}

func (f *wecomI18nFake) sends() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sendPaths...), append([]string(nil), f.sendBodys...)
}

func pumpWecomI18n(tt *ui.Tester, ch chan func(), maxWait time.Duration, done func() bool) {
	deadline := time.Now().Add(maxWait)
	for {
		for drained := false; !drained; {
			select {
			case fn := <-ch:
				fn()
			default:
				drained = true
			}
		}
		tt.Advance(20 * time.Millisecond)
		tt.Frame()
		if done() || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func mountWecomI18n(t *testing.T, f *wecomI18nFake) (*App, *ui.Tester, chan func()) {
	t.Helper()
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	i18n.SetLanguage(f.lang)
	tt := ui.NewTester(a.SettingsView, 980, 1400)
	tt.SetDark(false)
	pumpWecomI18n(tt, ch, 4*time.Second, func() bool { return a.sw.local != nil })
	pageState[chState](&a.sw, "channels").tab = "wecom"
	pumpWecomI18n(tt, ch, 4*time.Second, func() bool {
		st := pageState[chState](&a.sw, "channels")
		return st.wc.status != nil && st.wc.status.State == f.state
	})
	for i := 0; i < 4; i++ {
		tt.Advance(30 * time.Millisecond)
		tt.Frame()
	}
	return a, tt, ch
}

func TestWecomChannelTabLabelLocalized(t *testing.T) {
	for _, tc := range []struct{ lang, want, notWant string }{
		{"zh", "企业微信", "WeCom"},
		{"en", "WeCom", "企业微信"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			f := &wecomI18nFake{lang: tc.lang, state: "connected"}
			_, tt, _ := mountWecomI18n(t, f)
			if _, ok := tt.Find(tc.want); !ok {
				t.Errorf("tab strip missing exact label %q; texts=%v", tc.want, tt.Texts())
			}
			if _, ok := tt.Find(tc.notWant); ok {
				t.Errorf("tab strip unexpectedly shows %q under lang=%s", tc.notWant, tc.lang)
			}
			if !tt.HasText("Telegram") {
				t.Errorf("unrelated tab Telegram should keep its label")
			}
		})
	}

	t.Run("retro-zh", func(t *testing.T) {
		prevW3 := w3Cur
		prevLang := i18n.Language()
		t.Cleanup(func() {
			w3Cur = prevW3
			i18n.SetLanguage(prevLang)
		})
		i18n.SetLanguage("zh")
		st := &chState{tab: "wecom"}
		tt := ui.NewTester(func(c *ui.Context) {
			w3Cur = w3State{sk: &w3Skin{}, t: poiChromes["poi-light"].t}
			ui.Column(c).Size(920, 80).Padding(10).Children(func() {
				chTabsList(c, theme.For(false), st, chTabs)
			})
		}, 940, 100)
		tt.Frame()
		if _, ok := tt.Find("企业微信"); !ok {
			t.Errorf("retro tab strip missing 企业微信; texts=%v", tt.Texts())
		}
	})
}

func TestWecomPageChineseI18nAndLayout(t *testing.T) {
	f := &wecomI18nFake{lang: "zh", state: "connected"}
	_, tt, ch := mountWecomI18n(t, f)

	for _, want := range []string{
		"企业微信", "企业微信机器人", "启用企业微信机器人", "连接状态", "当前状态", "已连接",
		"默认模型", "所有者 User ID", "仅允许白名单", "白名单用户", "白名单群聊", "仅响应 @ 提及",
		"添加", "发送测试消息", "目标 Chat ID", "消息内容", "测试消息", "发送",
	} {
		if _, ok := tt.Find(want); !ok {
			t.Errorf("zh WeCom page missing text %q", want)
		}
	}
	if len(tt.FindAll("connected")) != 0 {
		t.Errorf("raw state string connected shown as standalone text")
	}
	if n := len(tt.FindAll("Test Send")); n > 1 {
		t.Errorf("Test Send text appears %d times, want at most 1", n)
	}
	for _, gone := range []string{"(mentionOnly)", "Connect Go's native", "Toggle token", "WeCom userid to allow"} {
		if tt.HasText(gone) {
			t.Errorf("hardcoded English/internal text still shown: %q", gone)
		}
	}

	botR, okBot := tt.Find("Bot ID")
	const baseEnHint = "A replaced bot stops auto-reconnecting so two instances do not kick each other. Use Reconnect to take over manually."
	const zhHint = "机器人被其他实例顶替后会停止自动重连，避免互相挤下线。可点击重连手动接管。"
	if hr, ok := firstTextRect(tt, zhHint, baseEnHint); ok && okBot {
		if math.Abs(float64(hr.X-botR.X)) > 1.5 {
			t.Errorf("status reconnect hint left X = %.2f, want aligned with Bot ID label X = %.2f", hr.X, botR.X)
		}
	} else if !ok {
		t.Errorf("reconnect hint text not found")
	}
	if hr, ok := tt.Find(zhHint); ok && okBot {
		stTitle, stOK := tt.Find("当前状态")
		nextTitle, nextOK := tt.Find("发送测试消息")
		if !stOK || !nextOK {
			t.Errorf("status row title or next group title missing for hint bounds check")
		} else {
			if hr.Y <= stTitle.Y {
				t.Errorf("status hint Y %.2f should be below status row title Y %.2f (inside row)", hr.Y, stTitle.Y)
			}
			if hr.Y+hr.H >= nextTitle.Y {
				t.Errorf("status hint bottom %.2f should be above next group title Y %.2f (inside status card)", hr.Y+hr.H, nextTitle.Y)
			}
		}
	}

	const baseEnTestDesc = "Sends a proactive text to a raw WeCom userid or group chatid through the connected bot."
	const zhTestDesc = "通过已连接的企业微信机器人，向指定用户或群聊发送一条测试文本。"
	if dr, ok := firstTextRect(tt, zhTestDesc, baseEnTestDesc); ok && okBot {
		if math.Abs(float64(dr.X-botR.X)) > 1.5 {
			t.Errorf("test card description left X = %.2f, want aligned inside card with Bot ID label X = %.2f", dr.X, botR.X)
		}
	} else if !ok {
		t.Errorf("test card description not found")
	}

	if _, ok := tt.Find("发送"); !ok {
		t.Fatalf("zh send button missing")
	}
	if !clickLastLabelRect(tt, "发送") {
		t.Fatal("could not click zh send button")
	}
	pumpWecomI18n(tt, ch, 4*time.Second, func() bool {
		_, bodies := f.sends()
		return len(bodies) > 0
	})
	_, bodies := f.sends()
	if len(bodies) == 0 {
		t.Fatal("clicking zh send button did not POST test message")
	}
	if !strings.Contains(bodies[0], "来自 Alma 的测试消息") || strings.Contains(bodies[0], "Hello from Alma") {
		t.Errorf("zh default test message sent = %s, want localized Chinese default text", bodies[0])
	}
	pumpWecomI18n(tt, ch, 4*time.Second, func() bool { return tt.HasText("测试消息已发送") })
	if !tt.HasText("测试消息已发送") {
		t.Errorf("localized send success feedback not visible in card; texts=%v", tt.Texts())
	}
}

func TestWecomPageEnglishI18n(t *testing.T) {
	f := &wecomI18nFake{lang: "en", state: "connected"}
	_, tt, ch := mountWecomI18n(t, f)

	for _, want := range []string{
		"WeCom", "Enable WeCom Bot", "Status", "Connected", "Mention Only",
		"Connection Status", "Send a Test Message", "Test message", "Send", "Target Chat ID", "Message Text",
	} {
		if _, ok := tt.Find(want); !ok {
			t.Errorf("en WeCom page missing text %q", want)
		}
	}
	if len(tt.FindAll("connected")) != 0 {
		t.Errorf("raw lowercase connected shown instead of localized Connected")
	}
	if n := len(tt.FindAll("Test Send")); n > 1 {
		t.Errorf("duplicate Test Send label+button text appears %d times", n)
	}
	for _, gone := range []string{"(mentionOnly)", "Connect Go's native", "Toggle token"} {
		if tt.HasText(gone) {
			t.Errorf("unwanted legacy text shown: %q", gone)
		}
	}
	if !clickLastLabelRect(tt, "Send") {
		t.Fatal("en Send button not found")
	}
	pumpWecomI18n(tt, ch, 4*time.Second, func() bool {
		_, bodies := f.sends()
		return len(bodies) > 0
	})
	paths, bodies := f.sends()
	if len(paths) == 0 || paths[0] != "/api/wecom/chats/owner-1/send" || !strings.Contains(bodies[0], "Hello from Alma") {
		t.Fatalf("en test send paths=%v bodies=%v", paths, bodies)
	}
}

func firstTextRect(tt *ui.Tester, texts ...string) (ui.Rect, bool) {
	for _, s := range texts {
		if r, ok := tt.Find(s); ok {
			return r, true
		}
	}
	return ui.Rect{}, false
}
