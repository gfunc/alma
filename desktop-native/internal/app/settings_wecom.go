package app

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/api"
	"github.com/yetone/alma/desktop-native/internal/i18n"
	"github.com/yetone/alma/desktop-native/internal/theme"
)

type chWecomState struct {
	status       *api.WecomStatus
	poll         chPoll
	reconnecting bool
	actionErr    string
	sending      bool
	testOK       bool
	testMsg      string
	testChat     string
	testText     string
	initTest     bool
}

var wecomStateLabels = map[string]struct{ key, fallback string }{
	"connected":    {"stateConnected", "Connected"},
	"connecting":   {"stateConnecting", "Connecting…"},
	"reconnecting": {"stateConnecting", "Connecting…"},
	"disconnected": {"stateDisconnected", "Disconnected"},
	"disabled":     {"stateDisabled", "Disabled"},
	"stopped":      {"stateDisabled", "Disabled"},
	"unknown":      {"stateUnknown", "Unknown"},
}

func (a *App) chWecomFetch(wc *chWecomState) {
	client := a.client
	if client == nil || wc.poll.busy {
		return
	}
	wc.poll.busy = true
	go func() {
		r, err := client.WecomStatusGet(a.ctx)
		a.update(func() {
			wc.poll.busy, wc.poll.at = false, time.Now()
			if err == nil && r != nil {
				wc.status = r
			}
		})
	}()
}

func (a *App) chWecomReconnect(wc *chWecomState) {
	client := a.client
	if client == nil || wc.reconnecting {
		return
	}
	wc.reconnecting = true
	wc.actionErr = ""
	go func() {
		rerr := client.WecomReconnect(a.ctx)
		r, serr := client.WecomStatusGet(a.ctx)
		a.update(func() {
			wc.reconnecting = false
			wc.poll.busy, wc.poll.at = false, time.Now()
			if r != nil {
				wc.status = r
			}
			switch {
			case rerr != nil:
				wc.actionErr = rerr.Error()
			case serr != nil:
				wc.actionErr = serr.Error()
			default:
				wc.actionErr = ""
			}
		})
	}()
}

func (a *App) chWecomTestSend(wc *chWecomState) {
	client := a.client
	if client == nil {
		return
	}
	chat := strings.TrimSpace(wc.testChat)
	text := wc.testText
	wc.sending = true
	wc.testMsg = ""
	go func() {
		err := client.WecomChatSend(a.ctx, chat, text)
		a.update(func() {
			wc.sending = false
			if err != nil {
				wc.testOK = false
				wc.testMsg = err.Error()
			} else {
				wc.testOK = true
				wc.testMsg = i18n.T("settings.wecom.testSendOK", "Test message sent")
			}
		})
	}()
}

func chWecomConn(wc *chWecomState) chConn {
	q := func(key, fallback string) string { return i18n.T("settings.wecom."+key, fallback) }
	alert := wc.actionErr
	if alert == "" && wc.status != nil {
		alert = wc.status.LastError
	}
	if wc.reconnecting || wc.status == nil {
		return chConn{dot: g5Amber500, text: q("stateConnecting", "Connecting…"), alert: alert}
	}
	stateStr := wc.status.State
	if stateStr == "" {
		stateStr = "unknown"
	}
	text := stateStr
	if entry, ok := wecomStateLabels[stateStr]; ok {
		text = q(entry.key, entry.fallback)
	}
	dot := chRed
	switch stateStr {
	case "connected":
		dot = g5Green500
	case "connecting", "reconnecting":
		dot = g5Amber500
	}
	return chConn{dot: dot, text: text, alert: alert}
}

func (a *App) chWecom(c *ui.Context, p *theme.Palette, st *chState) {
	s := &a.sw
	wc := &st.wc
	q := func(key, fallback string) string {
		return i18n.T("settings.wecom."+key, fallback)
	}
	if !wc.initTest && s.local != nil {
		wc.testChat = s.str("wecom.ownerId")
		wc.testText = q("testDefaultText", "Hello from Alma")
		wc.initTest = true
	}
	on := s.on("wecom.enabled")
	if on && a.client != nil && wc.poll.due(c, 3*time.Second) {
		a.chWecomFetch(wc)
	}
	if !on {
		wc.status, wc.poll.at = nil, time.Time{}
	}

	name := q("brand", "WeCom")
	bot := chBot{icon: siChBot, name: chBotName(name), desc: chBotDesc(name), on: on}
	if on {
		bot.state = chWecomConn(wc)
		if wc.status == nil || wc.status.State != "connected" || wc.reconnecting {
			bot.extra = func() {
				label := q("reconnect", "Reconnect")
				if wc.reconnecting {
					label = q("reconnecting", "Reconnecting...")
				}
				if sButton(c.Key("wc-reconnect"), p, btnOutlineSm, label, wc.reconnecting).Clicked() {
					a.chWecomReconnect(wc)
				}
			}
		}
	}

	sGroup(c.Key("wc-bot"), p, "", func() {
		if chBotRow(c, p, bot) {
			chUpdate(s, "wecom", "enabled", !on)
		}
		if on {
			sRow(c.Key("wc-botid"), p, q("botId", "Bot ID"), "", func() {
				v := s.str("wecom.botId")
				if chField(c.Key("id"), p, &v, q("botIdPh", "Bot ID from WeCom admin console")).Label(q("botId", "Bot ID")).Changed() {
					chUpdate(s, "wecom", "botId", v)
				}
			})
			a.chSecretRow(c, p, st, "wecom", "secret", q("secretPh", "Bot Secret"), sRowSpec{title: q("secret", "Bot Secret")}, nil)
			mSpec := sRowSpec{title: i18n.T("settings.channels.model", "Model"), control: func() {
				a.chModelCombo(c, p, st, "wecom", i18n.T("settings.channels.selectModel", "Select a model…"),
					i18n.T("chat.searchModels", "Search models…"), i18n.T("chat.noModelFound", "No model found."))
			}}
			if s.str("wecom.defaultModel") != "" {
				mSpec.reset = func() { chUpdate(s, "wecom", "defaultModel", "") }
			}
			sRowOf(c.Key("wc-model"), p, mSpec)
		}
		a.chShowInList(c, p)
	})
	if !on {
		return
	}

	chAccess(c, p, func() {
		wl := s.on("wecom.allowlistOnly")
		if sSwitchRow(c.Key("wc-allowlist"), p, q("allowlistOnly", "Allowlist Only"), q("allowlistOnlyHelp", "With Allowlist Only enabled and an empty user allowlist, all senders are rejected until you add user IDs. Owner rights come from Owner User ID matching the sender userid."), wl, false) {
			chUpdate(s, "wecom", "allowlistOnly", !wl)
		}
		if wl {
			a.chIDList(c, p, st, "wecom", "allowedUserIds", q("allowedUserIds", "Allowed User IDs"), "", q("allowedUserPh", "WeCom userid to allow"), nil)
			a.chIDList(c, p, st, "wecom", "allowedChatIds", q("allowedChatIds", "Allowed Chat IDs"), "", q("allowedChatPh", "WeCom group chatid to allow"), nil)
		}
		sRow(c.Key("wc-ownerid"), p, q("ownerId", "Owner User ID"), q("ownerIdDesc", "Exact WeCom userid that gets owner rights. Product default is empty."), func() {
			v := s.str("wecom.ownerId")
			if chField(c.Key("owner"), p, &v, q("ownerIdPh", "WeCom userid (e.g. your own userid)")).Label(q("ownerId", "Owner User ID")).Changed() {
				chUpdate(s, "wecom", "ownerId", v)
			}
		})
		mo := s.on("wecom.mentionOnly")
		if sSwitchRow(c.Key("wc-mention"), p, q("mentionOnly", "Mention Only"), q("mentionOnlyHelp", "In default group @-delivery, messages arrive when the bot is mentioned, and quote-only frames without @ evidence are ignored. Under full-group push without mention metadata, unmentioned messages cannot be filtered reliably."), mo, false) {
			chUpdate(s, "wecom", "mentionOnly", !mo)
		}
		a.chIDList(c, p, st, "wecom", "noMentionChatIds", q("noMentionChats", "Groups answered without @"),
			q("noMentionChatsHint", "When Mention Only is on, every message in these groups gets a reply without @. Requires WeCom to deliver non-mentioned messages (default group push delivers @ mentions only)."),
			q("noMentionChatPh", "Group chat ID to answer without @"), nil)
	})

	a.chBindings(c.Key("wc-bind"), p, st, "wecom", q("bindingChatLabel", "Chat ID"), q("bindingChatPh", "WeCom userid or group chat ID"))

	sGroup(c.Key("wc-testsend"), p, q("testCardTitle", "Send a Test Message"), func() {
		sRow(c.Key("wc-test-chat-row"), p, q("testChatLabel", "Target Chat ID"), "", func() {
			v := wc.testChat
			chField(c.Key("tc"), p, &v, q("testChatPh", "WeCom userid or chatid")).Label(q("testChatLabel", "Target Chat ID"))
			wc.testChat = v
		})
		sRow(c.Key("wc-test-text-row"), p, q("testTextLabel", "Message Text"), "", func() {
			v := wc.testText
			chField(c.Key("tt"), p, &v, q("testTextPh", "Message text")).Label(q("testTextLabel", "Message Text"))
			wc.testText = v
		})
		sRowOf(c.Key("wc-test-btn-row"), p, sRowSpec{title: q("testSendRowTitle", "Test message"), desc: q("testCardDesc", "Sends a proactive text to a WeCom user ID or group chat ID through the connected bot."), control: func() {
			if sButton(c.Key("wc-test-send"), p, btnOutlineSm, q("testSendBtn", "Send"), wc.sending).Clicked() {
				a.chWecomTestSend(wc)
			}
		}})
		if wc.testMsg != "" {
			col := p.Destructive
			if wc.testOK {
				col = p.Primary
			}
			sBlock(c.Key("wc-test-msg"), p, func() {
				ui.Text(c, wc.testMsg).FontSize(textXs).LineHeight(lhXs).TextColor(col)
			})
		}
	})
}
