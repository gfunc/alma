package app

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestU5WecomProductDefaultsSafeAndRoundtripLists(t *testing.T) {
	for _, k := range []string{"enabled", "botId", "secret", "defaultModel", "allowlistOnly", "allowedUserIds", "allowedChatIds", "ownerId", "mentionOnly"} {
		if _, ok := chDefaults["wecom"][k]; !ok {
			t.Errorf("chDefaults[wecom] missing key %q", k)
		}
	}
	if chDefaults["wecom"]["enabled"] != false || chDefaults["wecom"]["ownerId"] != "" {
		t.Errorf("product wecom defaults must have enabled=false and ownerId empty, got %v", chDefaults["wecom"])
	}
	wlIDs, ok := chDefaults["wecom"]["allowedUserIds"].([]any)
	if !ok || len(wlIDs) != 0 {
		t.Errorf("product default allowedUserIds must be empty array, got %#v", chDefaults["wecom"]["allowedUserIds"])
	}
	if chDefaults["wecom"]["allowlistOnly"] != true || chDefaults["wecom"]["mentionOnly"] != true {
		t.Errorf("product default allowlistOnly and mentionOnly must be true")
	}
	for k, want := range map[string]any{
		"wecom.enabled": false, "wecom.allowlistOnly": true, "wecom.mentionOnly": true, "wecom.ownerId": "",
	} {
		if settingsDefaults[k] != want {
			t.Errorf("settingsDefaults[%q] = %v, want %v", k, settingsDefaults[k], want)
		}
	}
	if !strings.Contains(settingsSearchKeywords["channels"], "wecom") {
		t.Error("channels settings search keywords should include wecom")
	}
}

func TestU5WecomSecretMaskedByDefaultAndRevealToggleAndCommaListNormalize(t *testing.T) {
	f := &u5WecomFakeState{state: "connected"}
	a, ch := newUnloadedSettingsApp(t, "channels", f.handler)
	tt := ui.NewTester(a.SettingsView, 1100, 3600)
	u5OpenWecomTab(t, a, tt, ch)

	pumpSettingsFrames(t, tt, ch, 3*time.Second, func() bool { return a.sw.str("wecom.secret") == "u5-secret-value" })
	if tt.HasText("u5-secret-value") {
		t.Errorf("secret value must be masked (not shown as plain text) by default")
	}
	// Eye toggle reveals via showToken and turns masked input off when toggled.
	st := pageState[chState](&a.sw, "channels")
	if st.showToken["wecom"] {
		t.Fatal("secret visibility must start false")
	}
	if _, ok := tt.Find("Toggle token"); !ok {
		t.Fatal("secret show/hide eye button missing")
	}
	clickLastLabelRect(tt, "Toggle token")
	tt.Frame()
	if !st.showToken["wecom"] {
		t.Error("clicking eye toggle did not reveal secret state")
	}
	clickLastLabelRect(tt, "Toggle token")
	tt.Frame()
	if st.showToken["wecom"] {
		t.Error("second eye click did not re-mask secret")
	}

	// chUpdate normalizes allowedUserIds and allowedChatIds to string arrays.
	a.sw.set("wecom", map[string]any{
		"enabled": false, "botId": "b", "secret": "s", "allowlistOnly": true, "mentionOnly": true,
		"allowedUserIds": []any{"A205820"}, "allowedChatIds": []any{"wr1"}, "ownerId": "A205820",
	})
	chUpdate(&a.sw, "wecom", "mentionOnly", false)
	sec, ok := a.sw.get("wecom").(map[string]any)
	if !ok {
		t.Fatal("wecom section not map after chUpdate")
	}
	arr, ok := sec["allowedUserIds"].([]any)
	if !ok || len(arr) != 1 || arr[0] != "A205820" {
		t.Errorf("allowedUserIds after chUpdate = %#v, want []any{A205820}", sec["allowedUserIds"])
	}
}
