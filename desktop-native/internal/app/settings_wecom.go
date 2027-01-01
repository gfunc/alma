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

const wecomFieldW = 280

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
	if a.client != nil && wc.poll.due(c, 3*time.Second) {
		a.chWecomFetch(wc)
	}
	if st.showToken == nil {
		st.showToken = map[string]bool{}
	}

	on := s.on("wecom.enabled")
	sGroup(c.Key("wc-bot"), p, q("botTitle", "WeCom AI Bot"), func() {
		if sSwitchRow(c.Key("wc-enabled"), p, q("enableBot", "Enable WeCom Bot"), q("enableBotDesc", "Connect a WeCom AI bot over its long connection. Disabled by default and never dials while off."), on, false) {
			chUpdate(s, "wecom", "enabled", !on)
		}
		sRow(c.Key("wc-botid"), p, q("botId", "Bot ID"), "", func() {
			v := s.str("wecom.botId")
			if chField(c.Key("id"), p, &v, q("botIdPh", "Bot ID from WeCom admin console")).Width(wecomFieldW).Label(q("botId", "Bot ID")).Changed() {
				chUpdate(s, "wecom", "botId", v)
			}
		})
		sRowOf(c.Key("wc-secret-row"), p, sRowSpec{title: q("secret", "Bot Secret"), control: func() {
			v := s.str("wecom.secret")
			shown := st.showToken["wecom"]
			in := ux23Mask(chField(c.Key("tok"), p, &v, q("secretPh", "Bot Secret")).Width(wecomFieldW), shown).Label(q("secret", "Bot Secret"))
			if in.Changed() {
				chUpdate(s, "wecom", "secret", v)
			}
			ux23Reveal(c, p, &shown, swControlH)
			st.showToken["wecom"] = shown
		}})
		sRow(c.Key("wc-model"), p, q("defaultModel", "Default Model"), q("defaultModelDesc", "Optional model override for WeCom turns. Empty uses the chat default."), func() {
			v := s.str("wecom.defaultModel")
			if chField(c.Key("model"), p, &v, q("modelPh", "provider:model")).Width(wecomFieldW).Label(q("defaultModel", "Default Model")).Changed() {
				chUpdate(s, "wecom", "defaultModel", v)
			}
		})
		sRow(c.Key("wc-ownerid"), p, q("ownerId", "Owner User ID"), q("ownerIdDesc", "Exact WeCom userid that gets owner rights. Product default is empty."), func() {
			v := s.str("wecom.ownerId")
			if chField(c.Key("owner"), p, &v, q("ownerIdPh", "WeCom userid (e.g. your own userid)")).Width(wecomFieldW).Label(q("ownerId", "Owner User ID")).Changed() {
				chUpdate(s, "wecom", "ownerId", v)
			}
		})
		wl := s.on("wecom.allowlistOnly")
		if sSwitchRow(c.Key("wc-allowlist"), p, q("allowlistOnly", "Allowlist Only"), q("allowlistOnlyHelp", "With Allowlist Only enabled and an empty user allowlist, all senders are rejected until you add user IDs. Owner rights come from Owner User ID matching the sender userid."), wl, false) {
			chUpdate(s, "wecom", "allowlistOnly", !wl)
		}
		a.chIDList(c, p, st, "wecom", "allowedUserIds", q("allowedUserIds", "Allowed User IDs"), "", q("allowedUserPh", "WeCom userid to allow"), nil)
		a.chIDList(c, p, st, "wecom", "allowedChatIds", q("allowedChatIds", "Allowed Chat IDs"), "", q("allowedChatPh", "WeCom group chatid to allow"), nil)
		mo := s.on("wecom.mentionOnly")
		if sSwitchRow(c.Key("wc-mention"), p, q("mentionOnly", "Mention Only"), q("mentionOnlyHelp", "In default group @-delivery, messages arrive when the bot is mentioned, and quote-only frames without @ evidence are ignored. Under full-group push without mention metadata, unmentioned messages cannot be filtered reliably."), mo, false) {
			chUpdate(s, "wecom", "mentionOnly", !mo)
		}
		a.chIDList(c, p, st, "wecom", "noMentionChatIds", q("noMentionChats", "Groups answered without @"),
			q("noMentionChatsHint", "When Mention Only is on, every message in these groups gets a reply without @. Requires WeCom to deliver non-mentioned messages (default group push delivers @ mentions only)."),
			q("noMentionChatPh", "Group chat ID to answer without @"), nil)
	})

	a.chBindings(c.Key("wc-bind"), p, st, "wecom", q("bindingChatLabel", "Chat ID"), q("bindingChatPh", "WeCom userid or group chat ID"))

	sGroup(c.Key("wc-status"), p, q("statusTitle", "Connection Status"), func() {
		stateStr := "unknown"
		if wc.status != nil && wc.status.State != "" {
			stateStr = wc.status.State
		}
		stateLabel := stateStr
		if entry, ok := wecomStateLabels[stateStr]; ok {
			stateLabel = q(entry.key, entry.fallback)
		}
		sRowOf(c.Key("wc-state"), p, sRowSpec{
			title: q("statusLabel", "Status"),
			desc:  q("reconnectHint", "A replaced bot stops auto-reconnecting so instances do not kick each other. Reconnect to take over."),
			control: func() {
				sValue(c, p, stateLabel)
				if wc.status != nil && wc.status.State != "connected" {
					label := q("reconnect", "Reconnect")
					if wc.reconnecting {
						label = q("reconnecting", "Reconnecting...")
					}
					if sButton(c.Key("wc-reconnect"), p, btnOutlineSm, label, wc.reconnecting).Clicked() {
						a.chWecomReconnect(wc)
					}
				}
			},
		})
		if wc.status != nil && wc.status.LastError != "" {
			sBlock(c.Key("wc-last-error"), p, func() { memErrorBox(c, p, wc.status.LastError) })
		}
		if wc.actionErr != "" {
			sBlock(c.Key("wc-action-error"), p, func() { memErrorBox(c, p, wc.actionErr) })
		}
	})

	sGroup(c.Key("wc-testsend"), p, q("testCardTitle", "Send a Test Message"), func() {
		sRow(c.Key("wc-test-chat-row"), p, q("testChatLabel", "Target Chat ID"), "", func() {
			v := wc.testChat
			chField(c.Key("tc"), p, &v, q("testChatPh", "WeCom userid or chatid")).Width(wecomFieldW).Label(q("testChatLabel", "Target Chat ID"))
			wc.testChat = v
		})
		sRow(c.Key("wc-test-text-row"), p, q("testTextLabel", "Message Text"), "", func() {
			v := wc.testText
			chField(c.Key("tt"), p, &v, q("testTextPh", "Message text")).Width(wecomFieldW).Label(q("testTextLabel", "Message Text"))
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
