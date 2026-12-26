package wecom

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (r *rig) gen(t *testing.T) map[string]any {
	t.Helper()
	n := r.gens + 1
	waitFor(t, func() bool { return len(r.th.Frames("generate_response")) >= n }, "the next generate_response")
	frames := r.th.Frames("generate_response")
	r.gens = len(frames)
	d, _ := frames[n-1]["data"].(map[string]any)
	if d == nil || d["threadId"] == "" {
		t.Fatalf("generate_response has no threadId: %v", frames[n-1])
	}
	return d
}

func (r *rig) steered(t *testing.T) map[string]any {
	t.Helper()
	waitFor(t, func() bool { return len(r.th.Frames("steer_generation")) > 0 }, "a steer_generation")
	d, _ := r.th.Frames("steer_generation")[0]["data"].(map[string]any)
	return d
}

func (r *rig) threadID(t *testing.T, d map[string]any) string {
	t.Helper()
	id, _ := d["threadId"].(string)
	return id
}

func (r *rig) complete(t *testing.T, threadID, id, text string) {
	r.completeAt(t, threadID, id, text)
}

func (r *rig) completeAt(t *testing.T, threadID, id, text string) time.Time {
	t.Helper()
	msg, _ := json.Marshal(map[string]any{"id": id, "role": "assistant",
		"parts": []any{map[string]any{"type": "text", "text": text}}})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := r.db.Exec(`INSERT INTO chat_messages (id, thread_id, message, timestamp, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, threadID, string(msg), now, now, now); err != nil {
		t.Fatal(err)
	}
	_, _ = r.db.Exec(`UPDATE chat_threads SET is_generating = 0 WHERE id = ?`, threadID)
	r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": id})
	return time.Now()
}

func streamOf(t *testing.T, f GWFrame) map[string]any {
	t.Helper()
	s, _ := f.Body()["stream"].(map[string]any)
	if s == nil {
		t.Fatalf("frame %s has no stream: %s", f.F.CMD, f.Raw)
	}
	return s
}

func TestStreamShowsAPlaceholderRefreshesThrottledAndFinishes(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	req := r.g.Push(t, dm(testOwner, "m1", "hello"))
	d := r.gen(t)
	threadID := r.threadID(t, d)

	ph := r.g.WaitFrames(t, cmdRespond, 1)[0]
	s := streamOf(t, ph)
	if ph.F.Headers.ReqID != req || ph.Body()["msgtype"] != "stream" {
		t.Fatalf("placeholder = %s, want a stream reply on req_id %s", ph.Raw, req)
	}
	if s["finish"] != false || s["content"] != r.s.placeholder || !strings.HasPrefix(s["id"].(string), "stream_") {
		t.Fatalf("placeholder stream = %v", s)
	}
	t0 := ph.At
	sid := s["id"]

	if d["model"] != testModel || d["source"] != "wecom" {
		t.Errorf("turn model %v, source %v; want %q, wecom", d["model"], d["source"], testModel)
	}
	um, _ := d["userMessage"].(map[string]any)
	parts, _ := um["parts"].([]any)
	if part, _ := parts[0].(map[string]any); um["role"] != "user" || part["text"] != "hello" {
		t.Errorf("userMessage = %v, want the text part", d["userMessage"])
	}
	note, _ := d["ephemeralContext"].(string)
	if !strings.Contains(note, testOwner) || !strings.Contains(note, "wecom:"+testOwner) {
		t.Errorf("ephemeralContext = %q, want the chat and the sender's id", note)
	}

	r.th.Delta(threadID, "a1", "Hel")
	r.th.Delta(threadID, "a1", "lo")
	r.fc.waitArmed(t, r.s.streamEvery)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != 1 {
		t.Fatalf("%d frames with text waiting 0 s in, want the placeholder only", n)
	}
	r.fc.Advance(1500 * time.Millisecond)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != 1 {
		t.Fatalf("%d frames 1.5 s in, want the placeholder only", n)
	}
	r.fc.Advance(600 * time.Millisecond)
	up := r.g.WaitFrames(t, cmdRespond, 2)[1]
	s = streamOf(t, up)
	if s["content"] != "Hello" || s["finish"] != false || s["id"] != sid {
		t.Fatalf("first refresh = %v", s)
	}
	if early := up.At.Sub(t0); early < 2*time.Second {
		t.Fatalf("first refresh %v after the placeholder, want at least 2 s", early)
	}

	for i := 0; i < 5; i++ {
		r.th.Delta(threadID, "a1", " world")
	}
	r.fc.waitArmed(t, r.s.streamEvery)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != 2 {
		t.Fatalf("%d frames before the next interval, want 2", n)
	}
	r.fc.Advance(2 * time.Second)
	up = r.g.WaitFrames(t, cmdRespond, 3)[2]
	s = streamOf(t, up)
	if s["content"] != "Hello world world world world world" {
		t.Fatalf("second refresh = %q, want the five deltas coalesced", s["content"])
	}

	r.complete(t, threadID, "a1", "Hello world, all done.")
	fin := r.g.WaitFrames(t, cmdRespond, 4)[3]
	s = streamOf(t, fin)
	if s["finish"] != true || s["content"] != "Hello world, all done." || s["id"] != sid {
		t.Fatalf("final frame = %v", s)
	}
	r.g.Settle(cmdRespond)
	r.fc.Advance(10 * time.Second)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != 4 {
		t.Fatalf("%d frames after the finish, want 4", n)
	}
	if n := r.g.Count(cmdSend); n != 0 {
		t.Fatalf("%d proactive sends on a healthy stream, want none", n)
	}

	var gotThread, gotUser string
	var active int
	err := r.db.QueryRow(`SELECT thread_id, external_user_id, is_active FROM channel_mappings WHERE platform = ? AND external_chat_id = ?`,
		Platform, testOwner).Scan(&gotThread, &gotUser, &active)
	if err != nil || gotThread != threadID || gotUser != testOwner || active != 1 {
		t.Fatalf("mapping = (%s, %s, %d, %v), want (%s, %s, 1) (raw external_user_id; consumers prepend platform)", gotThread, gotUser, active, err, threadID, testOwner)
	}
}

func TestStreamOlderThanFiveAndAHalfMinutesFallsBackToOneProactiveSend(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "slow question"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	r.fc.Advance(5*time.Minute + 27*time.Second)
	r.th.Delta(threadID, "a1", "still working")
	up := r.g.WaitFrames(t, cmdRespond, 2)[1]
	if s := streamOf(t, up); s["content"] != "still working" || s["finish"] != false {
		t.Fatalf("refresh at 5:27 = %v", s)
	}

	r.th.Delta(threadID, "a1", " more")
	r.fc.waitArmed(t, r.s.streamEvery)
	r.fc.Advance(4 * time.Second)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != 2 {
		t.Fatalf("%d stream frames past 5:30, want 2", n)
	}
	r.th.Delta(threadID, "a1", " even more")
	r.fc.Advance(2 * time.Second)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdRespond); n != 2 {
		t.Fatalf("%d stream frames past 5:30, want 2", n)
	}

	r.complete(t, threadID, "a1", "THE FINAL ANSWER")
	sends := r.g.WaitFrames(t, cmdSend, 1)
	b := sends[0].Body()
	if md, _ := b["markdown"].(map[string]any); b["chatid"] != testOwner || b["msgtype"] != "markdown" || md["content"] != "THE FINAL ANSWER" {
		t.Fatalf("fallback = %s", sends[0].Raw)
	}
	r.g.Settle(cmdSend)
	r.fc.Advance(time.Minute)
	r.g.Settle(cmdSend)
	if n := r.g.Count(cmdSend); n != 1 {
		t.Fatalf("%d fallback sends, want exactly 1", n)
	}
	if n := r.g.Count(cmdRespond); n != 2 {
		t.Fatalf("%d stream frames after the fallback, want 2", n)
	}
}

func TestStreamRefusedByTheGatewayFallsBackToOneProactiveSend(t *testing.T) {
	for _, code := range []int{846608, 846605} {
		t.Run(map[int]string{846608: "expired", 846605: "no_reply_context"}[code], func(t *testing.T) {
			r := newRig(t, rootJSON(wecomJSON(nil)))
			r.start(t)
			r.g.FailAfter(cmdRespond, 1, code, "stream refused")
			r.g.Push(t, dm(testOwner, "m1", "question"))
			d := r.gen(t)
			threadID := r.threadID(t, d)
			r.g.WaitFrames(t, cmdRespond, 1)

			r.th.Delta(threadID, "a1", "partial")
			r.fc.waitArmed(t, r.s.streamEvery)
			r.fc.Advance(2 * time.Second)
			r.g.WaitFrames(t, cmdRespond, 2)
			r.th.Delta(threadID, "a1", " text")
			r.fc.Advance(4 * time.Second)
			r.g.Settle(cmdRespond)
			if n := r.g.Count(cmdRespond); n != 2 {
				t.Fatalf("%d stream frames after errcode %d, want 2", n, code)
			}

			r.complete(t, threadID, "a1", "THE FINAL ANSWER")
			sends := r.g.WaitFrames(t, cmdSend, 1)
			b := sends[0].Body()
			if md, _ := b["markdown"].(map[string]any); b["chatid"] != testOwner || b["msgtype"] != "markdown" || md["content"] != "THE FINAL ANSWER" {
				t.Fatalf("fallback = %s", sends[0].Raw)
			}
			r.g.Settle(cmdSend)
			r.fc.Advance(time.Minute)
			r.g.Settle(cmdSend)
			if n := r.g.Count(cmdSend); n != 1 {
				t.Fatalf("%d fallback sends, want exactly 1", n)
			}
		})
	}
}

func TestTurnErrorEndsTheBubbleAndTheNextMessageStartsAFreshTurn(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "hello"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	r.th.Emit("generation_error", map[string]any{"threadId": threadID, "error": "model exploded", "model": testModel})
	fin := r.g.WaitFrames(t, cmdRespond, 2)[1]
	s := streamOf(t, fin)
	if s["finish"] != true || !strings.Contains(s["content"].(string), "⚠️") || !strings.Contains(s["content"].(string), "model exploded") {
		t.Fatalf("after the error the bubble ended with %v", s)
	}
	r.g.Settle(cmdRespond)
	r.g.Settle(cmdSend)

	r.g.Push(t, dm(testOwner, "m2", "again"))
	d2 := r.gen(t)
	if r.threadID(t, d2) != threadID || len(r.th.Frames("generate_response")) != 2 || len(r.th.Frames("steer_generation")) != 0 {
		t.Fatalf("second message: %d generate, %d steer; want a new turn on the same thread",
			len(r.th.Frames("generate_response")), len(r.th.Frames("steer_generation")))
	}
	r.g.WaitFrames(t, cmdRespond, 3)
	r.complete(t, threadID, "a2", "fine now")
	last := r.g.WaitFrames(t, cmdRespond, 4)[3]
	if s := streamOf(t, last); s["finish"] != true || s["content"] != "fine now" {
		t.Fatalf("second turn ended with %v", s)
	}
}

func TestDuplicateMessageStartsOneTurnAndABusyThreadIsSteered(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "first"))
	d1 := r.gen(t)
	r.g.WaitFrames(t, cmdRespond, 1)

	// A repeat of m1 (even with altered text) must produce neither a turn
	// nor a steer; m2's steer is the causal barrier that m1-dup was handled.
	r.g.Push(t, dm(testOwner, "m1", "duplicate body must not steer"))
	r.g.Push(t, dm(testOwner, "m2", "and this too"))
	steer := r.steered(t)
	if steer["threadId"] == "" || r.threadID(t, d1) != steer["threadId"] {
		t.Fatalf("steer has wrong threadId: %v (d1 %v)", steer, d1)
	}
	steers := r.th.Frames("steer_generation")
	if len(steers) != 1 {
		t.Fatalf("%d steer_generation frames, want exactly 1 (the duplicate must not steer)", len(steers))
	}
	stParts := steer["userMessage"].(map[string]any)["parts"].([]any)
	stText := stParts[0].(map[string]any)["text"]
	if stText != "and this too" {
		t.Fatalf("steer text = %v, want the second distinct message (duplicate steered instead)", stText)
	}
	if n := len(r.th.Frames("generate_response")); n != 1 {
		t.Fatalf("%d generate_response frames, want 1", n)
	}
	if n := r.g.Count(cmdRespond); n != 1 {
		t.Fatalf("%d placeholders, want 1", n)
	}
}

func TestGroupPolicies(t *testing.T) {
	cases := []struct {
		name     string
		over     map[string]any
		from, tp string
		chatID   string
		wantTurn bool
	}{
		{name: "an image is not a mention", from: testOwner, tp: "image", chatID: "wrG1"},
		{name: "text from an allowed user", from: testOwner, tp: "text", chatID: "wrG1", wantTurn: true},
		{name: "text from a stranger", from: "U_STRANGER", tp: "text", chatID: "wrG1"},
		{name: "mixed from an allowed user", from: testOwner, tp: "mixed", chatID: "wrG1", wantTurn: true},
		{name: "a listed group still turns an unlisted sender away", over: map[string]any{"allowedChatIds": []string{"wrG1"}}, from: "U_STRANGER", tp: "text", chatID: "wrG1"},
		{name: "a listed group admits an allowed sender", over: map[string]any{"allowedChatIds": []string{"wrG1"}}, from: testOwner, tp: "text", chatID: "wrG1", wantTurn: true},
		{name: "an unlisted group turns an allowed user away", over: map[string]any{"allowedChatIds": []string{"wrOther"}}, from: testOwner, tp: "text", chatID: "wrG1"},
		{name: "allowlistOnly off admits a stranger", over: map[string]any{"allowlistOnly": false}, from: "U_STRANGER", tp: "text", chatID: "wrG1", wantTurn: true},
		{name: "mentionOnly off takes an image", over: map[string]any{"mentionOnly": false}, from: testOwner, tp: "image", chatID: "wrG1", wantTurn: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rootJSON(wecomJSON(c.over)))
			r.start(t)
			r.g.Push(t, groupMsg(c.chatID, c.from, "g1", c.tp, "hey bot"))
			if !c.wantTurn {
				// Causal barrier: an allowed DM sent after the group frame
				// only starts after the group frame was fully processed.
				r.g.Push(t, dm(testOwner, "dm-barrier-g1", "control dm"))
				d := r.gen(t)
				parts := d["userMessage"].(map[string]any)["parts"].([]any)
				if parts[0].(map[string]any)["text"] != "control dm" {
					t.Fatalf("first turn text = %v, want the control DM (turned-away group started it)", parts[0].(map[string]any)["text"])
				}
				if n := len(r.th.Frames("generate_response")); n != 1 {
					t.Fatalf("%d turns, want only the control DM", n)
				}
				if n := len(r.th.Frames("steer_generation")); n != 0 {
					t.Fatalf("%d steers for a turned-away message, want none", n)
				}
				r.g.WaitFrames(t, cmdRespond, 1)
				if n := r.g.Count(cmdRespond) + r.g.Count(cmdSend); n != 1 {
					t.Fatalf("%d gateway reply frames for a turned-away group plus control DM, want 1 (the DM's bubble only)", n)
				}
				if files := filesUnder(t, r.data); len(files) > 0 {
					t.Fatalf("files written for a turned-away group message: %v", files)
				}
				return
			}
			d := r.gen(t)
			if r.threadID(t, d) == "" {
				t.Fatal("no thread for allowed group turn")
			}
			if n := len(r.th.Frames("generate_response")); n != 1 {
				t.Fatalf("%d turns for an allowed group message, want 1", n)
			}
			if n := len(r.th.Frames("steer_generation")); n != 0 {
				t.Fatalf("%d steers on an idle group thread, want 0", n)
			}
		})
	}
}

func TestGroupReplyBufferedShortAnswerAndNOReplySilent(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)

	r.g.Push(t, groupMsg("wrG1", testOwner, "g1", "text", "who asked?"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	insertAssistant(t, r, threadID, "a1", "NO_REPLY")
	r.s.link.complete(threadID, "a1")
	if n := r.g.Count(cmdRespond) + r.g.Count(cmdSend); n != 0 {
		t.Fatalf("%d frames for a NO_REPLY in a group, want none", n)
	}

	r.g.Push(t, groupMsg("wrG1", testOwner, "g2", "text", "what time is it?"))
	if d := r.gen(t); r.threadID(t, d) != threadID {
		t.Fatalf("the second group message went to thread %s, want %s", r.threadID(t, d), threadID)
	}
	insertAssistant(t, r, threadID, "a2", "Noon.")
	r.s.link.complete(threadID, "a2")
	sends := r.g.WaitFrames(t, cmdSend, 1)
	if sends[0].Body()["chatid"] != "wrG1" || sends[0].Body()["msgtype"] != "markdown" {
		t.Fatalf("short group answer send = %s", sends[0].Raw)
	}
	if md, _ := sends[0].Body()["markdown"].(map[string]any); md["content"] != "Noon." {
		t.Fatalf("short group answer content = %s", sends[0].Raw)
	}
	if n := r.g.Count(cmdRespond); n != 0 {
		t.Fatalf("%d aibot_respond_msg frames for a group answer that never streamed, want 0", n)
	}
	if n := r.g.Count(cmdSend); n != 1 {
		t.Fatalf("%d sends for a short group answer, want exactly 1", n)
	}
}

func TestOwnerFlagTravelsWithTheTurn(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(map[string]any{"allowlistOnly": false})))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "from the owner"))
	d := r.gen(t)
	if note, _ := d["ephemeralContext"].(string); !strings.Contains(note, "is the bot's owner") {
		t.Fatalf("note for the owner = %q", note)
	}
	r.complete(t, r.threadID(t, d), "a1", "yes")
	r.g.WaitFrames(t, cmdRespond, 2)

	r.g.Push(t, dm("U_STRANGER", "m2", "from a stranger"))
	if note, _ := r.gen(t)["ephemeralContext"].(string); !strings.Contains(note, "is not the owner") {
		t.Fatalf("note for a stranger = %q", note)
	}
}

func TestAFinalAnswerTooLongForTheBubbleIsFollowedByWholeMessages(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "write a lot"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	first, rest := strings.Repeat("长", 4000), strings.Repeat("长", 4000)
	r.complete(t, threadID, "a1", first+rest)
	fin := r.g.WaitFrames(t, cmdRespond, 2)[1]
	s := streamOf(t, fin)
	content, _ := s["content"].(string)
	if s["finish"] != true || len(content) > streamBubbleMax || !strings.HasPrefix(content, first) {
		t.Fatalf("final frame: finish %v, %d bytes, starts with the answer's first message: %v", s["finish"], len(content), strings.HasPrefix(content, first))
	}
	r.g.WaitFrames(t, cmdSend, 1)
	r.g.Settle(cmdSend)
	sends := r.g.Frames(cmdSend)
	if len(sends) != 1 {
		t.Fatalf("%d sends, want exactly one follow-up", len(sends))
	}
	if md, _ := sends[0].Body()["markdown"].(map[string]any); md["content"] != rest || sends[0].Body()["chatid"] != testOwner {
		t.Fatalf("the follow-up message = %s, want the rest of the answer", sends[0].Raw)
	}
}

func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAFinalAnswerAfterAReconnectGoesAsTheBotsOwnMessage(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m1", "while you were out"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	st := r.s.link.turns.get(threadID).stream
	r.g.Drop()
	r.waitState(t, StateConnecting)
	r.fc.waitArmedFor(t, time.Second)
	r.fc.Advance(time.Second)
	r.waitState(t, StateConnected)
	pumpRunning := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.pumping
	}
	waitFor(t, func() bool { return !pumpRunning() }, "the bubble's pump to leave with its connection")

	st.mu.Lock()
	st.pumping = true
	st.mu.Unlock()
	r.complete(t, threadID, "a1", "Here is what you asked for.")
	sends := r.g.WaitFrames(t, cmdSend, 1)
	b := sends[0].Body()
	if md, _ := b["markdown"].(map[string]any); b["chatid"] != testOwner || b["msgtype"] != "markdown" || md["content"] != "Here is what you asked for." {
		t.Fatalf("the answer went out as %s", sends[0].Raw)
	}
	r.g.Settle(cmdSend)
	r.g.Settle(cmdRespond)
	if n := r.g.Count(cmdSend); n != 1 {
		t.Fatalf("%d messages for one answer, want exactly 1", n)
	}
	if n := r.g.Count(cmdRespond); n != 1 {
		t.Fatalf("%d stream frames: the bubble of a closed connection was written to again", n)
	}
}
