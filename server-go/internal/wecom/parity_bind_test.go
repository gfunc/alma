package wecom

import (
	"context"
	"sync"
	"testing"

	"github.com/yetone/alma/server-go/internal/chanbind"
)

// A WeCom chat bound to a bot is talking to that bot: its messages continue
// the bot's DM thread with the bot's model, as an attached mapping, and the
// chat never gets a thread of its own. An unbound chat is asked about by the
// platform's name and goes its own way (chanbind parity with Feishu/Telegram).
func TestBoundChatTalksToBot(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	r := newRigWith(t, rootJSON(wecomJSON(map[string]any{"allowlistOnly": false})), func(c *Config) {
		c.BoundChannel = func(_ context.Context, p, chat string) (chanbind.Binding, bool) {
			mu.Lock()
			asked = append(asked, p+"/"+chat)
			mu.Unlock()
			if p != Platform || chat != testOwner {
				return chanbind.Binding{}, false
			}
			return chanbind.Binding{BotID: "bot_mira", BotName: "Mira", ThreadID: "dm_mira", Model: "bot-model"}, true
		}
	})
	if _, err := r.db.Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES ('dm_mira', 'Mira', 'c', 'u')`); err != nil {
		t.Fatal(err)
	}
	r.start(t)

	r.g.Push(t, dm(testOwner, "m1", "hello Mira"))
	d := r.gen(t)
	if d["threadId"] != "dm_mira" {
		t.Fatalf("bound message went to thread %v, want the bot's DM thread", d["threadId"])
	}
	if d["model"] != "bot-model" || d["botId"] != "bot_mira" {
		t.Fatalf("bound turn model %v bot %v, want the bot's model and id", d["model"], d["botId"])
	}
	r.complete(t, "dm_mira", "a1", "hi")

	r.g.Push(t, dm(testOwner, "m2", "again"))
	if d := r.gen(t); d["threadId"] != "dm_mira" {
		t.Fatalf("second message went to thread %v, want the same DM thread", d["threadId"])
	}
	r.complete(t, "dm_mira", "a2", "again")

	r.g.Push(t, dm("U_OTHER", "m3", "not bound"))
	d = r.gen(t)
	if d["threadId"] == "" || d["threadId"] == "dm_mira" || d["model"] != testModel || d["botId"] != nil {
		t.Fatalf("unbound chat: thread %v model %v bot %v, want a thread of its own on the channel's model", d["threadId"], d["model"], d["botId"])
	}

	var thread string
	var attached int
	err := r.db.QueryRow(`SELECT thread_id, COALESCE(attached, 0) FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND external_user_id = ? AND is_active = 1`,
		Platform, testOwner, testOwner).Scan(&thread, &attached)
	if err != nil || thread != "dm_mira" || attached != 1 {
		t.Fatalf("bound chat's mapping = (%s, attached %d, %v), want (dm_mira, attached 1)", thread, attached, err)
	}
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM chat_threads WHERE id != 'dm_mira'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d threads beside the bot's (%v), want exactly the stranger's", n, err)
	}
	mu.Lock()
	got := append([]string(nil), asked...)
	mu.Unlock()
	if len(got) < 3 || got[0] != Platform+"/"+testOwner || got[2] != Platform+"/U_OTHER" {
		t.Fatalf("binding asked for %v, want each chat by the wecom platform", got)
	}
}

// A bound chat whose bot follows the default model runs on the channel's.
func TestBoundChatWithoutABotModelUsesTheChannelModel(t *testing.T) {
	r := newRigWith(t, rootJSON(wecomJSON(nil)), func(c *Config) {
		c.BoundChannel = func(_ context.Context, p, chat string) (chanbind.Binding, bool) {
			if p == Platform && chat == testOwner {
				return chanbind.Binding{BotID: "bot_mira", BotName: "Mira", ThreadID: "dm_mira"}, true
			}
			return chanbind.Binding{}, false
		}
	})
	if _, err := r.db.Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES ('dm_mira', 'Mira', 'c', 'u')`); err != nil {
		t.Fatal(err)
	}
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "hello"))
	if d := r.gen(t); d["model"] != testModel {
		t.Fatalf("model %v, want the channel default %q", d["model"], testModel)
	}
}
