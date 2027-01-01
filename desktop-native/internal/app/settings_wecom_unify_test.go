package app

import (
	"encoding/json"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/yetone/alma/desktop-native/internal/i18n"
)

type wecomUnifyFake struct {
	mu            sync.Mutex
	lang          string
	state         string
	lastError     string
	reconnectFail bool
	failTestSend  bool
	reconnects    int
	store         map[string]any
	puts          []map[string]any
	sendPaths     []string
	sendBodies    []string
}

func newWecomUnifyFake(lang string, enabled bool, state, lastErr string) *wecomUnifyFake {
	return &wecomUnifyFake{
		lang:      lang,
		state:     state,
		lastError: lastErr,
		store: map[string]any{
			"general": map[string]any{"language": lang},
			"wecom": map[string]any{
				"enabled": enabled, "botId": "wc-bot-123", "secret": "wc-secret-xyz",
				"defaultModel": "", "allowlistOnly": true,
				"allowedUserIds": []any{"u1001"}, "allowedChatIds": []any{"g2002"},
				"ownerId": "owner-1", "mentionOnly": true, "noMentionChatIds": []any{},
			},
		},
	}
}

func (f *wecomUnifyFake) handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.puts = append(f.puts, body)
		f.store = chJSMerge(f.store, body)
		out := f.store
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(f.store)
	case r.URL.Path == "/api/wecom/status" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"state": f.state, "lastError": f.lastError, "connectedAt": nil})
	case r.URL.Path == "/api/wecom/reconnect" && r.Method == http.MethodPost:
		f.reconnects++
		if f.reconnectFail {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"WeCom reconnect denied by fake"}`)
			return
		}
		f.state = "connected"
		f.lastError = ""
		_, _ = io.WriteString(w, `{"ok":true}`)
	case strings.HasPrefix(r.URL.Path, "/api/wecom/chats/") && strings.HasSuffix(r.URL.Path, "/send") && r.Method == http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		f.sendPaths = append(f.sendPaths, r.URL.Path)
		f.sendBodies = append(f.sendBodies, string(raw))
		if f.failTestSend {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"WeCom bot not connected"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	case r.URL.Path == "/api/providers" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `[{"id":"wcprov","name":"WC Provider","type":"custom","enabled":true,"apiKey":"sk-test","baseURL":"http://127.0.0.1/v1"}]`)
	case r.URL.Path == "/api/providers/wcprov/models" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"models":[{"id":"alpha","name":"WC Alpha Model"},{"id":"beta","name":"WC Beta Model"}]}`)
	case r.URL.Path == "/api/workspaces" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `[]`)
	case r.URL.Path == "/api/channels/wecom" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"channels":[]}`)
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}

func (f *wecomUnifyFake) wecomEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, _ := f.store["wecom"].(map[string]any)
	on, _ := w["enabled"].(bool)
	return on
}

func (f *wecomUnifyFake) reconnectCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconnects
}

func (f *wecomUnifyFake) setReconnectFail(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconnectFail = v
}

func (f *wecomUnifyFake) setFailTestSend(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failTestSend = v
}

func (f *wecomUnifyFake) hasWecomPut(key string, want any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.puts {
		if sec, ok := p["wecom"].(map[string]any); ok && reflect.DeepEqual(sec[key], want) {
			return true
		}
	}
	return false
}

func (f *wecomUnifyFake) listPutHasAll(key string, items ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.puts {
		sec, ok := p["wecom"].(map[string]any)
		if !ok {
			continue
		}
		arr, ok := sec[key].([]any)
		if !ok {
			continue
		}
		all := true
		for _, want := range items {
			found := false
			for _, v := range arr {
				if v == want {
					found = true
					break
				}
			}
			if !found {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

func (f *wecomUnifyFake) lastSend() (int, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sendPaths) == 0 {
		return 0, "", ""
	}
	return len(f.sendPaths), f.sendPaths[len(f.sendPaths)-1], f.sendBodies[len(f.sendBodies)-1]
}

func mountWecomUnify(t *testing.T, f *wecomUnifyFake, width, height int, scale float32) (*App, *ui.Tester, chan func()) {
	t.Helper()
	chIsolateLocal(t)
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	prevLang := i18n.Language()
	t.Cleanup(func() { i18n.SetLanguage(prevLang) })
	i18n.SetLanguage(f.lang)
	tt := ui.NewTester(a.SettingsView, width, height)
	tt.SetDark(false)
	if scale > 0 {
		tt.SetScale(scale)
	}
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool { return a.sw.local != nil })
	pageState[chState](&a.sw, "channels").tab = "wecom"
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		st := pageState[chState](&a.sw, "channels")
		on := a.sw.on("wecom.enabled")
		return st.tab == "wecom" && on == f.wecomEnabled() && (!on || st.wc.status != nil)
	})
	wecomUnifyFrames(tt, ch, 8)
	return a, tt, ch
}

func wecomUnifyFrames(tt *ui.Tester, ch chan func(), n int) {
	for i := 0; i < n; i++ {
		drainSettingsUpdates(ch)
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
}

func wecomUnifyLeftmost(tt *ui.Tester, s string) (ui.Rect, bool) {
	rs := tt.FindAll(s)
	if len(rs) == 0 {
		return ui.Rect{}, false
	}
	best := rs[0]
	for _, r := range rs[1:] {
		if r.X < best.X-0.5 || (math.Abs(float64(r.X-best.X)) <= 0.5 && r.Y < best.Y) {
			best = r
		}
	}
	return best, true
}

func wecomUnifySwitchRect(tt *ui.Tester, s string) (ui.Rect, bool) {
	rs := tt.FindAll(s)
	if len(rs) < 2 {
		return ui.Rect{}, false
	}
	best := rs[0]
	for _, r := range rs[1:] {
		if r.X > best.X+0.5 || (math.Abs(float64(r.X-best.X)) <= 0.5 && r.Y > best.Y) {
			best = r
		}
	}
	return best, true
}

func wecomUnifyWidest(tt *ui.Tester, s string) (ui.Rect, bool) {
	rs := tt.FindAll(s)
	if len(rs) == 0 {
		return ui.Rect{}, false
	}
	best := rs[0]
	for _, r := range rs[1:] {
		if r.W > best.W {
			best = r
		}
	}
	return best, true
}

func wecomUnifyInputRect(tt *ui.Tester, s string) (ui.Rect, bool) {
	rs := tt.FindAll(s)
	if len(rs) == 0 {
		return ui.Rect{}, false
	}
	best := rs[0]
	for _, r := range rs[1:] {
		if r.X > best.X+0.5 || (math.Abs(float64(r.X-best.X)) <= 0.5 && r.W > best.W) {
			best = r
		}
	}
	return best, true
}

func wecomUnifyClickSwitch(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	r, ok := wecomUnifySwitchRect(tt, label)
	if !ok {
		t.Fatalf("switch %q not found; texts=%v", label, tt.Texts())
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
}

func wecomUnifyFill(t *testing.T, tt *ui.Tester, ch chan func(), label, val string, cur func() string, done func() bool) {
	t.Helper()
	r, ok := wecomUnifyInputRect(tt, label)
	if !ok {
		t.Fatalf("input %q not found; texts=%v", label, tt.Texts())
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	if !pumpWecomParity(tt, ch, 3*time.Second, func() bool {
		active, _ := tt.TextInputActive()
		return active
	}) {
		t.Fatalf("input %q did not focus text input after clicking rect %+v (all=%+v)", label, r, tt.FindAll(label))
	}
	tt.Command("selectAll")
	tt.Frame()
	tt.Command("delete")
	tt.Frame()
	tt.Type(val)
	wecomUnifyFrames(tt, ch, 3)
	if !pumpWecomParity(tt, ch, 8*time.Second, done) {
		t.Fatalf("input %q fill %q not saved (cur=%q, done=%v, rect=%+v, focused=%v, active=%v)", label, val, cur(), done(), r, tt.Focused(label), func() bool { b, _ := tt.TextInputActive(); return b }())
	}
}

func wecomUnifyAddToList(t *testing.T, tt *ui.Tester, ch chan func(), listLabel, id string, done func() bool) {
	t.Helper()
	inR, ok := wecomUnifyInputRect(tt, listLabel)
	if !ok {
		t.Fatalf("list input %q missing", listLabel)
	}
	tt.ClickAt(inR.X+inR.W/2, inR.Y+inR.H/2)
	pumpSettingsFrames(t, tt, ch, 3*time.Second, func() bool {
		active, _ := tt.TextInputActive()
		return active
	})
	tt.Command("selectAll")
	tt.Frame()
	tt.Command("delete")
	tt.Frame()
	tt.Type(id)
	wecomUnifyFrames(tt, ch, 3)
	adds := tt.FindAll(i18n.T("common.add", "Add"))
	var addR ui.Rect
	found := false
	for _, r := range adds {
		if math.Abs(float64((r.Y+r.H/2)-(inR.Y+inR.H/2))) < 25 && r.X > inR.X && (!found || r.X < addR.X) {
			addR, found = r, true
		}
	}
	if !found {
		t.Fatalf("Add button for %q not found near Y=%.1f (adds=%v)", listLabel, inR.Y, adds)
	}
	tt.ClickAt(addR.X+addR.W/2, addR.Y+addR.H/2)
	pumpSettingsFrames(t, tt, ch, 6*time.Second, done)
}

func TestWeComUnifyOffProgressiveDisclosure(t *testing.T) {
	for _, tc := range []struct {
		lang, botName, botDesc, showInList, selectModel, accessTitle, owner, allowlistOnly, allowedUsers, mention, testChat, send string
	}{
		{"en", "WeCom bot", "Chat with Alma from WeCom", "Show channel chats in the chat list", "Select a model…", "Who it answers", "Owner User ID", "Allowlist Only", "Allowed User IDs", "Mention Only", "Target Chat ID", "Send"},
		{"zh", "企业微信机器人", "在企业微信里和 Alma 聊天", "在会话列表中显示渠道对话", "选择模型…", "谁能和它说话", "所有者 User ID", "仅允许白名单", "白名单用户", "仅响应 @ 提及", "目标 Chat ID", "发送"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			f := newWecomUnifyFake(tc.lang, false, "disconnected", "")
			a, tt, ch := mountWecomUnify(t, f, 980, 2600, 1)

			botR, okBot := wecomUnifyLeftmost(tt, tc.botName)
			if !okBot {
				t.Errorf("off state missing bot card title %q", tc.botName)
			}
			if len(tt.FindAll(tc.botName)) < 2 {
				t.Errorf("off state bot switch labeled %q missing (matches=%d)", tc.botName, len(tt.FindAll(tc.botName)))
			}
			if !tt.HasText(tc.botDesc) {
				t.Errorf("off state bot description %q missing (want chBotDesc subtitle)", tc.botDesc)
			}
			showR, okShow := wecomUnifyLeftmost(tt, tc.showInList)
			if !okShow {
				t.Errorf("off state show-in-list row %q missing", tc.showInList)
			}
			if okBot && okShow && showR.Y <= botR.Y {
				t.Errorf("bot card row Y %.2f must sit above show-in-list row Y %.2f", botR.Y, showR.Y)
			}

			if _, ok := tt.Find("Bot ID"); ok {
				t.Errorf("off state still renders Bot ID row")
			}
			if _, ok := tt.Find("Bot Secret"); ok {
				t.Errorf("off state still renders Secret row")
			}
			if tt.HasText("wc-secret-xyz") {
				t.Errorf("off state leaks secret value text")
			}
			if _, ok := tt.Find(tc.selectModel); ok {
				t.Errorf("off state renders model dropdown trigger %q", tc.selectModel)
			}
			if _, ok := tt.Find(tc.owner); ok {
				t.Errorf("off state renders ownerId row %q", tc.owner)
			}
			if _, ok := tt.Find(tc.allowlistOnly); ok {
				t.Errorf("off state renders allowlistOnly switch %q", tc.allowlistOnly)
			}
			if _, ok := tt.Find(tc.allowedUsers); ok {
				t.Errorf("off state renders allowed user list %q", tc.allowedUsers)
			}
			if _, ok := tt.Find(tc.mention); ok {
				t.Errorf("off state renders mentionOnly switch %q", tc.mention)
			}
			if _, ok := tt.Find(tc.accessTitle); ok {
				t.Errorf("off state renders access group %q", tc.accessTitle)
			}
			if _, ok := tt.Find(tc.testChat); ok {
				t.Errorf("off state renders test-send chat row %q", tc.testChat)
			}
			if _, ok := tt.Find(tc.send); ok {
				t.Errorf("off state renders test-send Send button %q", tc.send)
			}
			if tt.HasText("所有会话都用默认项目") || tt.HasText("Every chat uses the default project") || tt.HasText("添加会话") || tt.HasText("Add chat") {
				t.Errorf("off state renders chat workspace bindings controls")
			}

			if okShow {
				wasExt := a.palExternal()
				wecomUnifyClickSwitch(t, tt, tc.showInList)
				pumpWecomParity(tt, ch, 4*time.Second, func() bool {
					return a.palExternal() == !wasExt && pmLocalBool("alma-show-external-threads") == !wasExt
				})
				if a.palExternal() != !wasExt || pmLocalBool("alma-show-external-threads") != !wasExt {
					t.Errorf("chShowInList switch on WeCom tab did not toggle persisted external chats flag (was=%v, now=%v)", wasExt, a.palExternal())
				}
			}
		})
	}
}

func TestWeComUnifyConnectedStatusInBotCard(t *testing.T) {
	for _, tc := range []struct {
		lang, botName, connText, showInList, selectPh, statusCard string
	}{
		{"en", "WeCom bot", "Connected", "Show channel chats in the chat list", "Select a model…", "Connection Status"},
		{"zh", "企业微信机器人", "已连接", "在会话列表中显示渠道对话", "选择模型…", "连接状态"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			f := newWecomUnifyFake(tc.lang, true, "connected", "")
			_, tt, ch := mountWecomUnify(t, f, 980, 2600, 1)
			pumpWecomParity(tt, ch, 5*time.Second, func() bool { return tt.HasText(tc.connText) })

			botR, okBot := wecomUnifyLeftmost(tt, tc.botName)
			swR, okSw := wecomUnifySwitchRect(tt, tc.botName)
			connR, okConn := wecomUnifyLeftmost(tt, tc.connText)
			showR, okShow := wecomUnifyLeftmost(tt, tc.showInList)
			if !okBot || !okSw {
				t.Errorf("bot card title or switch %q missing (bot=%v switch=%v)", tc.botName, okBot, okSw)
			}
			if !okConn {
				t.Errorf("localized connected status text %q not rendered while on+connected", tc.connText)
			}
			if !okShow {
				t.Errorf("show-in-list row %q missing inside bot group", tc.showInList)
			}
			if okBot && okConn && connR.Y <= botR.Y {
				t.Errorf("status text Y %.2f must sit below bot title Y %.2f", connR.Y, botR.Y)
			}
			if okConn && okSw && connR.Y >= swR.Y+swR.H {
				t.Errorf("status text Y %.2f must sit above switch bottom %.2f", connR.Y, swR.Y+swR.H)
			}
			if okConn && okShow && connR.Y+connR.H > showR.Y+1 {
				t.Errorf("status text bottom %.2f must sit above show-in-list row Y %.2f inside top bot group", connR.Y+connR.H, showR.Y)
			}
			if okBot && okConn {
				dx := connR.X - botR.X
				if math.Abs(float64(dx)) > 40 {
					t.Errorf("status text X %.2f must align under bot title X %.2f (icon/dot gutter, got dx=%.2f)", connR.X, botR.X, dx)
				}
			}

			if _, ok := tt.Find(tc.statusCard); ok {
				t.Errorf("standalone status card %q still rendered", tc.statusCard)
			}
			if _, ok := tt.Find("Connection Status"); ok {
				t.Errorf("Connection Status card still rendered")
			}
			if _, ok := tt.Find("连接状态"); ok {
				t.Errorf("连接状态 card still rendered")
			}
			mR, okM := wecomUnifyWidest(tt, tc.selectPh)
			if !okM {
				t.Errorf("model dropdown trigger %q missing in on state", tc.selectPh)
			} else if okShow && mR.Y >= showR.Y {
				t.Errorf("model dropdown row Y %.2f must sit above show-in-list Y %.2f in top bot card", mR.Y, showR.Y)
			}
			if _, ok := tt.Find("Default Model"); ok {
				t.Errorf("bespoke Default Model text-input row still rendered instead of shared Model dropdown row")
			}
			if tt.HasText(i18n.T("settings.channelEffort.default", "Default effort")) {
				t.Errorf("reasoning effort select rendered for WeCom which does not support reasoningEffort")
			}
		})
	}
}

func TestWeComUnifyDisconnectedReconnectLeftOfSwitchAndErrors(t *testing.T) {
	for _, tc := range []struct {
		lang, botName, reconnectLbl, disconnText, connText, showInList string
	}{
		{"en", "WeCom bot", "Reconnect", "Disconnected", "Connected", "Show channel chats in the chat list"},
		{"zh", "企业微信机器人", "重连", "未连接", "已连接", "在会话列表中显示渠道对话"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			const lastErr = "kicked by peer instance"
			f := newWecomUnifyFake(tc.lang, true, "disconnected", lastErr)
			f.setReconnectFail(true)
			a, tt, ch := mountWecomUnify(t, f, 980, 2600, 1)
			pumpWecomParity(tt, ch, 4*time.Second, func() bool { return tt.HasText(lastErr) })

			botR, okBot := wecomUnifyLeftmost(tt, tc.botName)
			swR, okSw := wecomUnifySwitchRect(tt, tc.botName)
			rcR, okRc := wecomUnifyLeftmost(tt, tc.reconnectLbl)
			showR, okShow := wecomUnifyLeftmost(tt, tc.showInList)
			disR, okDis := wecomUnifyLeftmost(tt, tc.disconnText)

			if !okSw {
				t.Errorf("top bot card switch labeled %q missing", tc.botName)
			}
			if !okRc {
				t.Errorf("Reconnect control %q missing when on+disconnected", tc.reconnectLbl)
			}
			if !okDis {
				t.Errorf("disconnected status text %q missing under bot title", tc.disconnText)
			}
			if okRc && okSw {
				rcCX, swCX := rcR.X+rcR.W/2, swR.X+swR.W/2
				if rcCX >= swCX {
					t.Errorf("Reconnect center X %.2f must be left of enable switch center X %.2f", rcCX, swCX)
				}
				if math.Abs(float64(rcR.Y-swR.Y)) >= 50 {
					t.Errorf("Reconnect Y %.2f must sit in top bot card row near switch Y %.2f", rcR.Y, swR.Y)
				}
			}
			if okRc && okBot && okShow && !(rcR.Y < showR.Y && rcR.Y > botR.Y-40) {
				t.Errorf("Reconnect button Y %.2f not inside top bot group (bot title Y %.2f, show-in-list Y %.2f)", rcR.Y, botR.Y, showR.Y)
			}
			if okBot && okDis && disR.Y <= botR.Y {
				t.Errorf("disconnected status text Y %.2f must sit below bot title Y %.2f", disR.Y, botR.Y)
			}
			if _, ok := tt.Find("Connection Status"); ok {
				t.Errorf("Connection Status card still rendered")
			}
			if _, ok := tt.Find("连接状态"); ok {
				t.Errorf("连接状态 card still rendered")
			}
			if !tt.HasText(lastErr) {
				t.Errorf("status LastError %q not surfaced in UI", lastErr)
			}

			if okRc {
				pumpWecomParity(tt, ch, 2*time.Second, func() bool {
					return !pageState[chState](&a.sw, "channels").wc.reconnecting
				})
				tt.ClickAt(rcR.X+rcR.W/2, rcR.Y+rcR.H/2)
				pumpWecomParity(tt, ch, 5*time.Second, func() bool {
					st := pageState[chState](&a.sw, "channels")
					return f.reconnectCount() >= 1 && !st.wc.reconnecting && tt.HasText("WeCom reconnect denied by fake")
				})
				if f.reconnectCount() != 1 {
					t.Errorf("POST /api/wecom/reconnect called %d times, want 1", f.reconnectCount())
				}
				if !tt.HasText("WeCom reconnect denied by fake") {
					t.Errorf("failed reconnect error not surfaced in UI; texts=%v", tt.Texts())
				}
				if pageState[chState](&a.sw, "channels").wc.reconnecting {
					t.Errorf("wc.reconnecting still true after failed reconnect")
				}

				f.setReconnectFail(false)
				pumpWecomParity(tt, ch, 2*time.Second, func() bool {
					return !pageState[chState](&a.sw, "channels").wc.reconnecting
				})
				rcR2, okRc2 := wecomUnifyLeftmost(tt, tc.reconnectLbl)
				if !okRc2 {
					t.Fatalf("Reconnect button %q missing for second click after failed attempt", tc.reconnectLbl)
				}
				tt.ClickAt(rcR2.X+rcR2.W/2, rcR2.Y+rcR2.H/2)
				pumpWecomParity(tt, ch, 5*time.Second, func() bool {
					st := pageState[chState](&a.sw, "channels")
					return f.reconnectCount() >= 2 && !st.wc.reconnecting && tt.HasText(tc.connText) && !tt.HasText("WeCom reconnect denied by fake")
				})
				if f.reconnectCount() != 2 {
					t.Errorf("second reconnect POST count = %d, want 2", f.reconnectCount())
				}
				if !tt.HasText(tc.connText) || tt.HasText("WeCom reconnect denied by fake") {
					t.Errorf("successful reconnect did not restore localized Connected status and clear stale error; texts=%v", tt.Texts())
				}
			}
		})
	}
}

func TestWeComUnifyModelComboDropdownPersistsDefaultModel(t *testing.T) {
	f := newWecomUnifyFake("en", true, "connected", "")
	a, tt, ch := mountWecomUnify(t, f, 980, 2600, 1)

	pumpWecomParity(tt, ch, 5*time.Second, func() bool {
		return len(pageState[chState](&a.sw, "channels").models) >= 2
	})
	if _, ok := tt.Find("Default Model"); ok {
		t.Errorf("WeCom model setting is still a bespoke Default Model text input row, want shared Model dropdown row")
	}
	selectPh := i18n.T("settings.channels.selectModel", "Select a model…")
	trigR, okTrig := wecomUnifyWidest(tt, selectPh)
	if !okTrig {
		t.Fatalf("shared model dropdown trigger %q not found; texts=%v", selectPh, tt.Texts())
	}
	tt.ClickAt(trigR.X+trigR.W/2, trigR.Y+trigR.H/2)
	pumpWecomParity(tt, ch, 4*time.Second, func() bool {
		return pageState[chState](&a.sw, "channels").pick("wecom").open && tt.HasText("WC Alpha Model") && tt.HasText("WC Beta Model")
	})
	pkOpen := pageState[chState](&a.sw, "channels").pick("wecom").open
	if !pkOpen || !tt.HasText("WC Alpha Model") || !tt.HasText("WC Beta Model") {
		t.Fatalf("clicking model trigger did not open model options list (open=%v); texts=%v", pkOpen, tt.Texts())
	}

	optR, okOpt := wecomUnifyWidest(tt, "WC Beta Model")
	if !okOpt {
		t.Fatalf("model option WC Beta Model not found in open dropdown; texts=%v", tt.Texts())
	}
	tt.ClickAt(optR.X+optR.W/2, optR.Y+optR.H/2)
	pumpWecomParity(tt, ch, 6*time.Second, func() bool {
		return f.hasWecomPut("defaultModel", "wcprov:beta")
	})
	if !f.hasWecomPut("defaultModel", "wcprov:beta") {
		t.Errorf("selecting model did not PUT wecom.defaultModel=wcprov:beta to /api/settings")
	}
	if got := a.sw.str("wecom.defaultModel"); got != "wcprov:beta" {
		t.Errorf("local wecom.defaultModel = %q, want wcprov:beta", got)
	}
	pumpWecomParity(tt, ch, 2*time.Second, func() bool {
		return !pageState[chState](&a.sw, "channels").pick("wecom").open
	})
	if pageState[chState](&a.sw, "channels").pick("wecom").open {
		t.Errorf("model dropdown popover still open after choosing option")
	}
}

func TestWeComUnifyCredentialsAccessAndTestSendPersist(t *testing.T) {
	f := newWecomUnifyFake("en", true, "connected", "")
	a, tt, ch := mountWecomUnify(t, f, 980, 3600, 1)

	if _, ok := tt.Find("Allowed User IDs"); !ok {
		t.Errorf("Allowed User IDs list missing while allowlistOnly=true")
	}
	wecomUnifyClickSwitch(t, tt, "Allowlist Only")
	pumpWecomParity(tt, ch, 6*time.Second, func() bool {
		return !a.sw.on("wecom.allowlistOnly") && f.hasWecomPut("allowlistOnly", false)
	})
	wecomUnifyFrames(tt, ch, 3)
	if !f.hasWecomPut("allowlistOnly", false) {
		t.Errorf("toggling allowlistOnly off did not PUT wecom.allowlistOnly=false")
	}
	if _, ok := tt.Find("Allowed User IDs"); ok {
		t.Errorf("Allowed User IDs list shown even though allowlistOnly is false")
	}
	if _, ok := tt.Find("Allowed Chat IDs"); ok {
		t.Errorf("Allowed Chat IDs list shown even though allowlistOnly is false")
	}

	wecomUnifyClickSwitch(t, tt, "Allowlist Only")
	pumpWecomParity(tt, ch, 6*time.Second, func() bool {
		return a.sw.on("wecom.allowlistOnly") && f.hasWecomPut("allowlistOnly", true)
	})
	if !f.hasWecomPut("allowlistOnly", true) {
		t.Errorf("toggling allowlistOnly back on did not PUT wecom.allowlistOnly=true")
	}

	wecomUnifyFill(t, tt, ch, "Bot ID", "wc-bot-999", func() string { return a.sw.str("wecom.botId") }, func() bool { return f.hasWecomPut("botId", "wc-bot-999") })
	if !f.hasWecomPut("botId", "wc-bot-999") {
		t.Errorf("editing Bot ID did not PUT wecom.botId=wc-bot-999 to /api/settings")
	}

	wecomUnifyFill(t, tt, ch, "Bot Secret", "wc-secret-999", func() string { return a.sw.str("wecom.secret") }, func() bool { return f.hasWecomPut("secret", "wc-secret-999") })
	if !f.hasWecomPut("secret", "wc-secret-999") {
		t.Errorf("editing Bot Secret did not PUT wecom.secret=wc-secret-999 to /api/settings")
	}
	if tt.HasText("wc-secret-999") {
		t.Errorf("secret field leaked unmasked new secret text while eye is off")
	}

	wecomUnifyFill(t, tt, ch, "Owner User ID", "owner-888", func() string { return a.sw.str("wecom.ownerId") }, func() bool { return f.hasWecomPut("ownerId", "owner-888") })
	if !f.hasWecomPut("ownerId", "owner-888") {
		t.Errorf("editing Owner User ID did not PUT wecom.ownerId=owner-888")
	}

	wecomUnifyAddToList(t, tt, ch, "Allowed User IDs", "u-added-77", func() bool {
		return f.listPutHasAll("allowedUserIds", "u1001", "u-added-77")
	})
	if !f.listPutHasAll("allowedUserIds", "u1001", "u-added-77") {
		t.Errorf("adding allowed user did not PUT wecom.allowedUserIds containing both existing and new id")
	}

	wecomUnifyAddToList(t, tt, ch, "Allowed Chat IDs", "g-added-88", func() bool {
		return f.listPutHasAll("allowedChatIds", "g2002", "g-added-88")
	})
	if !f.listPutHasAll("allowedChatIds", "g2002", "g-added-88") {
		t.Errorf("adding allowed chat did not PUT wecom.allowedChatIds containing both existing and new id")
	}

	wecomUnifyAddToList(t, tt, ch, "Groups answered without @", "nm-chat-9", func() bool {
		return f.listPutHasAll("noMentionChatIds", "nm-chat-9")
	})
	if !f.listPutHasAll("noMentionChatIds", "nm-chat-9") {
		t.Errorf("adding no-mention chat did not PUT wecom.noMentionChatIds containing nm-chat-9")
	}

	wecomUnifyClickSwitch(t, tt, "Mention Only")
	pumpWecomParity(tt, ch, 6*time.Second, func() bool {
		return f.hasWecomPut("mentionOnly", false)
	})
	if !f.hasWecomPut("mentionOnly", false) {
		t.Errorf("toggling Mention Only did not PUT wecom.mentionOnly=false")
	}

	wecomUnifyFill(t, tt, ch, "Target Chat ID", "chat-target-42", func() string { return pageState[chState](&a.sw, "channels").wc.testChat }, func() bool {
		return pageState[chState](&a.sw, "channels").wc.testChat == "chat-target-42"
	})
	wecomUnifyFill(t, tt, ch, "Message Text", "custom ping 123", func() string { return pageState[chState](&a.sw, "channels").wc.testText }, func() bool {
		return pageState[chState](&a.sw, "channels").wc.testText == "custom ping 123"
	})
	sendR, okSend := wecomUnifyWidest(tt, "Send")
	if !okSend {
		t.Fatalf("Send button not found when on")
	}
	tt.ClickAt(sendR.X+sendR.W/2, sendR.Y+sendR.H/2)
	pumpWecomParity(tt, ch, 5*time.Second, func() bool {
		n, _, _ := f.lastSend()
		return n >= 1
	})
	n, path, body := f.lastSend()
	if n != 1 || path != "/api/wecom/chats/chat-target-42/send" {
		t.Errorf("test send HTTP calls n=%d path=%q, want 1 call to /api/wecom/chats/chat-target-42/send", n, path)
	}
	var bodyMap map[string]any
	_ = json.Unmarshal([]byte(body), &bodyMap)
	if bodyMap["text"] != "custom ping 123" {
		t.Errorf("test send JSON body = %s, want text=custom ping 123", body)
	}
	pumpWecomParity(tt, ch, 4*time.Second, func() bool { return tt.HasText("Test message sent") })
	if !tt.HasText("Test message sent") {
		t.Errorf("test send success feedback missing in compact test-send group")
	}

	f.setFailTestSend(true)
	sendR2, okSend2 := wecomUnifyWidest(tt, "Send")
	if !okSend2 {
		t.Fatalf("Send button not found for failing test send")
	}
	tt.ClickAt(sendR2.X+sendR2.W/2, sendR2.Y+sendR2.H/2)
	pumpWecomParity(tt, ch, 5*time.Second, func() bool {
		return tt.HasText("WeCom bot not connected")
	})
	if !tt.HasText("WeCom bot not connected") {
		t.Errorf("test send 400 error feedback missing from UI")
	}
}

func TestWeComUnifyShots(t *testing.T) {
	dir := os.Getenv("ALMA_WECOM_UNIFY_SHOTS")
	if dir == "" {
		t.Skip("set ALMA_WECOM_UNIFY_SHOTS to write WeCom UI screenshots")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		file      string
		lang      string
		enabled   bool
		state     string
		lastErr   string
		h         int
		wantText  string
		absentKey string
	}{
		{"wecom-on-connected-zh.png", "zh", true, "connected", "", 1720, "已连接", "连接状态"},
		{"wecom-on-disconnected-error-zh.png", "zh", true, "disconnected", "机器人被其他实例顶替，自动重连已停止，可点击重连接管。", 1720, "重连", "连接状态"},
		{"wecom-off-zh.png", "zh", false, "disabled", "", 640, "企业微信机器人", "Bot Secret"},
		{"wecom-on-connected-en.png", "en", true, "connected", "", 1720, "Connected", "Connection Status"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			f := newWecomUnifyFake(tc.lang, tc.enabled, tc.state, tc.lastErr)
			if tc.enabled {
				wc := f.store["wecom"].(map[string]any)
				wc["defaultModel"] = "wcprov:alpha"
				wc["allowedUserIds"] = []any{"u1001", "u1002"}
			}
			a, tt, ch := mountWecomUnify(t, f, 980, tc.h, 2)
			if tc.enabled {
				pumpWecomParity(tt, ch, 5*time.Second, func() bool {
					return len(pageState[chState](&a.sw, "channels").models) >= 2
				})
			}
			wecomUnifyFrames(tt, ch, 30)
			if !tt.HasText(tc.wantText) {
				t.Fatalf("shot %s missing expected text %q", tc.file, tc.wantText)
			}
			if _, ok := tt.Find(tc.absentKey); ok {
				t.Fatalf("shot %s unexpectedly shows %q", tc.file, tc.absentKey)
			}
			out := filepath.Join(dir, tc.file)
			file, err := os.Create(out)
			if err != nil {
				t.Fatal(err)
			}
			err = png.Encode(file, tt.Image())
			cerr := file.Close()
			if err != nil {
				t.Fatal(err)
			}
			if cerr != nil {
				t.Fatal(cerr)
			}
		})
	}
}
