package app

import (
	"net/http"
	"testing"

	"github.com/yetone/alma/desktop-native/internal/i18n"
)

// The "By chat ID…" form offers WeCom among the apps a bot's chat can be
// in, named as the Channels tab names it.
func TestBotsChatByIDOffersWeCom(t *testing.T) {
	sh := newSettingsHarnessWith(t, "bots", 2400, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/bots":
			w.Write([]byte(`{"bots":[{"id":"mira","slug":"mira","name":"Mira","enabled":true,"dmThreadId":"dm_mira","channels":[]}],"proposals":[]}`))
			return true
		case "/api/groups/targets":
			w.Write([]byte(`{"targets":[],"memberships":[],"bindings":[]}`))
			return true
		}
		return false
	})
	sh.a.botsRefresh()
	sh.frames(40)

	if got := botPlatformLabel("wecom"); got != "WeCom" {
		t.Fatalf("WeCom's name = %q, want WeCom", got)
	}
	sh.click(t, "Add a chat")
	sh.frames(2)
	if err := sh.tt.ChooseMenuItem("By chat ID…"); err != nil {
		t.Fatal(err)
	}
	sh.frames(4)
	if !sh.tt.HasText("Chat ID") {
		t.Fatalf("manual entry did not open: %q", sh.tt.Texts())
	}
	sh.click(t, "Telegram")
	sh.frames(4)
	if !sh.tt.HasText("WeCom") {
		t.Fatalf("the app picker lacks WeCom: %q", sh.tt.Texts())
	}

	i18n.SetLanguage("zh-CN")
	sh.frames(4)
	if got := botPlatformLabel("wecom"); got != "企业微信" {
		t.Fatalf("WeCom's zh name = %q, want 企业微信", got)
	}
	if !sh.tt.HasText("企业微信") {
		sh.click(t, "Telegram")
		sh.frames(4)
	}
	if !sh.tt.HasText("企业微信") {
		t.Fatalf("the zh app picker lacks 企业微信: %q", sh.tt.Texts())
	}
}
