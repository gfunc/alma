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

	sStack(c, sgCardGap, func() {
		chCard(c.Key("wc-bot"), p, sgStackY, func() {
			sLabel(c, p, q("botTitle", "WeCom AI Bot"))
			on := s.on("wecom.enabled")
			if chSwitchRow(c, p, q("enableBot", "Enable WeCom Bot"), q("enableBotDesc", "Connect Go's native WeCom bot over its long connection. Disabled by default and never dials while off."), on, nil) {
				chUpdate(s, "wecom", "enabled", !on)
			}

			ui.Column(c).Children(func() {
				sLabel(c, p, q("botId", "Bot ID")).Margin(0, 0, sgListItemPad, 0)
				v := s.str("wecom.botId")
				if chMonoInput(c.Key("wc-botid"), p, &v, "Bot ID from WeCom admin console").Changed() {
					chUpdate(s, "wecom", "botId", v)
				}
			})
			ui.Column(c).Children(func() {
				sLabel(c, p, q("secret", "Bot Secret")).Margin(0, 0, sgListItemPad, 0)
				ui.Row(c).Gap(sgIconX).AlignItems(ui.Start).Children(func() {
					v := s.str("wecom.secret")
					in := chMonoInput(c.Key("wc-secret"), p, &v, "")
					if !st.showToken["wecom"] {
						in.Password()
					}
					if in.Changed() {
						chUpdate(s, "wecom", "secret", v)
					}
					if chEyeButton(c, p, st.showToken["wecom"]) {
						st.showToken["wecom"] = !st.showToken["wecom"]
					}
				})
			})
			ui.Column(c).Children(func() {
				sLabel(c, p, q("defaultModel", "Default Model")).Margin(0, 0, sgListItemPad, 0)
				sDesc(c, p, q("defaultModelDesc", "Optional model override for WeCom turns. Empty uses settings chat default model."), 0)
				v := s.str("wecom.defaultModel")
				if chMonoInput(c.Key("wc-model"), p, &v, "provider:model (empty = chat default)").Changed() {
					chUpdate(s, "wecom", "defaultModel", v)
				}
			})
			ui.Column(c).Children(func() {
				sLabel(c, p, q("ownerId", "Owner User ID")).Margin(0, 0, sgListItemPad, 0)
				sDesc(c, p, q("ownerIdDesc", "Exact WeCom userid that gets owner rights. Product default is empty."), 0)
				v := s.str("wecom.ownerId")
				if chMonoInput(c.Key("wc-ownerid"), p, &v, "WeCom userid (e.g. your own userid)").Changed() {
					chUpdate(s, "wecom", "ownerId", v)
				}
			})

			wl := s.on("wecom.allowlistOnly")
			if chSwitchRow(c, p, q("allowlistOnly", "Allowlist Only"), wecomAllowlistHelp(), wl, nil) {
				chUpdate(s, "wecom", "allowlistOnly", !wl)
			}
			a.chIDList(c, p, st, "wecom", "allowedUserIds", nil, q("allowedUserIds", "Allowed User IDs"), "", q("allowedUserPh", "WeCom userid to allow"), nil)
			a.chIDList(c, p, st, "wecom", "allowedChatIds", nil, q("allowedChatIds", "Allowed Chat IDs"), "", q("allowedChatPh", "WeCom group chatid to allow"), nil)

			mo := s.on("wecom.mentionOnly")
			if chSwitchRow(c, p, q("mentionOnly", "Mention Only (mentionOnly)"), wecomMentionHelp(), mo, nil) {
				chUpdate(s, "wecom", "mentionOnly", !mo)
			}
		})

		chCard(c.Key("wc-status"), p, sgStackY, func() {
			sLabel(c, p, q("statusTitle", "Connection Status"))
			stateStr := "unknown"
			if wc.status != nil && wc.status.State != "" {
				stateStr = wc.status.State
			}
			ui.Row(c).Gap(sgIconX).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, stateStr).FontSize(textSm).FontWeight(500).LineHeight(lhSm).TextColor(p.Foreground)
				showReconnect := wc.status != nil && wc.status.State != "connected"
				if showReconnect {
					label := q("reconnect", "Reconnect")
					if wc.reconnecting {
						label = q("reconnecting", "Reconnecting...")
					}
					if chSmallButton(c.Key("wc-reconnect"), p, label, false, wc.reconnecting).Clicked() {
						a.chWecomReconnect(wc)
					}
				}
			})
			if wc.status != nil && wc.status.LastError != "" {
				ui.Text(c, wc.status.LastError).FontSize(textXs).LineHeight(lhXs).TextColor(p.Destructive)
			}
			if wc.actionErr != "" {
				ui.Text(c, wc.actionErr).FontSize(textXs).LineHeight(lhXs).TextColor(p.Destructive)
			}
			sDesc(c, p, q("reconnectHint", "A replaced bot stops auto-reconnecting so two instances do not kick each other. Use Reconnect to take over manually."), 0)
		})

		chCard(c.Key("wc-testsend"), p, sgStackY, func() {
			sLabel(c, p, q("testCardTitle", "Send a Test Message"))
			sDesc(c, p, q("testCardDesc", "Sends a proactive text to a raw WeCom userid or group chatid through the connected bot."), 0)
			ui.Column(c).Children(func() {
				sLabel(c, p, q("testChatLabel", "Target Chat ID")).Margin(0, 0, sgListItemPad, 0)
				v := wc.testChat
				_ = chMonoInput(c.Key("wc-test-chat"), p, &v, "WeCom userid or chatid")
				wc.testChat = v
			})
			ui.Column(c).Children(func() {
				sLabel(c, p, q("testTextLabel", "Message Text")).Margin(0, 0, sgListItemPad, 0)
				v := wc.testText
				_ = chMonoInput(c.Key("wc-test-text"), p, &v, "Message text")
				wc.testText = v
			})
			if chSmallButton(c.Key("wc-test-send"), p, q("testSendBtn", "Test Send"), false, wc.sending).Clicked() {
				a.chWecomTestSend(wc)
			}
			if wc.testMsg != "" {
				col := p.Destructive
				if wc.testOK {
					col = chGreen
				}
				ui.Text(c, wc.testMsg).FontSize(textXs).LineHeight(lhXs).TextColor(col)
			}
		})
	})
}
