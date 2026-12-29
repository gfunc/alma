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

func wecomMentionHelp() string {
	if i18n.Language() == "zh" {
		return `“仅响应 @ 提及”(mentionOnly) 依赖企业微信智能机器人长连接的默认投递模式：群内消息默认仅在被 @ 时推送给机器人。在该模式下，群内的文本/图文混排消息按 @ 提及处理；若回调显式带有机器人提及标记，包内会再次校验机器人是否被提及。仅有引用内容而无可识别文本、且无法确认 @ 证据的群消息会被保守忽略。请勿将该开关理解为‘网关全量推送群消息时仍能过滤未 @ 消息’，除非网关确实提供可靠的提及字段。`
	}
	return i18n.T("settings.wecom.mentionOnlyHelp", "Mention-only (mentionOnly) relies on WeCom AI Bot's standard group @-delivery over the long connection (group messages are delivered to the bot when mentioned). Text and mixed group messages in that mode are treated as mentions; explicit mention fields, when present in a callback, are also verified. Quote-only group frames without @ evidence are conservatively ignored. It is not a filter for unmentioned messages if the gateway is switched to full-group delivery without reliable mention metadata.")
}

func wecomAllowlistHelp() string {
	if i18n.Language() == "zh" {
		return "开启仅白名单（allowlistOnly）且用户白名单为空时，所有发送者都会被拒绝，直到你添加企微 userid。ownerId 与 userid 精确匹配，决定发送者是否为机器人主人。"
	}
	return i18n.T("settings.wecom.allowlistOnlyHelp", "With Allowlist Only enabled and an empty user allowlist, all senders are rejected until you add user IDs. WeCom owner identity comes from Owner User ID matching the sender userid, never from USER.md.")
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
		wc.testText = "Hello from Alma"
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
		if sSwitchRow(c.Key("wc-enabled"), p, q("enableBot", "Enable WeCom Bot"), q("enableBotDesc", "Connect Go's native WeCom bot over its long connection. Disabled by default and never dials while off."), on, false) {
			chUpdate(s, "wecom", "enabled", !on)
		}
		sRow(c.Key("wc-botid"), p, q("botId", "Bot ID"), "", func() {
			v := s.str("wecom.botId")
			if chField(c.Key("id"), p, &v, "Bot ID from WeCom admin console").Label(q("botId", "Bot ID")).Changed() {
				chUpdate(s, "wecom", "botId", v)
			}
		})
		sRowOf(c.Key("wc-secret-row"), p, sRowSpec{title: q("secret", "Bot Secret"), control: func() {
			v := s.str("wecom.secret")
			shown := st.showToken["wecom"]
			in := ux23Mask(chField(c.Key("tok"), p, &v, "Bot Secret"), shown).Label(q("secret", "Bot Secret"))
			if in.Changed() {
				chUpdate(s, "wecom", "secret", v)
			}
			icon := siProvEye
			if shown {
				icon = siProvEyeOff
			}
			if provIconBtn(c.Key("wc-reveal"), p, icon, 13, "Toggle token", "", true, false, swControlH, swControlH).Clicked() {
				st.showToken["wecom"] = !shown
			}
		}})
		sRow(c.Key("wc-model"), p, q("defaultModel", "Default Model"), q("defaultModelDesc", "Optional model override for WeCom turns. Empty uses settings chat default model."), func() {
			v := s.str("wecom.defaultModel")
			if chField(c.Key("model"), p, &v, "provider:model (empty = chat default)").Label(q("defaultModel", "Default Model")).Changed() {
				chUpdate(s, "wecom", "defaultModel", v)
			}
		})
		sRow(c.Key("wc-ownerid"), p, q("ownerId", "Owner User ID"), q("ownerIdDesc", "Exact WeCom userid that gets owner rights. Product default is empty."), func() {
			v := s.str("wecom.ownerId")
			if chField(c.Key("owner"), p, &v, "WeCom userid (e.g. your own userid)").Label(q("ownerId", "Owner User ID")).Changed() {
				chUpdate(s, "wecom", "ownerId", v)
			}
		})
		wl := s.on("wecom.allowlistOnly")
		if sSwitchRow(c.Key("wc-allowlist"), p, q("allowlistOnly", "Allowlist Only"), wecomAllowlistHelp(), wl, false) {
			chUpdate(s, "wecom", "allowlistOnly", !wl)
		}
		a.chIDList(c, p, st, "wecom", "allowedUserIds", q("allowedUserIds", "Allowed User IDs"), "", q("allowedUserPh", "WeCom userid to allow"), nil)
		a.chIDList(c, p, st, "wecom", "allowedChatIds", q("allowedChatIds", "Allowed Chat IDs"), "", q("allowedChatPh", "WeCom group chatid to allow"), nil)
		mo := s.on("wecom.mentionOnly")
		if sSwitchRow(c.Key("wc-mention"), p, q("mentionOnly", "Mention Only (mentionOnly)"), wecomMentionHelp(), mo, false) {
			chUpdate(s, "wecom", "mentionOnly", !mo)
		}
	})

	sGroup(c.Key("wc-status"), p, q("statusTitle", "Connection Status"), func() {
		stateStr := "unknown"
		if wc.status != nil && wc.status.State != "" {
			stateStr = wc.status.State
		}
		sRow(c.Key("wc-state"), p, stateStr, "", func() {
			showReconnect := wc.status != nil && wc.status.State != "connected"
			if showReconnect {
				label := q("reconnect", "Reconnect")
				if wc.reconnecting {
					label = q("reconnecting", "Reconnecting...")
				}
				if sButton(c.Key("wc-reconnect"), p, btnOutlineSm, label, wc.reconnecting).Clicked() {
					a.chWecomReconnect(wc)
				}
			}
		})
		if wc.status != nil && wc.status.LastError != "" {
			sHint(c, p, wc.status.LastError, 0)
		}
		if wc.actionErr != "" {
			sHint(c, p, wc.actionErr, 0)
		}
		sHint(c, p, q("reconnectHint", "A replaced bot stops auto-reconnecting so two instances do not kick each other. Use Reconnect to take over manually."), 0)
	})

	sGroup(c.Key("wc-testsend"), p, q("testCardTitle", "Send a Test Message"), func() {
		sHint(c, p, q("testCardDesc", "Sends a proactive text to a raw WeCom userid or group chatid through the connected bot."), 0)
		sRow(c.Key("wc-test-chat-row"), p, q("testChatLabel", "Target Chat ID"), "", func() {
			v := wc.testChat
			chField(c.Key("tc"), p, &v, "WeCom userid or chatid").Label(q("testChatLabel", "Target Chat ID"))
			wc.testChat = v
		})
		sRow(c.Key("wc-test-text-row"), p, q("testTextLabel", "Message Text"), "", func() {
			v := wc.testText
			chField(c.Key("tt"), p, &v, "Message text").Label(q("testTextLabel", "Message Text"))
			wc.testText = v
		})
		sRow(c.Key("wc-test-btn-row"), p, q("testSendBtn", "Test Send"), "", func() {
			if sButton(c.Key("wc-test-send"), p, btnOutlineSm, q("testSendBtn", "Test Send"), wc.sending).Clicked() {
				a.chWecomTestSend(wc)
			}
		})
		if wc.testMsg != "" {
			col := p.Destructive
			if wc.testOK {
				col = p.Primary
			}
			ui.Text(c, wc.testMsg).FontSize(textXs).LineHeight(lhXs).TextColor(col)
		}
	})
}
