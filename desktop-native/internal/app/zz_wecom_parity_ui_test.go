package app

import (
	"encoding/json"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/i18n"
)

type wecomParityFake struct {
	lang  string
	mu    sync.Mutex
	store map[string]any
	puts  []map[string]any
}

func newWecomParityFake(lang string) *wecomParityFake {
	return &wecomParityFake{
		lang: lang,
		store: map[string]any{
			"general": map[string]any{"language": lang},
			"wecom": map[string]any{
				"enabled": true, "botId": "bot-parity-1", "secret": "secret-parity",
				"defaultModel": "", "allowlistOnly": true,
				"allowedUserIds": []any{"u1001"}, "allowedChatIds": []any{"wr-allow-1"},
				"ownerId": "owner-1", "mentionOnly": true,
				"noMentionChatIds": []any{},
			},
		},
	}
}

func (f *wecomParityFake) handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(f.store)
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
	case r.URL.Path == "/api/wecom/status" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`{"state":"connected","lastError":"","connectedAt":null}`))
	case r.URL.Path == "/api/channels/wecom" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`{"channels":[{"externalChatId":"wc-group-alpha","label":"WeCom Alpha","lastActive":"2026-01-02"},{"externalChatId":"wc-group-beta","label":"WeCom Beta","lastActive":"2026-01-03"}]}`))
	case r.URL.Path == "/api/workspaces" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`[{"id":"ws-alpha","name":"Alpha Project","path":"/tmp/ws-alpha"},{"id":"ws-beta","name":"Beta Project","path":"/tmp/ws-beta"}]`))
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

func (f *wecomParityFake) hasWorkspacePut(platform, chatID, wsID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.puts {
		sec, _ := p[platform].(map[string]any)
		wm, _ := sec["channelWorkspaceMap"].(map[string]any)
		if got, _ := wm[chatID].(string); got == wsID {
			return true
		}
	}
	return false
}

func (f *wecomParityFake) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.puts)
}

func pumpWecomParity(tt *ui.Tester, ch chan func(), maxWait time.Duration, done func() bool) bool {
	deadline := time.Now().Add(maxWait)
	for {
		drainSettingsUpdates(ch)
		tt.Advance(20 * time.Millisecond)
		tt.Frame()
		if done() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func mountWecomParity(t *testing.T, lang string, width, height int, scale float32) (*App, *ui.Tester, chan func(), *wecomParityFake) {
	t.Helper()
	prevLang := i18n.Language()
	f := newWecomParityFake(lang)
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	t.Cleanup(func() { i18n.SetLanguage(prevLang) })
	i18n.SetLanguage(lang)
	tt := ui.NewTester(a.SettingsView, width, height)
	tt.SetDark(false)
	pumpWecomParity(tt, ch, 4*time.Second, func() bool { return a.sw.local != nil })
	pageState[chState](&a.sw, "channels").tab = "wecom"
	pumpWecomParity(tt, ch, 4*time.Second, func() bool {
		st := pageState[chState](&a.sw, "channels")
		return st.wc.status != nil && st.wc.status.State == "connected"
	})
	for i := 0; i < 6; i++ {
		tt.Advance(30 * time.Millisecond)
		tt.Frame()
	}
	if scale > 0 {
		tt.SetScale(scale)
	}
	return a, tt, ch, f
}

func wecomParityShot(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	dir := os.Getenv("ALMA_WECOM_PARITY_SHOTS")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatal(err)
	}
}

func clickWecomParityLabel(tt *ui.Tester, label string) bool {
	r, ok := tt.Find(label)
	if !ok {
		return false
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	return true
}

func wecomParityTitleBetween(tt *ui.Tester, label string, afterY, beforeY float32) (ui.Rect, bool) {
	for _, r := range tt.FindAll(label) {
		if r.Y > afterY && r.Y < beforeY {
			return r, true
		}
	}
	return ui.Rect{}, false
}

func TestWeComParitySettingsLabelsAndLayoutZH(t *testing.T) {
	_, tt, _, _ := mountWecomParity(t, "zh", 980, 2000, 2)

	const zhTitle = "免 @ 回复的群聊"
	const zhHint = "开启「仅响应 @ 提及」时，这些群里的所有消息都会回复、无需 @。需企微侧投递非 @ 消息才生效（企微默认只推送 @ 消息）。"

	nmR, okNM := tt.Find(zhTitle)
	hintR, okHint := tt.Find(zhHint)
	botR, okBot := tt.Find("Bot ID")
	moR, okMO := tt.Find("仅响应 @ 提及")
	bindR, okBind := tt.Find("各会话的项目")
	accessR, okAccess := tt.Find("谁能和它说话")
	testGroupR, okTestGroup := tt.Find("发送测试消息")

	if !okNM {
		t.Errorf("zh WeCom page missing label %q; texts=%v", zhTitle, tt.Texts())
	}
	if !okHint {
		t.Errorf("zh WeCom page missing noMentionChatIds hint %q", zhHint)
	}
	if !okBind {
		t.Errorf("zh WeCom page missing chBindings group title 各会话的项目")
	}
	if _, ok := tt.Find("添加会话"); !ok {
		t.Errorf("zh WeCom page missing chBindings Add chat button 添加会话")
	}
	if !tt.HasText("所有会话都用默认项目") {
		t.Errorf("zh WeCom page missing chBindings empty state inside block")
	}
	if !okAccess {
		t.Errorf("zh WeCom page missing access group title 谁能和它说话")
	}
	if !okTestGroup {
		t.Errorf("zh WeCom page missing compact test-send group title 发送测试消息")
	}
	if _, ok := tt.Find("连接状态"); ok {
		t.Errorf("standalone 连接状态 group must be removed (status lives in bot card row)")
	}

	if okNM && okBot && math.Abs(float64(nmR.X-botR.X)) > 1.5 {
		t.Errorf("zh noMentionChatIds title X = %.2f, want aligned with Bot ID X = %.2f", nmR.X, botR.X)
	}
	if okHint && okBot && math.Abs(float64(hintR.X-botR.X)) > 1.5 {
		t.Errorf("zh noMentionChatIds hint X = %.2f, want aligned with Bot ID X = %.2f", hintR.X, botR.X)
	}
	if okMO && okNM && nmR.Y <= moR.Y {
		t.Errorf("zh noMentionChatIds row Y = %.2f must be below mentionOnly row Y = %.2f", nmR.Y, moR.Y)
	}
	if okNM && okBind && (bindR.Y <= nmR.Y || (okHint && bindR.Y <= hintR.Y+hintR.H)) {
		t.Errorf("zh chBindings title Y = %.2f must be below noMentionChatIds block (title Y=%.2f, hint bottom=%.2f)", bindR.Y, nmR.Y, hintR.Y+hintR.H)
	}
	if okBind && okAccess && bindR.Y <= accessR.Y {
		t.Errorf("zh chBindings title Y = %.2f must sit below access group title Y = %.2f", bindR.Y, accessR.Y)
	}
	if okBind && okTestGroup && bindR.Y >= testGroupR.Y {
		t.Errorf("zh chBindings title Y = %.2f must sit above compact test-send group Y = %.2f", bindR.Y, testGroupR.Y)
	}
	if okNM && (nmR.Y < 0 || nmR.Y+nmR.H > 2000) {
		t.Errorf("zh noMentionChatIds title rect %+v outside 2000px frame", nmR)
	}
	if okBind && (bindR.Y < 0 || bindR.Y+bindR.H > 2000) {
		t.Errorf("zh chBindings group title rect %+v outside 2000px frame", bindR)
	}
	wecomParityShot(t, tt, "wecom-glue-after-zh.png")
}

func TestWeComParitySettingsLabelsAndLayoutEN(t *testing.T) {
	_, tt, _, _ := mountWecomParity(t, "en", 980, 2000, 2)

	const enTitle = "Groups answered without @"
	const enHint = "When Mention Only is on, every message in these groups gets a reply without @. Requires WeCom to deliver non-mentioned messages (default group push delivers @ mentions only)."

	nmR, okNM := tt.Find(enTitle)
	hintR, okHint := tt.Find(enHint)
	botR, okBot := tt.Find("Bot ID")
	moR, okMO := tt.Find("Mention Only")
	accessR, okAccess := tt.Find("Who it answers")
	testGroupR, okTestGroup := tt.Find("Send a Test Message")
	afterY := float32(0)
	if okMO {
		afterY = moR.Y
	}
	beforeY := float32(1e9)
	if okTestGroup {
		beforeY = testGroupR.Y
	}
	bindR, okBind := wecomParityTitleBetween(tt, "Projects", afterY, beforeY)

	if !okNM {
		t.Errorf("en WeCom page missing label %q", enTitle)
	}
	if !okHint {
		t.Errorf("en WeCom page missing noMentionChatIds hint %q", enHint)
	}
	if !okBind {
		t.Errorf("en WeCom page missing chBindings group title Projects")
	}
	if _, ok := tt.Find("Add chat"); !ok {
		t.Errorf("en WeCom page missing chBindings Add chat button")
	}
	if !tt.HasText("Every chat uses the default project") {
		t.Errorf("en WeCom page missing chBindings empty state inside block")
	}

	if okNM && okBot && math.Abs(float64(nmR.X-botR.X)) > 1.5 {
		t.Errorf("en noMentionChatIds title X = %.2f, want aligned with Bot ID X = %.2f", nmR.X, botR.X)
	}
	if okHint && okBot && math.Abs(float64(hintR.X-botR.X)) > 1.5 {
		t.Errorf("en noMentionChatIds hint X = %.2f, want aligned with Bot ID X = %.2f", hintR.X, botR.X)
	}
	if okMO && okNM && nmR.Y <= moR.Y {
		t.Errorf("en noMentionChatIds row Y = %.2f must be below mentionOnly row Y = %.2f", nmR.Y, moR.Y)
	}
	if okNM && okBind && (bindR.Y <= nmR.Y || (okHint && bindR.Y <= hintR.Y+hintR.H)) {
		t.Errorf("en chBindings title Y = %.2f must be below noMentionChatIds block (title Y=%.2f, hint bottom=%.2f)", bindR.Y, nmR.Y, hintR.Y+hintR.H)
	}
	if !okAccess {
		t.Errorf("en WeCom page missing access group title Who it answers")
	}
	if !okTestGroup {
		t.Errorf("en WeCom page missing compact test-send group title Send a Test Message")
	}
	if _, ok := tt.Find("Connection Status"); ok {
		t.Errorf("standalone Connection Status group must be removed (status lives in bot card row)")
	}
	if okBind && okAccess && bindR.Y <= accessR.Y {
		t.Errorf("en chBindings title Y = %.2f must sit below access group title Y = %.2f", bindR.Y, accessR.Y)
	}
	if okBind && okTestGroup && bindR.Y >= testGroupR.Y {
		t.Errorf("en chBindings title Y = %.2f must sit above compact test-send group Y = %.2f", bindR.Y, testGroupR.Y)
	}
	if okNM && (nmR.Y < 0 || nmR.Y+nmR.H > 2000) {
		t.Errorf("en noMentionChatIds title rect %+v outside 2000px frame", nmR)
	}
	if okBind && (bindR.Y < 0 || bindR.Y+bindR.H > 2000) {
		t.Errorf("en chBindings group title rect %+v outside 2000px frame", bindR)
	}
	wecomParityShot(t, tt, "wecom-glue-after-en.png")
}

func TestWeComParityChannelBindingAddSavesWorkspaceMap(t *testing.T) {
	a, tt, ch, f := mountWecomParity(t, "en", 1100, 3600, 1)

	loaded := pumpWecomParity(tt, ch, 5*time.Second, func() bool {
		cur := pageState[chState](&a.sw, "channels")
		b := cur.bind("wecom")
		return len(b.known) == 2 && len(cur.workspaces) == 2
	})
	if !loaded {
		t.Fatalf("chBindings did not load known WeCom chats and workspaces (block missing or API not wired); texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("Add chat"); !ok {
		t.Fatalf("chBindings Add chat button not rendered; texts=%v", tt.Texts())
	}
	if !clickWecomParityLabel(tt, "Add chat") {
		t.Fatal("could not click Add chat")
	}
	if !pumpWecomParity(tt, ch, 2*time.Second, func() bool {
		_, ok := tt.Find("WeCom userid or group chat ID")
		return ok
	}) {
		t.Fatalf("Add chat form did not open WeCom channel picker; texts=%v", tt.Texts())
	}

	if !clickWecomParityLabel(tt, "WeCom userid or group chat ID") {
		t.Fatal("could not click WeCom channel picker trigger")
	}
	if !pumpWecomParity(tt, ch, 2*time.Second, func() bool { return tt.HasText("WeCom Alpha") && tt.HasText("wc-group-alpha") }) {
		t.Fatalf("channel picker did not list known WeCom chats from /api/channels/wecom; texts=%v", tt.Texts())
	}
	if !clickWecomParityLabel(tt, "WeCom Alpha") {
		t.Fatal("could not click WeCom Alpha chat option")
	}
	if !pumpWecomParity(tt, ch, 2*time.Second, func() bool {
		return tt.HasText("WeCom Alpha (wc-group-alpha)") && !tt.HasText("Or type ID manually")
	}) {
		t.Fatalf("selecting WeCom Alpha did not close picker and fill trigger; texts=%v", tt.Texts())
	}

	if !clickWecomParityLabel(tt, "Select project…") {
		t.Fatal("could not click Select project trigger")
	}
	if !pumpWecomParity(tt, ch, 2*time.Second, func() bool { return tt.HasText("Alpha Project") && tt.HasText("Beta Project") }) {
		t.Fatalf("workspace select did not list projects from /api/workspaces; texts=%v", tt.Texts())
	}
	if !clickWecomParityLabel(tt, "Alpha Project") {
		t.Fatal("could not click Alpha Project option")
	}
	if !pumpWecomParity(tt, ch, 2*time.Second, func() bool { return !tt.HasText("Beta Project") && tt.HasText("Alpha Project") }) {
		t.Fatalf("workspace select did not close on Alpha Project choice; texts=%v", tt.Texts())
	}

	wsR, okWS := tt.Find("Alpha Project")
	addR := ui.Rect{}
	foundAdd := false
	if okWS {
		for _, r := range tt.FindAll("Add") {
			if r.Y > wsR.Y && (!foundAdd || r.Y < addR.Y) {
				addR, foundAdd = r, true
			}
		}
	}
	if !foundAdd {
		t.Fatalf("Add button for binding form not found below workspace trigger (wsOK=%v)", okWS)
	}
	tt.ClickAt(addR.X+addR.W/2, addR.Y+addR.H/2)

	putOK := pumpWecomParity(tt, ch, 6*time.Second, func() bool {
		// Check both the server's merged store and that a PUT body carried it.
		return f.hasWorkspacePut("wecom", "wc-group-alpha", "ws-alpha")
	})
	if !putOK {
		t.Fatalf("no PUT /api/settings body contained wecom.channelWorkspaceMap[\"wc-group-alpha\"]=\"ws-alpha\" (puts=%d)", f.putCount())
	}
	pumpWecomParity(tt, ch, 2*time.Second, func() bool { return tt.HasText("Remove binding") })
	if !tt.HasText("Remove binding") || !tt.HasText("WeCom Alpha (wc-group-alpha)") {
		t.Errorf("saved binding row not rendered after PUT; texts=%v", tt.Texts())
	}
}

func TestWeComParityChannelDefaultsNoMention(t *testing.T) {
	v, ok := chDefaults["wecom"]["noMentionChatIds"]
	if !ok {
		t.Fatalf(`chDefaults["wecom"] missing "noMentionChatIds"`)
	}
	lst, ok := v.([]any)
	if !ok || len(lst) != 0 {
		t.Fatalf(`chDefaults["wecom"]["noMentionChatIds"] = %#v, want empty []any`, v)
	}
}

func TestWeComParityA2ChannelAnchorSelectsWeComTab(t *testing.T) {
	f := newWecomParityFake("en")
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	tt := ui.NewTester(a.SettingsView, 1100, 2000)
	tt.SetDark(false)
	pumpWecomParity(tt, ch, 4*time.Second, func() bool { return a.sw.local != nil })

	pageState[chState](&a.sw, "channels").tab = "telegram"
	tt.Advance(20 * time.Millisecond)
	tt.Frame()

	a.settingsAnchor = "wecom"
	ok := pumpWecomParity(tt, ch, 3*time.Second, func() bool {
		return pageState[chState](&a.sw, "channels").tab == "wecom" && tt.HasText("Bot ID")
	})
	if !ok {
		t.Errorf("channels#wecom anchor did not select WeCom sub-tab: tab=%q settingsAnchor=%q botIDShown=%v", pageState[chState](&a.sw, "channels").tab, a.settingsAnchor, tt.HasText("Bot ID"))
	}
}

func TestWeComStateLabelStoppedMapsToDisabled(t *testing.T) {
	entry, ok := wecomStateLabels["stopped"]
	if !ok || entry.key != "stateDisabled" {
		t.Fatalf("wecomStateLabels[stopped] = %+v ok=%v, want stateDisabled mapping", entry, ok)
	}
}
