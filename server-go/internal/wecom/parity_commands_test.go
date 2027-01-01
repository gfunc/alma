package wecom

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/chanbind"
)

// markdownReplies is what the bot answered as messages (the stream bubbles
// are not among them), in order.
func (r *rig) markdownReplies() []string {
	var out []string
	for _, f := range r.g.Frames(cmdRespond) {
		if f.Body()["msgtype"] != "markdown" {
			continue
		}
		md, _ := f.Body()["markdown"].(map[string]any)
		out = append(out, str(md["content"]))
	}
	return out
}

func (r *rig) replies(t *testing.T, n int) []string {
	t.Helper()
	waitFor(t, func() bool { return len(r.markdownReplies()) >= n }, fmt.Sprintf("%d markdown replies", n))
	return r.markdownReplies()
}

// finishedBubble is the one stream bubble closed with finish=true, if any.
func (r *rig) finishedBubble(t *testing.T) map[string]any {
	t.Helper()
	waitFor(t, func() bool {
		for _, f := range r.g.Frames(cmdRespond) {
			if f.Body()["msgtype"] != "stream" {
				continue
			}
			if s := streamOf(t, f); s["finish"] == true {
				return true
			}
		}
		return false
	}, "the bubble to finish")
	var last map[string]any
	for _, f := range r.g.Frames(cmdRespond) {
		if f.Body()["msgtype"] != "stream" {
			continue
		}
		if s := streamOf(t, f); s["finish"] == true {
			last = s
		}
	}
	return last
}

// The help names every command, for /help and /start alike, in any case.
func TestHelpListsEveryCommand(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	for i, text := range []string{"/help", "/HELP", "/start"} {
		r.g.Push(t, dm(testOwner, fmt.Sprintf("h%d", i), text))
		got := r.replies(t, i+1)[i]
		for _, cmd := range []string{"/new [标题]", "/continue [序号]", "/stop", "/model", "/help"} {
			if !strings.Contains(got, cmd) {
				t.Errorf("%s answered %q, want it to name %s", text, got, cmd)
			}
		}
	}
}

// /new [title] starts a conversation of its own: the new thread carries the
// title, the old thread as its parent, and the chat's mapping; the next
// message goes there and never to the old one. /new alone titles it New Chat.
func TestNewTitledConversationIsParentedToTheOldOne(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "first conversation"))
	old := r.threadID(t, r.gen(t))
	r.complete(t, old, "a1", "one")

	r.g.Push(t, dm(testOwner, "m2", "/new 我的新话题"))
	got := r.replies(t, 1)[0]
	if !strings.Contains(got, `新对话已创建: "我的新话题"`) || !strings.Contains(got, "继承自 "+old[:8]) {
		t.Fatalf("/new title answered %q, want the title and its parent %s", got, old[:8])
	}
	r.g.Push(t, dm(testOwner, "m3", "second conversation"))
	fresh := r.threadID(t, r.gen(t))
	if fresh == "" || fresh == old {
		t.Fatalf("the message after /new went to %q, want a thread other than %q", fresh, old)
	}
	var title string
	var parent sql.NullString
	if err := r.db.QueryRow(`SELECT title, parent_thread_id FROM chat_threads WHERE id = ?`, fresh).Scan(&title, &parent); err != nil || title != "我的新话题" || parent.String != old {
		t.Fatalf("new thread = (%q, parent %v, %v), want (我的新话题, %s)", title, parent, err, old)
	}
	var active int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 AND thread_id = ?`, Platform, testOwner, fresh).Scan(&active); err != nil || active != 1 {
		t.Fatalf("%d active mappings to the new thread (%v), want 1", active, err)
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 AND thread_id = ?`, Platform, testOwner, old).Scan(&active); err != nil || active != 0 {
		t.Fatalf("%d active mappings left on the old thread (%v), want 0", active, err)
	}
	r.complete(t, fresh, "a2", "two")

	r.g.Push(t, dm(testOwner, "m4", "/NEW"))
	if got := r.replies(t, 2)[1]; !strings.Contains(got, `新对话已创建: "New Chat"`) || !strings.Contains(got, "继承自 "+fresh[:8]) {
		t.Fatalf("/NEW answered %q, want a New Chat parented to %s", got, fresh[:8])
	}
	r.g.Push(t, dm(testOwner, "m5", "third"))
	third := r.threadID(t, r.gen(t))
	if third == "" || third == fresh || third == old {
		t.Fatalf("the message after /NEW went to %q, want a third thread", third)
	}
}

// /stop ends the chat's live turn: the server gets stop_generation for its
// thread, the open bubble closes with the stopped note, the command is
// answered, and the server's own generation_stopped changes nothing more.
// Idle, /stop says so and sends nothing.
func TestStopEndsTheLiveTurnAndClosesTheBubble(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m0", "/stop"))
	if got := r.replies(t, 1)[0]; got != "当前没有活跃的生成任务" {
		t.Fatalf("idle /stop answered %q", got)
	}
	if n := len(r.th.Frames("stop_generation")); n != 0 {
		t.Fatalf("%d stop_generation frames while idle, want 0", n)
	}

	r.g.Push(t, dm(testOwner, "m1", "a long answer please"))
	threadID := r.threadID(t, r.gen(t))
	r.g.WaitFrames(t, cmdRespond, 1)

	req := r.g.Push(t, dm(testOwner, "m2", "/STOP"))
	waitFor(t, func() bool { return len(r.th.Frames("stop_generation")) >= 1 }, "a stop_generation frame")
	stops := r.th.Frames("stop_generation")
	if len(stops) != 1 {
		t.Fatalf("%d stop_generation frames, want 1", len(stops))
	}
	if d, _ := stops[0]["data"].(map[string]any); d["threadId"] != threadID {
		t.Fatalf("stop_generation data = %v, want thread %s", stops[0]["data"], threadID)
	}
	bubble := r.finishedBubble(t)
	if bubble["content"] != "⏹️ 已停止 (stopped)" {
		t.Fatalf("the bubble closed with %v, want the stopped note", bubble["content"])
	}
	var answered bool
	for _, f := range r.g.Frames(cmdRespond) {
		if f.F.Headers.ReqID == req && f.Body()["msgtype"] == "markdown" {
			md, _ := f.Body()["markdown"].(map[string]any)
			answered = md["content"] == "🛑 生成已停止"
		}
	}
	if !answered {
		t.Fatalf("/stop was not answered 🛑 生成已停止 on req_id %s: %v", req, r.markdownReplies())
	}
	r.g.Settle(cmdRespond)
	before := r.g.Count(cmdRespond)

	r.th.Emit("generation_stopped", map[string]any{"threadId": threadID})
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != before {
		t.Fatalf("%d reply frames after the server's generation_stopped, want the same %d as before it", n, before)
	}
	r.g.Push(t, dm(testOwner, "m3", "/stop"))
	if got := r.replies(t, 3)[2]; got != "当前没有活跃的生成任务" {
		t.Fatalf("/stop after the turn ended answered %q", got)
	}
	r.g.Push(t, dm(testOwner, "m4", "a fresh turn"))
	if d := r.gen(t); r.threadID(t, d) != threadID {
		t.Fatalf("the turn after /stop went to %v, want the chat's thread %s", d["threadId"], threadID)
	}
}

// In a group, where no bubble opens, /stop still reaches the server and is
// answered in the group.
func TestStopInAGroupReachesTheServer(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, groupMsg("wrG1", testOwner, "g1", "text", "@bot a long answer please"))
	threadID := r.threadID(t, r.gen(t))
	r.g.Push(t, groupMsg("wrG1", testOwner, "g2", "text", "/stop"))
	waitFor(t, func() bool { return len(r.th.Frames("stop_generation")) >= 1 }, "a stop_generation frame")
	stops := r.th.Frames("stop_generation")
	if len(stops) != 1 || stops[0]["data"].(map[string]any)["threadId"] != threadID {
		t.Fatalf("stop_generation frames = %v, want one for %s", stops, threadID)
	}
	if got := r.replies(t, 1)[0]; got != "🛑 生成已停止" {
		t.Fatalf("group /stop answered %q", got)
	}
	for _, f := range r.g.Frames(cmdRespond) {
		chatid, _ := f.Body()["chatid"].(string)
		if f.Body()["msgtype"] == "stream" || (chatid != "" && chatid != "wrG1") {
			t.Fatalf("group /stop frame = %s, want a markdown answer to the group only", f.Raw)
		}
	}
}

// /model names the model the next turn runs on: the channel's default, else
// the thread's, else the chat's; a bound chat names the bot's.
func TestModelNamesTheEffectiveModel(t *testing.T) {
	t.Run("the channel default", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		r.g.Push(t, dm(testOwner, "m1", "/model"))
		if got := r.replies(t, 1)[0]; got != "🤖 当前模型: "+testModel {
			t.Fatalf("/model answered %q", got)
		}
		if n := len(r.th.Frames("generate_response")); n != 0 {
			t.Fatalf("%d turns for /model, want none", n)
		}
	})
	t.Run("the thread's when the channel has none, then the chat's", func(t *testing.T) {
		r := newRig(t, `{"wecom":`+wecomJSON(map[string]any{"defaultModel": ""})+`,"chat":{}}`)
		r.start(t)
		r.g.Push(t, dm(testOwner, "m1", "/model"))
		if got := r.replies(t, 1)[0]; got != "🤖 当前模型: 未设置" {
			t.Fatalf("/model with nothing configured answered %q", got)
		}
		r.g.Push(t, dm(testOwner, "m2", "hi"))
		waitFor(t, func() bool { return len(r.markdownReplies()) >= 2 }, "the no-model notice")
		var threadID string
		if err := r.db.QueryRow(`SELECT thread_id FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1`, Platform, testOwner).Scan(&threadID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.db.Exec(`UPDATE chat_threads SET model = 'thread-model' WHERE id = ?`, threadID); err != nil {
			t.Fatal(err)
		}
		r.g.Push(t, dm(testOwner, "m3", "/model"))
		if got := r.replies(t, 3)[2]; got != "🤖 当前模型: thread-model" {
			t.Fatalf("/model with a thread model answered %q", got)
		}
		r.setSettings(wecomJSON(map[string]any{"defaultModel": ""}))
		r.g.Push(t, dm(testOwner, "m4", "/model"))
		if got := r.replies(t, 4)[3]; got != "🤖 当前模型: thread-model" {
			t.Fatalf("/model with a thread model and a chat default answered %q, want the thread's", got)
		}
		if _, err := r.db.Exec(`UPDATE chat_threads SET model = NULL WHERE id = ?`, threadID); err != nil {
			t.Fatal(err)
		}
		r.g.Push(t, dm(testOwner, "m5", "/model"))
		if got := r.replies(t, 5)[4]; got != "🤖 当前模型: "+testModel {
			t.Fatalf("/model with only a chat default answered %q, want %s", got, testModel)
		}
	})
	t.Run("the bot's on a bound chat", func(t *testing.T) {
		r := newRigWith(t, rootJSON(wecomJSON(nil)), func(c *Config) {
			c.BoundChannel = func(_ context.Context, p, chat string) (chanbind.Binding, bool) {
				if p == Platform && chat == testOwner {
					return chanbind.Binding{BotID: "bot_mira", BotName: "Mira", ThreadID: "dm_mira", Model: "bot-model"}, true
				}
				return chanbind.Binding{}, false
			}
		})
		if _, err := r.db.Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES ('dm_mira', 'Mira', 'c', 'u')`); err != nil {
			t.Fatal(err)
		}
		r.start(t)
		r.g.Push(t, dm(testOwner, "m1", "/model"))
		if got := r.replies(t, 1)[0]; got != "🤖 当前模型: bot-model" {
			t.Fatalf("/model on a bound chat answered %q", got)
		}
	})
}

// /continue picks up a desktop conversation: for the owner, and for anyone
// on the list when no owner is named; a group, or someone else, is refused;
// a chat that belongs to a bot stays with its partner.
func TestContinueAttachesADesktopConversation(t *testing.T) {
	withDesktop := func(t *testing.T, r *rig) {
		t.Helper()
		for i, th := range []struct{ id, title, text string }{
			{"desk1", "Quarterly plan", "plan the quarter"},
			{"desk2", "Hiring notes", "write the offer"},
		} {
			if _, err := r.db.Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES (?, ?, ?, ?)`, th.id, th.title, "2026-12-0"+fmt.Sprint(i+1)+"T00:00:00.000Z", "2026-12-0"+fmt.Sprint(i+1)+"T00:00:00.000Z"); err != nil {
				t.Fatal(err)
			}
			msg := `{"id":"dm` + fmt.Sprint(i+1) + `","role":"user","parts":[{"type":"text","text":"` + th.text + `"}]}`
			if _, err := r.db.Exec(`INSERT INTO chat_messages (id, thread_id, message, timestamp, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, "dm"+fmt.Sprint(i+1), th.id, msg, "2026-12-01T00:00:00.000Z", "2026-12-01T00:00:00.000Z", "2026-12-01T00:00:00.000Z"); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("the owner lists and attaches", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		withDesktop(t, r)
		r.start(t)
		r.g.Push(t, dm(testOwner, "c1", "/continue"))
		got := r.replies(t, 1)[0]
		if !strings.Contains(got, `已接上桌面对话: "Hiring notes"`) || !strings.Contains(got, "换一个：/continue list") {
			t.Fatalf("/continue answered %q, want the latest desktop conversation attached and the list offered", got)
		}
		r.g.Push(t, dm(testOwner, "c2", "/continue list"))
		if got := r.replies(t, 2)[1]; !strings.Contains(got, "Alma 桌面上最近的对话") || !strings.Contains(got, "Quarterly plan") || !strings.Contains(got, "Hiring notes") {
			t.Fatalf("/continue list answered %q, want the desktop list", got)
		}
		r.g.Push(t, dm(testOwner, "c3", "/continue 2"))
		if got := r.replies(t, 3)[2]; !strings.Contains(got, `已接上桌面对话: "Quarterly plan"`) {
			t.Fatalf("/continue 2 answered %q", got)
		}
		var thread string
		var attached int
		err := r.db.QueryRow(`SELECT thread_id, COALESCE(attached, 0) FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND external_user_id = ? AND is_active = 1`,
			Platform, testOwner, testOwner).Scan(&thread, &attached)
		if err != nil || thread != "desk1" || attached != 1 {
			t.Fatalf("mapping after /continue 2 = (%s, attached %d, %v), want (desk1, attached 1)", thread, attached, err)
		}
		r.g.Push(t, dm(testOwner, "c4", "and the next step?"))
		if d := r.gen(t); d["threadId"] != "desk1" || d["model"] != testModel {
			t.Fatalf("the message after /continue went to %v on %v, want desk1 on %s", d["threadId"], d["model"], testModel)
		}
	})
	t.Run("a listed user when no owner is named", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(map[string]any{"ownerId": ""})))
		withDesktop(t, r)
		r.start(t)
		r.g.Push(t, dm(testOwner, "c1", "/continue"))
		if got := r.replies(t, 1)[0]; !strings.Contains(got, "已接上桌面对话") {
			t.Fatalf("/continue by a listed user answered %q, want the desktop conversation attached", got)
		}
	})
	t.Run("someone else is refused", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(map[string]any{"allowlistOnly": false})))
		withDesktop(t, r)
		r.start(t)
		r.g.Push(t, dm("U_OTHER", "c1", "/continue"))
		if got := r.replies(t, 1)[0]; !strings.Contains(got, "只有主人能用") || strings.Contains(got, "USER.md") {
			t.Fatalf("/continue by another user answered %q, want the owner-only refusal without a USER.md hint", got)
		}
		var n int
		if err := r.db.QueryRow(`SELECT COUNT(*) FROM channel_mappings WHERE platform = ? AND external_chat_id = 'U_OTHER'`, Platform).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%d mappings for the other user (%v), want none", n, err)
		}
	})
	t.Run("a user off the list never reaches it", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		withDesktop(t, r)
		r.start(t)
		r.g.Push(t, dm("U_STRANGER", "c1", "/continue"))
		r.g.Push(t, dm(testOwner, "c2", "control"))
		r.gen(t)
		if got := r.markdownReplies(); len(got) != 0 {
			t.Fatalf("the stranger was answered %q, want nothing", got)
		}
	})
	t.Run("a group is refused", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		withDesktop(t, r)
		r.start(t)
		r.g.Push(t, groupMsg("wrG1", testOwner, "c1", "text", "/continue"))
		if got := r.replies(t, 1)[0]; !strings.Contains(got, "只能在和机器人的私聊里用") {
			t.Fatalf("/continue in a group answered %q", got)
		}
	})
	t.Run("a bound chat stays with its partner", func(t *testing.T) {
		r := newRigWith(t, rootJSON(wecomJSON(nil)), func(c *Config) {
			c.BoundChannel = func(_ context.Context, p, chat string) (chanbind.Binding, bool) {
				if p == Platform && chat == testOwner {
					return chanbind.Binding{BotID: "bot_mira", BotName: "Mira", ThreadID: "dm_mira"}, true
				}
				return chanbind.Binding{}, false
			}
		})
		withDesktop(t, r)
		if _, err := r.db.Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES ('dm_mira', 'Mira', 'c', 'u')`); err != nil {
			t.Fatal(err)
		}
		r.start(t)
		r.g.Push(t, dm(testOwner, "c1", "/continue"))
		r.g.Push(t, dm(testOwner, "c2", "/new"))
		got := r.replies(t, 2)
		for i, g := range got {
			if !strings.Contains(g, "这个会话属于「Mira」") {
				t.Fatalf("command %d on a bound chat answered %q, want the partner's locked reply", i, g)
			}
		}
		var n int
		if err := r.db.QueryRow(`SELECT COUNT(*) FROM chat_threads`).Scan(&n); err != nil || n != 3 {
			t.Fatalf("%d threads after /continue and /new on a bound chat (%v), want the bot's and the two desktop ones", n, err)
		}
		var attached int
		if err := r.db.QueryRow(`SELECT COUNT(*) FROM channel_mappings WHERE thread_id IN ('desk1', 'desk2')`).Scan(&attached); err != nil || attached != 0 {
			t.Fatalf("%d mappings onto the desktop threads (%v), want none", attached, err)
		}
		r.g.Push(t, dm(testOwner, "c3", "still Mira?"))
		if d := r.gen(t); d["threadId"] != "dm_mira" {
			t.Fatalf("the bound chat's message went to %v, want dm_mira", d["threadId"])
		}
	})
}

// A command the bot does not know is a message like any other.
func TestUnknownCommandGoesInAsAMessage(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "u1", "/foo bar"))
	d := r.gen(t)
	parts := d["userMessage"].(map[string]any)["parts"].([]any)
	if parts[0].(map[string]any)["text"] != "/foo bar" {
		t.Fatalf("unknown command went in as %v, want the text itself", parts[0])
	}
	if got := r.markdownReplies(); len(got) != 0 {
		t.Fatalf("unknown command was answered %q, want no reply", got)
	}
}
