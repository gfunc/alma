package wecom

import (
	"strings"
	"testing"
)

// noMentionChatIds (settings contract #1): in a listed group the mention
// filter is off, so a message that names someone else, or carries only an
// image, is answered, and the model is told it sees every message. Every
// other group is filtered as before, and the allowlist still decides who
// may write and where.
func TestNoMentionGroupsBypassTheMentionFilter(t *testing.T) {
	cases := []struct {
		name     string
		over     map[string]any
		chatID   string
		from, tp string
		names    bool
		wantTurn bool
		// everyMessage: the group is on the list, so the model is told it
		// sees every message, not only the @-mentions.
		everyMessage bool
	}{
		{name: "a listed group answers a message that names someone else", over: map[string]any{"noMentionChatIds": []string{"wrNm"}}, chatID: "wrNm", from: testOwner, tp: "text", names: true, wantTurn: true, everyMessage: true},
		{name: "a listed group takes an image", over: map[string]any{"noMentionChatIds": []string{"wrNm"}}, chatID: "wrNm", from: testOwner, tp: "image", wantTurn: true, everyMessage: true},
		{name: "the list decodes from a comma-separated string", over: map[string]any{"noMentionChatIds": "wrNm, wrTwo"}, chatID: "wrTwo", from: testOwner, tp: "text", names: true, wantTurn: true, everyMessage: true},
		{name: "an unlisted group still drops a message that names someone else", chatID: "wrOther", from: testOwner, tp: "text", names: true},
		{name: "the allowlist still gates the sender", over: map[string]any{"noMentionChatIds": []string{"wrNm"}}, chatID: "wrNm", from: "U_STRANGER", tp: "text", names: true},
		{name: "the allowlist still gates the group", over: map[string]any{"noMentionChatIds": []string{"wrNm"}, "allowedChatIds": []string{"wrG1"}}, chatID: "wrNm", from: testOwner, tp: "text", names: true},
		{name: "a mention-only group keeps the @-mention note", chatID: "wrG1", from: testOwner, tp: "text", wantTurn: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rootJSON(wecomJSON(c.over)))
			r.start(t)
			m := groupMsg(c.chatID, c.from, "g1", c.tp, "hey all")
			if c.names {
				m["mentions"] = []any{map[string]any{"userid": "U_SOMEONE_ELSE"}}
			}
			r.g.Push(t, m)
			if !c.wantTurn {
				r.g.Push(t, dm(testOwner, "dm-barrier-g1", "control dm"))
				parts := r.gen(t)["userMessage"].(map[string]any)["parts"].([]any)
				if parts[0].(map[string]any)["text"] != "control dm" {
					t.Fatalf("first turn text = %v, want the control DM (the group message was answered)", parts[0])
				}
				if n := len(r.th.Frames("generate_response")); n != 1 || len(r.th.Frames("steer_generation")) != 0 {
					t.Fatalf("%d turns and %d steers, want only the control DM's turn", n, len(r.th.Frames("steer_generation")))
				}
				return
			}
			d := r.gen(t)
			note, _ := d["ephemeralContext"].(string)
			if got := strings.Contains(note, "@-mention you"); got == c.everyMessage {
				t.Fatalf("ephemeralContext = %q: says only @-mentions are seen = %v, want %v", note, got, !c.everyMessage)
			}
			if c.everyMessage && !strings.Contains(note, "you see every message sent in it") {
				t.Fatalf("ephemeralContext = %q, want the model told it sees every message", note)
			}
		})
	}
}
