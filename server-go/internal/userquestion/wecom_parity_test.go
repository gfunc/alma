package userquestion

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/routetest"
)

func wecomQuestionTestDB(t *testing.T) *sql.DB {
	t.Helper()
	return routetest.DB(t, `
CREATE TABLE chat_threads (id TEXT PRIMARY KEY, title TEXT, metadata TEXT);
CREATE TABLE channel_mappings (id TEXT PRIMARY KEY, platform TEXT NOT NULL, external_chat_id TEXT NOT NULL, external_user_id TEXT NOT NULL, thread_id TEXT NOT NULL, is_active INTEGER DEFAULT 1, attached INTEGER NOT NULL DEFAULT 0);
INSERT INTO chat_threads (id, title, metadata) VALUES ('t_wc', 'WeCom group', '{}'), ('t_fs', 'Feishu group', '{}'), ('t_desktop', 'Desktop chat', '{}');
INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, attached) VALUES
 ('m_wc', 'wecom', 'wr-group-1', 'u1', 't_wc', 1, 0),
 ('m_fs', 'feishu', 'oc-group-1', 'u2', 't_fs', 1, 0);
`)
}

func TestWeComNonInteractiveFromDBAndDecline(t *testing.T) {
	db := wecomQuestionTestDB(t)
	ni := NonInteractiveFromDB(func() *sql.DB { return db })

	if got := ni("t_wc"); !got {
		t.Errorf("NonInteractiveFromDB(t_wc) = false, want true for unattached channel_mappings platform='wecom'")
	}
	if got := ni("t_fs"); !got {
		t.Errorf("NonInteractiveFromDB(t_fs) = false, want true for feishu reference")
	}
	if got := ni("t_desktop"); got {
		t.Errorf("NonInteractiveFromDB(t_desktop) = true, want false for unmapped desktop thread")
	}

	d := &Dispatcher{NonInteractive: ni}
	rec := listen(d)

	wcCtx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	wcRes := d.Request(wcCtx, InputFrom(obj(t, `{"source":"claude","threadId":"t_wc","questions":[{"question":"Continue?","header":"c","options":[{"label":"Yes","description":"go"}]}]}`)))
	cancel()
	if wcRes.Action != "decline" || wcRes.Reason != "declined" {
		t.Errorf("Dispatcher.Request on WeCom thread = action %q reason %q, want immediate action %q reason %q (not a hanging card)", wcRes.Action, wcRes.Reason, "decline", "declined")
	}
	select {
	case id := <-rec.shown:
		t.Errorf("WeCom non-interactive question still emitted show card %s", id)
	default:
	}

	deskCh := ask(d, context.Background(), `{"source":"claude","threadId":"t_desktop","questions":[{"question":"Continue?","header":"c","options":[{"label":"Yes","description":"go"}]}]}`, t)
	select {
	case id := <-rec.shown:
		if !d.Respond(id, obj(t, `{"action":"decline"}`)) {
			t.Errorf("responding to desktop question card %s failed", id)
		}
		select {
		case res := <-deskCh:
			if res.Action != "decline" {
				t.Errorf("desktop question after decline response action = %q, want decline", res.Action)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("desktop question did not settle after response")
		}
	case <-time.After(2 * time.Second):
		t.Errorf("unmapped desktop thread question was not shown interactively")
	}
}
