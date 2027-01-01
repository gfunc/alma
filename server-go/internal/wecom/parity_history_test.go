package wecom

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// droppedGroupText is a group message the mention filter takes (it names
// someone else): the bot does not answer it, but it was said in the group.
func droppedGroupText(chatID, from, id, text string) map[string]any {
	m := groupMsg(chatID, from, id, "text", text)
	m["mentions"] = []any{map[string]any{"userid": "U_SOMEONE_ELSE"}}
	return m
}

const (
	wantHeader = "⚠️ RECENT GROUP CHAT HISTORY"
	wantFooter = "---END HISTORY---"
)

// A group turn carries what the group said before it: every message the
// gateway delivered that passed the allowlist, answered or not, and the
// bot's own earlier answers, oldest first, in the ephemeral context only,
// never the current message. The header and footer are the ones the server
// already knows to strip from a channel's text.
func TestGroupHistoryFeedsTheNextTurn(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, droppedGroupText("wrG1", testOwner, "g1", "did anyone see the deploy fail?"))
	r.g.Push(t, groupMsg("wrG1", testOwner, "g2", "text", "@bot what about the rollback?"))
	d := r.gen(t)
	note, _ := d["ephemeralContext"].(string)
	for _, want := range []string{wantHeader, "[" + testOwner + "]: did anyone see the deploy fail?", wantFooter} {
		if !strings.Contains(note, want) {
			t.Fatalf("ephemeralContext lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "what about the rollback?") {
		t.Fatalf("the current message is in its own history:\n%s", note)
	}
	if i, j := strings.Index(note, wantHeader), strings.Index(note, wantFooter); i < 0 || j < i {
		t.Fatalf("history block malformed:\n%s", note)
	}
	parts := d["userMessage"].(map[string]any)["parts"].([]any)
	if parts[0].(map[string]any)["text"] != testOwner+": @bot what about the rollback?" {
		t.Fatalf("the message itself = %v, want only the sender and the text", parts[0])
	}

	r.complete(t, r.threadID(t, d), "a1", "Rollback is clean.")
	r.g.Push(t, groupMsg("wrG1", testOwner, "g3", "text", "thanks"))
	d = r.gen(t)
	note, _ = d["ephemeralContext"].(string)
	for _, want := range []string{"[" + testOwner + "]: did anyone see the deploy fail?", "[Alma]: Rollback is clean.", "[" + testOwner + "]: @bot what about the rollback?"} {
		if !strings.Contains(note, want) {
			t.Fatalf("second turn's history lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "thanks") {
		t.Fatalf("second turn's history holds its own message:\n%s", note)
	}
	if a, b := strings.Index(note, "deploy fail?"), strings.Index(note, "Rollback is clean."); a > b {
		t.Fatalf("history is not oldest first:\n%s", note)
	}
}

// The history is one group's own: another group's lines and a direct
// chat's stay out, a direct chat gets no block, and a stranger the
// allowlist turned away is not remembered.
func TestGroupHistoryIsPerGroupAndAllowlisted(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, droppedGroupText("wrG1", testOwner, "g1", "in one group"))
	r.g.Push(t, droppedGroupText("wrOther", testOwner, "g2", "in another group"))
	r.g.Push(t, droppedGroupText("wrOther", "U_STRANGER", "g3", "a stranger wrote"))

	r.g.Push(t, dm(testOwner, "d1", "a direct message"))
	d := r.gen(t)
	if note, _ := d["ephemeralContext"].(string); strings.Contains(note, wantHeader) {
		t.Fatalf("a direct chat's note has a group history:\n%s", note)
	}
	r.complete(t, r.threadID(t, d), "a1", "dm answer")

	r.g.Push(t, groupMsg("wrOther", testOwner, "g4", "text", "and now a turn here"))
	d = r.gen(t)
	note, _ := d["ephemeralContext"].(string)
	if !strings.Contains(note, "["+testOwner+"]: in another group") {
		t.Fatalf("the group's own line is missing:\n%s", note)
	}
	for _, gone := range []string{"in one group", "a stranger wrote", "a direct message", "dm answer"} {
		if strings.Contains(note, gone) {
			t.Fatalf("the history holds %q, which is not this group's:\n%s", gone, note)
		}
	}
}

// The ledger keeps the last 50 lines of a group for two hours; a turn's
// context carries the last 30 of them.
func TestGroupHistoryBounds(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	for i := 1; i <= 55; i++ {
		r.g.Push(t, droppedGroupText("wrG1", testOwner, fmt.Sprintf("g%d", i), fmt.Sprintf("line %d", i)))
	}
	r.g.Push(t, groupMsg("wrG1", testOwner, "ask", "text", "so, anyone?"))
	d := r.gen(t)
	note, _ := d["ephemeralContext"].(string)
	if strings.Count(note, "["+testOwner+"]: line ") != 30 {
		t.Fatalf("%d history lines, want the last 30:\n%s", strings.Count(note, "["+testOwner+"]: line "), note)
	}
	for _, want := range []string{"[" + testOwner + "]: line 26", "[" + testOwner + "]: line 55"} {
		if !strings.Contains(note, want) {
			t.Fatalf("history lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "["+testOwner+"]: line 25 ") || strings.Contains(note, "line 25\n") {
		t.Fatalf("history reaches past 30 lines:\n%s", note)
	}
	r.complete(t, r.threadID(t, d), "a1", "Silent.")
	r.g.Settle(cmdSend)

	r.fc.Advance(2*time.Hour + 5*time.Minute)
	r.g.Push(t, droppedGroupText("wrG1", testOwner, "late", "said much later"))
	r.g.Push(t, groupMsg("wrG1", testOwner, "ask2", "text", "still there?"))
	d = r.gen(t)
	note, _ = d["ephemeralContext"].(string)
	if !strings.Contains(note, "["+testOwner+"]: said much later") || strings.Contains(note, "line ") {
		t.Fatalf("two hours later the history should hold only the new line:\n%s", note)
	}
}
