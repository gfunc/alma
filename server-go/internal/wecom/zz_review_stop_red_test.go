package wecom

import (
	"strings"
	"testing"
	"time"
)

// delivered is every text the chat received, in gateway order: proactive
// markdown, markdown answers and stream bubbles.
func delivered(r *rig) []string {
	var out []string
	for _, f := range r.g.Frames(cmdSend) {
		if md, ok := f.Body()["markdown"].(map[string]any); ok {
			out = append(out, str(md["content"]))
		}
	}
	for _, f := range r.g.Frames(cmdRespond) {
		switch f.Body()["msgtype"] {
		case "markdown":
			md, _ := f.Body()["markdown"].(map[string]any)
			out = append(out, str(md["content"]))
		case "stream":
			s, _ := f.Body()["stream"].(map[string]any)
			out = append(out, str(s["content"]))
		}
	}
	return out
}

func deliveredCount(r *rig, text string) int {
	n := 0
	for _, s := range delivered(r) {
		if strings.Contains(s, text) {
			n++
		}
	}
	return n
}

// replyOn is the markdown answer the bot sent on the gateway req_id.
func replyOn(t *testing.T, r *rig, reqID string) string {
	t.Helper()
	arrived := func() bool {
		for _, f := range r.g.Frames(cmdRespond) {
			if f.F.Headers.ReqID == reqID && f.Body()["msgtype"] == "markdown" {
				return true
			}
		}
		return false
	}
	waitUntil(t, arrived, 3*time.Second, "the markdown answer on "+reqID)
	for _, f := range r.g.Frames(cmdRespond) {
		if f.F.Headers.ReqID == reqID && f.Body()["msgtype"] == "markdown" {
			md, _ := f.Body()["markdown"].(map[string]any)
			return str(md["content"])
		}
	}
	return ""
}

// Once /stop told the chat the generation stopped, the answer the server
// still finishes must not arrive after it, however many late frames carry
// it; the next turn's answer arrives as usual.
func TestReviewStoppedTurnsLateAnswerStaysOutOfTheChat(t *testing.T) {
	for _, mode := range []string{"single", "group"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, rootJSON(wecomJSON(nil)))
			r.start(t)
			var ask, stop, next map[string]any
			if mode == "single" {
				ask, stop, next = dm(testOwner, "rs1", "a long answer please"), dm(testOwner, "rs2", "/stop"), dm(testOwner, "rs3", "and a fresh one")
			} else {
				ask, stop, next = groupMsg("wrRS", testOwner, "rs1", "text", "a long answer please"), groupMsg("wrRS", testOwner, "rs2", "text", "/stop"), groupMsg("wrRS", testOwner, "rs3", "text", "and a fresh one")
			}
			r.g.Push(t, ask)
			threadID := r.threadID(t, r.gen(t))
			if mode == "single" {
				r.g.WaitFrames(t, cmdRespond, 1)
			}
			stopReq := r.g.Push(t, stop)
			waitUntil(t, func() bool { return len(r.th.Frames("stop_generation")) >= 1 }, 3*time.Second, "stop_generation to reach the server")
			if got := replyOn(t, r, stopReq); got != "🛑 生成已停止" {
				t.Fatalf("/stop answered %q, want 🛑 生成已停止", got)
			}

			const late = "The answer that finished after the stop"
			insertAssistant(t, r, threadID, "a-rs-late", late)
			r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-rs-late", "source": Platform})
			r.g.Settle(cmdRespond)
			r.g.Settle(cmdSend)
			if n := deliveredCount(r, late); n != 0 {
				t.Fatalf("the stopped turn's answer reached the chat %d time(s) after 🛑 生成已停止: %q", n, delivered(r))
			}
			r.th.Emit("generation_stopped", map[string]any{"threadId": threadID})
			r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-rs-late", "source": Platform})
			r.g.Settle(cmdRespond)
			r.g.Settle(cmdSend)
			if n := deliveredCount(r, late); n != 0 {
				t.Fatalf("a second late frame delivered the stopped turn's answer: %q", delivered(r))
			}

			r.g.Push(t, next)
			d := r.gen(t)
			if r.threadID(t, d) != threadID {
				t.Fatalf("the turn after /stop went to thread %v, want %s", d["threadId"], threadID)
			}
			r.complete(t, threadID, "a-rs-fresh", "Fresh answer")
			waitUntil(t, func() bool { return deliveredCount(r, "Fresh answer") >= 1 }, 4*time.Second, "the next turn's answer in the chat")
		})
	}
}

// /stop while the bridge has no socket to the server: the stop frame
// cannot be queued, so the chat is not told the generation stopped. The
// turn stays live, and the answer the server finishes anyway arrives.
func TestReviewStopWithoutASocketDoesNotClaimStopped(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "rn1", "a long answer please"))
	threadID := r.threadID(t, r.gen(t))
	r.g.WaitFrames(t, cmdRespond, 1)

	url := r.th.URL
	r.th.Drop()
	waitUntil(t, func() bool { return !r.s.link.wsIsOpen() }, 3*time.Second, "the bridge's socket to the server to drop")
	r.th.URL = ""
	req := r.g.Push(t, dm(testOwner, "rn2", "/stop"))
	if got := replyOn(t, r, req); got == "🛑 生成已停止" {
		t.Fatalf("/stop answered %q with no socket to send the stop on; the server was never told to stop", got)
	}
	if n := len(r.th.Frames("stop_generation")); n != 0 {
		t.Fatalf("%d stop_generation frames reached a server there was no socket to", n)
	}

	r.th.URL = url
	waitUntil(t, func() bool { return r.th.Dials() >= 2 && r.s.link.wsIsOpen() }, 8*time.Second, "the bridge to reconnect")
	const done = "The answer that finished anyway"
	insertAssistant(t, r, threadID, "a-rn-done", done)
	r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-rn-done", "source": Platform})
	waitUntil(t, func() bool { return deliveredCount(r, done) >= 1 }, 4*time.Second, "the finished answer in the chat")
}
