package turns

import "testing"

// A WeCom turn is a channel turn like a Feishu one: on a desktop thread
// it follows by /continue, or a bot's DM thread, it is answered in the
// chat by its source alone (isChannelTurn, channelMapped, the reply
// notification's channel check).
func TestReviewWeComIsAChannelSource(t *testing.T) {
	for _, src := range []string{"feishu", "lark", "telegram", "telegram-group", "discord", "weixin", "dingtalk", "raft", "wecom"} {
		if !isChannelSource(src) {
			t.Errorf("isChannelSource(%q) = false, want true", src)
		}
	}
	for _, src := range []string{"", "chat", "cron", "heartbeat", "background-resume", "Wecom", "wecom-group"} {
		if isChannelSource(src) {
			t.Errorf("isChannelSource(%q) = true, want false", src)
		}
	}
}
