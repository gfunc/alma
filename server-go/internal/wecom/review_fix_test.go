package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/turnprep"
)

func waitUntil(t *testing.T, cond func() bool, timeout time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertGatewayCountStays(t *testing.T, g *FakeGateway, cmd string, want int, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		if n := g.Count(cmd); n != want {
			t.Fatalf("%s count became %d during %v window, want %d", cmd, n, window, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func recvErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

func completeSync(t *testing.T, r *rig, threadID, id string) {
	t.Helper()
	ch := make(chan struct{}, 1)
	go func() { r.s.link.complete(threadID, id); close(ch) }()
	select {
	case <-ch:
	case <-time.After(6 * time.Second):
		t.Fatalf("complete(%s) did not return within 6s", id)
	}
}

func insertAssistant(t *testing.T, r *rig, threadID, id, text string) {
	t.Helper()
	msg, _ := json.Marshal(map[string]any{"id": id, "role": "assistant",
		"parts": []any{map[string]any{"type": "text", "text": text}}})
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	if _, err := r.db.Exec(`INSERT INTO chat_messages (id, thread_id, message, timestamp, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, threadID, string(msg), now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`UPDATE chat_threads SET is_generating = 0 WHERE id = ?`, threadID); err != nil {
		t.Fatal(err)
	}
}

func wsObj(typ string, data map[string]any) *jsonx.Object {
	raw, _ := json.Marshal(map[string]any{"type": typ, "data": data})
	v, err := jsonx.Parse(raw)
	if err != nil {
		panic(err)
	}
	o, _ := jsonx.AsObject(v)
	return o
}

func turnText(d map[string]any) string {
	um, _ := d["userMessage"].(map[string]any)
	parts, _ := um["parts"].([]any)
	var out []string
	for _, p := range parts {
		pm, _ := p.(map[string]any)
		if s, ok := pm["text"].(string); ok {
			out = append(out, s)
		}
	}
	return strings.Join(out, "\n")
}

func strOf(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func subObjOf(m map[string]any, k string) map[string]any {
	v, _ := m[k].(map[string]any)
	return v
}

func TestGroupAllowlistChecksSenderBeforeGroup(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(map[string]any{
		"allowedUserIds": []string{"uAllowed"}, "allowedChatIds": []string{"wrG1"},
	})))
	r.start(t)

	r.g.Push(t, groupMsg("wrG1", "uStranger", "gs1", "text", "stranger in allowed group"))
	r.g.Push(t, dm("uAllowed", "dm-c1", "dm control one"))
	d := r.gen(t)
	if got := turnText(d); got != "dm control one" {
		t.Fatalf("first turn text = %q, want control DM (stranger in allowed group started a turn)", got)
	}
	if n := len(r.th.Frames("steer_generation")); n != 0 {
		t.Fatalf("%d steers for rejected group message, want 0", n)
	}

	r.complete(t, r.threadID(t, d), "a-c1", "ok")
	r.g.WaitFrames(t, cmdRespond, 2)

	r.g.Push(t, groupMsg("wrG1", "uAllowed", "gs2", "text", "allowed member in allowed group"))
	d2 := r.gen(t)
	if got := turnText(d2); !strings.Contains(got, "allowed member in allowed group") {
		t.Fatalf("allowed member in allowed group did not get turn, got %q", got)
	}

	r.g.Push(t, groupMsg("wrOther", "uAllowed", "gs3", "text", "allowed user in unlisted group"))
	r.g.Push(t, dm("uAllowed", "dm-c2", "dm control two"))
	d3 := r.gen(t)
	if got := turnText(d3); got != "dm control two" {
		t.Fatalf("turn after unlisted-group message = %q, want control DM (unlisted group produced a turn or steer)", got)
	}
	if n := len(r.th.Frames("generate_response")); n != 3 {
		t.Fatalf("%d generate_response frames, want 3 (dm1, allowed group, dm2)", n)
	}
	if n := len(r.th.Frames("steer_generation")); n != 0 {
		t.Fatalf("%d steer_generation frames, want 0", n)
	}
	_ = d2
}

func TestGroupAllowlistNoSteerForUnlistedSender(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(map[string]any{
		"allowedUserIds": []string{"uAllowed"}, "allowedChatIds": []string{"wrG1"},
	})))
	r.start(t)
	r.g.Push(t, groupMsg("wrG1", "uStranger", "gs1", "text", "stranger first"))
	r.g.Push(t, groupMsg("wrG1", "uAllowed", "gs2", "text", "allowed second"))
	d := r.gen(t)
	if got := turnText(d); !strings.Contains(got, "allowed second") {
		t.Fatalf("turn text = %q, want allowed second (stranger started it)", got)
	}
	if n := len(r.th.Frames("generate_response")); n != 1 {
		t.Fatalf("%d generate_response frames, want 1", n)
	}
	if n := len(r.th.Frames("steer_generation")); n != 0 {
		t.Fatalf("%d steers, want 0 (stranger in allowed group must not steer either)", n)
	}
	if n := r.g.Count(cmdSend); n != 0 {
		t.Fatalf("%d proactive sends before group answer completed, want 0", n)
	}
}

func memoryUserIDForThread(t *testing.T, r *rig, threadID string) string {
	t.Helper()
	var extUser string
	if err := r.db.QueryRow(`SELECT external_user_id FROM channel_mappings WHERE thread_id = ? AND platform = ? AND is_active = 1 LIMIT 1`,
		threadID, Platform).Scan(&extUser); err != nil {
		t.Fatalf("mapping external_user_id: %v", err)
	}
	um := jsonx.NewObject()
	um.Set("role", "user")
	p := jsonx.NewObject()
	p.Set("type", "text")
	p.Set("text", "plain text without numeric tag")
	um.Set("parts", []any{p})
	out, why := turnprep.AnalysesSections(turnprep.AnalysesInputs{
		ThreadID: threadID, Messages: []*jsonx.Object{um},
		Mapping: &turnprep.ChannelMapping{Platform: Platform, ExternalUserID: extUser},
	})
	if why != "" {
		t.Fatalf("turnprep.AnalysesSections: %s", why)
	}
	mem, _ := jsonx.AsObject(out.Val("memory"))
	if mem == nil {
		t.Fatal("turnprep produced no memory section")
	}
	uid, _ := mem.Val("userId").(string)
	return uid
}

func TestSpeakerNamespaceAcrossGroupSpeakersAndTurns(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(map[string]any{
		"allowedUserIds": []string{"u1", "u2"}, "allowedChatIds": []string{"wrG1"}, "ownerId": "u1",
	})))
	r.start(t)

	r.g.Push(t, groupMsg("wrG1", "u1", "g-u1", "text", "hello from u1"))
	d1 := r.gen(t)
	threadID := r.threadID(t, d1)
	if got := memoryUserIDForThread(t, r, threadID); got != "wecom:u1" {
		t.Fatalf("speaker 1 memory namespace = %q, want wecom:u1 (single platform prefix, not doubled)", got)
	}
	if d1["externalUserId"] != "u1" {
		t.Fatalf("generate_response externalUserId = %v, want raw u1", d1["externalUserId"])
	}
	um1 := subObjOf(d1, "userMessageMetadata")
	if um1["externalUserId"] != "u1" || um1["isOwner"] != true {
		t.Fatalf("generate_response userMessageMetadata identity = %v, want externalUserId u1 and isOwner true", um1)
	}

	r.g.Push(t, groupMsg("wrG1", "u2", "g-u2", "text", "hello from u2"))
	st := r.steered(t)
	if st["threadId"] != threadID {
		t.Fatalf("steer thread = %v, want shared group thread %s", st["threadId"], threadID)
	}
	if st["externalUserId"] != "u2" {
		t.Fatalf("steer_generation externalUserId = %v, want current speaker u2", st["externalUserId"])
	}
	um2 := subObjOf(st, "userMessageMetadata")
	if um2["externalUserId"] != "u2" || um2["isOwner"] != false {
		t.Fatalf("steer userMessageMetadata identity = %v, want externalUserId u2 and isOwner false", um2)
	}
	if got := memoryUserIDForThread(t, r, threadID); got != "wecom:u2" {
		t.Fatalf("speaker 2 after steer memory namespace = %q, want wecom:u2 (not first speaker, not double prefix)", got)
	}
}

func TestMentionOnlyQuoteAndMentionEvidence(t *testing.T) {
	t.Run("quote-only group frame without mention proof dropped", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		m := groupMsg("wrG1", testOwner, "gq1", "text", "")
		m["quote"] = map[string]any{"msgtype": "text", "text": map[string]any{"content": "quoted body only"}}
		r.g.Push(t, m)
		r.g.Push(t, dm(testOwner, "dm-m1", "dm mention control"))
		d := r.gen(t)
		if got := turnText(d); got != "dm mention control" {
			t.Fatalf("turn text = %q, want control DM (quote-only group frame started turn)", got)
		}
		if n := len(r.th.Frames("generate_response")); n != 1 || len(r.th.Frames("steer_generation")) != 0 {
			t.Fatalf("generate=%d steer=%d, want 1 and 0", n, len(r.th.Frames("steer_generation")))
		}
	})
	t.Run("explicit bot_mentioned false drops group text", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		m := groupMsg("wrG1", testOwner, "gq2", "text", "hello bot")
		m["bot_mentioned"] = false
		r.g.Push(t, m)
		r.g.Push(t, dm(testOwner, "dm-m2", "dm mention control two"))
		d := r.gen(t)
		if got := turnText(d); got != "dm mention control two" {
			t.Fatalf("turn text = %q, want control DM (explicit bot_mentioned=false was ignored)", got)
		}
		if n := len(r.th.Frames("generate_response")); n != 1 {
			t.Fatalf("%d turns, want 1", n)
		}
	})
	t.Run("explicit mentions list without bot drops group text", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		m := groupMsg("wrG1", testOwner, "gq3", "text", "hello group")
		m["mentions"] = []any{map[string]any{"userid": "someone-else"}}
		r.g.Push(t, m)
		r.g.Push(t, dm(testOwner, "dm-m3", "dm mention control three"))
		d := r.gen(t)
		if got := turnText(d); got != "dm mention control three" {
			t.Fatalf("turn text = %q, want control DM (mentions list lacking bot ignored)", got)
		}
	})
	t.Run("quote-only with positive mention proof admitted", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		m := groupMsg("wrG1", testOwner, "gq4", "text", "")
		m["quote"] = map[string]any{"msgtype": "text", "text": map[string]any{"content": "quoted with mention"}}
		m["bot_mentioned"] = true
		r.g.Push(t, m)
		d := r.gen(t)
		if got := turnText(d); !strings.Contains(got, "quoted with mention") {
			t.Fatalf("turn text = %q, want quoted body for proven mention", got)
		}
	})
	t.Run("normal group text admitted under upstream mention delivery", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		r.g.Push(t, groupMsg("wrG1", testOwner, "gq5", "text", "plain group mention"))
		if d := r.gen(t); !strings.Contains(turnText(d), "plain group mention") {
			t.Fatalf("turn text = %q", turnText(d))
		}
	})
}

func TestBridgeResendsUnacceptedGenerateAfterSocketDrop(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.th.SetDropFirstGenerate(true)
	r.start(t)

	r.g.Push(t, dm(testOwner, "m-reconnect-1", "start once please"))
	waitUntil(t, func() bool { return len(r.th.Frames("generate_response")) >= 1 }, 8*time.Second,
		"unaccepted generate_response resent after /ws/threads reconnect")
	frames := r.th.Frames("generate_response")
	d, _ := frames[0]["data"].(map[string]any)
	threadID := r.threadID(t, d)
	opt := strOf(subObjOf(d, "userMessageMetadata"), "optimisticId")
	if opt == "" {
		t.Fatalf("generate_response has no userMessageMetadata.optimisticId for idempotent retry: %v", d)
	}
	dropped := r.th.DroppedOpts()
	if len(dropped) != 1 || dropped[0] == "" || dropped[0] != opt {
		t.Fatalf("dropped submission ids %v, resent optimisticId %q; want identical non-empty id", dropped, opt)
	}
	if len(r.th.Opts()) != 1 || len(r.th.Frames("generate_response")) != 1 {
		t.Fatalf("server processed %d generate_response frames (%d opts), want exactly 1", len(r.th.Frames("generate_response")), len(r.th.Opts()))
	}

	r.th.Drop()
	waitUntil(t, func() bool { return !r.s.link.wsIsOpen() }, 3*time.Second, "bridge saw second /ws/threads drop")
	waitUntil(t, func() bool { return r.s.link.wsIsOpen() && r.th.Dials() >= 3 }, 8*time.Second, "third /ws/threads connection")
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if n := len(r.th.Frames("generate_response")); n != 1 {
			t.Fatalf("already-accepted generate_response resent on reconnect: %d frames", n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	insertAssistant(t, r, threadID, "a-reconnect-1", "answer after bridge reconnect")
	completeSync(t, r, threadID, "a-reconnect-1")
	found := false
	for _, f := range r.g.Frames(cmdRespond) {
		if s := streamOf(t, f); s["finish"] == true && s["content"] == "answer after bridge reconnect" {
			found = true
		}
	}
	if !found {
		t.Fatal("final answer for recovered submission not delivered to WeCom user")
	}
}

func TestBridgeRecoversCompletionMissedDuringDisconnect(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m-drop-comp", "work while bridge socket down"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	r.th.Drop()
	waitUntil(t, func() bool { return !r.s.link.wsIsOpen() }, 3*time.Second, "bridge saw /ws/threads drop")
	insertAssistant(t, r, threadID, "a-missed-comp", "Recovered final answer from store")
	r.th.SetRunStatus(func(tid string) map[string]any {
		return map[string]any{"id": tid, "busy": false, "state": "done"}
	})

	waitUntil(t, func() bool { return r.th.Dials() >= 2 && r.s.link.wsIsOpen() }, 8*time.Second, "bridge reconnected to new /ws/threads socket")
	waitUntil(t, func() bool {
		for _, f := range r.g.Frames(cmdRespond) {
			s, ok := f.Body()["stream"].(map[string]any)
			if ok && s["finish"] == true && s["content"] == "Recovered final answer from store" {
				return true
			}
		}
		for _, f := range r.g.Frames(cmdSend) {
			if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Recovered final answer from store" {
				return true
			}
		}
		return false
	}, 5*time.Second, "bridge recovered final answer from thread store/run-status after reconnect")
	if n := len(r.th.Frames("generate_response")); n != 1 {
		t.Fatalf("%d generate_response frames, want turn not restarted (1)", n)
	}
}

func TestStaleTurnNotSteeredOnNextMessage(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m-old", "old turn"))
	d1 := r.gen(t)
	r.g.WaitFrames(t, cmdRespond, 1)
	r.fc.Advance(turnMax + time.Minute)

	r.g.Push(t, dm(testOwner, "m-after-stale", "fresh question after stale turn"))
	waitUntil(t, func() bool {
		return len(r.th.Frames("generate_response")) >= 2 || len(r.th.Frames("steer_generation")) >= 1
	}, 3*time.Second, "next message dispatched after stale turn expiry")
	if n := len(r.th.Frames("steer_generation")); n != 0 {
		t.Fatalf("stale turn (%v old) steered %d times, want fresh generate_response", turnMax+time.Minute, n)
	}
	if n := len(r.th.Frames("generate_response")); n != 2 {
		t.Fatalf("%d generate_response frames, want 2", n)
	}
	_ = d1
}

func TestSteerFollowUpDeliversBothAnswersAndDedupes(t *testing.T) {
	for _, mode := range []string{"single", "group"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, rootJSON(wecomJSON(nil)))
			r.start(t)
			var m1, m2 map[string]any
			chatTarget := testOwner
			if mode == "single" {
				m1, m2 = dm(testOwner, "sf-m1", "main question"), dm(testOwner, "sf-m2", "steer question")
			} else {
				m1, m2 = groupMsg("wrG1", testOwner, "sf-g1", "text", "main group question"), groupMsg("wrG1", testOwner, "sf-g2", "text", "steer group question")
				chatTarget = "wrG1"
			}
			req1 := r.g.Push(t, m1)
			d := r.gen(t)
			threadID := r.threadID(t, d)
			if mode == "single" {
				r.g.WaitFrames(t, cmdRespond, 1)
			}
			r.g.Push(t, m2)
			st := r.steered(t)
			if st["threadId"] != threadID {
				t.Fatalf("steer thread %v != %s", st["threadId"], threadID)
			}

			insertAssistant(t, r, threadID, "a-main-sf", "Main bubble answer")
			r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-main-sf", "source": Platform})

			waitUntil(t, func() bool {
				if mode == "single" {
					for _, f := range r.g.Frames(cmdRespond) {
						if f.F.Headers.ReqID == req1 {
							if s, ok := f.Body()["stream"].(map[string]any); ok && s["finish"] == true && s["content"] == "Main bubble answer" {
								return true
							}
						}
					}
					return false
				}
				for _, f := range r.g.Frames(cmdSend) {
					if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Main bubble answer" {
						return true
					}
				}
				for _, f := range r.g.Frames(cmdRespond) {
					if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Main bubble answer" {
						return true
					}
				}
				return false
			}, 4*time.Second, "main answer delivered first")

			insertAssistant(t, r, threadID, "a-follow-sf", "Steered follow-up answer")
			r.th.Emit("generation_stopped", map[string]any{"threadId": threadID})
			r.th.Emit("message_delta", map[string]any{"threadId": threadID, "messageId": "a-follow-sf",
				"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": "Steered follow-up"}}})
			r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-follow-sf", "source": "steering-followup"})

			waitUntil(t, func() bool {
				n := 0
				for _, f := range r.g.Frames(cmdSend) {
					if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Steered follow-up answer" && f.Body()["chatid"] == chatTarget {
						n++
					}
				}
				return n >= 1
			}, 4*time.Second, "steered follow-up answer delivered to chat")

			r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-follow-sf", "source": "steering-followup"})
			r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-main-sf", "source": Platform})
			r.th.Emit("generation_stopped", map[string]any{"threadId": threadID})

			// Causal barrier: a new message on the chat starts a fresh turn on the same thread and completes.
			if mode == "single" {
				r.g.Push(t, dm(testOwner, "sf-m3", "next fresh question"))
			} else {
				r.g.Push(t, groupMsg("wrG1", testOwner, "sf-g3", "text", "next group question"))
			}
			d3 := r.gen(t)
			if r.threadID(t, d3) != threadID {
				t.Fatalf("next turn thread %v, want %s", d3["threadId"], threadID)
			}
			if mode == "single" {
				r.complete(t, threadID, "a-third-sf", "Third answer")
				waitUntil(t, func() bool {
					for _, f := range r.g.Frames(cmdRespond) {
						if s, ok := f.Body()["stream"].(map[string]any); ok && s["finish"] == true && s["content"] == "Third answer" {
							return true
						}
					}
					return false
				}, 3*time.Second, "third answer delivered")
			} else {
				insertAssistant(t, r, threadID, "a-third-sf", "Third answer")
				completeSync(t, r, threadID, "a-third-sf")
				thirdFound := false
				for _, f := range r.g.Frames(cmdSend) {
					if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Third answer" {
						thirdFound = true
					}
				}
				if !thirdFound {
					t.Fatal("third group answer not delivered")
				}
			}

			followCount, mainCount := 0, 0
			for _, f := range r.g.Frames(cmdSend) {
				if md, ok := f.Body()["markdown"].(map[string]any); ok {
					if md["content"] == "Steered follow-up answer" {
						followCount++
						if f.Body()["chatid"] != chatTarget {
							t.Fatalf("follow-up sent to %v, want %s", f.Body()["chatid"], chatTarget)
						}
					}
					if md["content"] == "Main bubble answer" {
						mainCount++
					}
				}
			}
			for _, f := range r.g.Frames(cmdRespond) {
				if s, ok := f.Body()["stream"].(map[string]any); ok {
					if s["finish"] == true && s["content"] == "Main bubble answer" {
						mainCount++
					}
				}
			}
			if followCount != 1 || mainCount != 1 {
				t.Fatalf("delivery counts: main=%d follow-up=%d, want exactly 1 each", mainCount, followCount)
			}
		})
	}
}

func TestLateCompletedFromOldTurnDoesNotStealNewTurnRecord(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "t1", "turn one"))
	d1 := r.gen(t)
	threadID := r.threadID(t, d1)
	r.g.WaitFrames(t, cmdRespond, 1)
	insertAssistant(t, r, threadID, "a-t1-done", "first answer done")
	completeSync(t, r, threadID, "a-t1-done")

	req2 := r.g.Push(t, dm(testOwner, "t2", "turn two"))
	d2 := r.gen(t)
	if r.threadID(t, d2) != threadID {
		t.Fatalf("turn two thread %v != %s", d2["threadId"], threadID)
	}
	r.g.WaitFrames(t, cmdRespond, 2)

	r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-t1-done", "source": Platform})

	// Causal barrier: a third message steers turn 2 only if turn 2 is still the active record.
	r.g.Push(t, dm(testOwner, "t3", "steer turn two"))
	st := r.steered(t)
	if st["threadId"] != threadID {
		t.Fatalf("steer on wrong thread %v", st["threadId"])
	}
	if len(r.th.Frames("steer_generation")) != 1 {
		t.Fatalf("%d steers, want 1", len(r.th.Frames("steer_generation")))
	}
	for _, f := range r.g.Frames(cmdRespond) {
		if f.F.Headers.ReqID == req2 {
			if s, ok := f.Body()["stream"].(map[string]any); ok && s["finish"] == true {
				t.Fatalf("turn 2's bubble was finished early by old turn's late completion: %v", s)
			}
		}
	}
}

func TestMessageAddedFirstChunkMergedWithDeltas(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m-merge", "stream please"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	r.th.Emit("message_added", map[string]any{"id": "a-merge", "threadId": threadID,
		"message": map[string]any{"id": "a-merge", "role": "assistant", "parts": []any{map[string]any{"type": "text", "text": "Hel"}}}})
	r.th.Delta(threadID, "a-merge", "lo")

	tn := r.s.link.turns.get(threadID)
	waitUntil(t, func() bool { return strings.Contains(tn.snapshotText(), "lo") }, 2*time.Second, "delta lo applied")
	if got := tn.snapshotText(); got != "Hello" {
		t.Fatalf("accumulated streamed text = %q, want %q (message_added first chunk lost or double-counted)", got, "Hello")
	}

	r.fc.waitArmed(t, r.s.streamEvery)
	r.fc.Advance(2 * time.Second)
	up := r.g.WaitFrames(t, cmdRespond, 2)[1]
	if s := streamOf(t, up); s["content"] != "Hello" || s["finish"] != false {
		t.Fatalf("user-visible refresh before completion = %v, want content Hello finish=false", s)
	}
}

func TestDeliveryDuringBackoffQueuedUntilAuthenticated(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m-backoff", "answer me across backoff"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	r.g.WaitFrames(t, cmdRespond, 1)

	r.g.Drop()
	r.waitState(t, StateConnecting)
	r.fc.waitArmedFor(t, time.Second)

	insertAssistant(t, r, threadID, "a-backoff", "Answer finished during backoff")
	r.th.Emit("generation_completed", map[string]any{"threadId": threadID, "assistantMessageId": "a-backoff"})

	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if r.g.Count(cmdSend) != 0 {
			t.Fatalf("answer sent while bot socket still disconnected")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := r.s.Status(); st.State != StateConnecting {
		t.Fatalf("state = %s before backoff elapses, want connecting", st.State)
	}

	r.fc.Advance(time.Second)
	r.waitState(t, StateConnected)
	waitUntil(t, func() bool {
		for _, f := range r.g.Frames(cmdSend) {
			if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Answer finished during backoff" && f.Body()["chatid"] == testOwner {
				return true
			}
		}
		return false
	}, 5*time.Second, "queued answer sent on authenticated reconnected socket")

	if err := r.s.CronSend(context.Background(), testOwner, "barrier probe"); err != nil {
		t.Fatalf("CronSend barrier: %v", err)
	}
	n := 0
	for _, f := range r.g.Frames(cmdSend) {
		if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "Answer finished during backoff" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("queued answer delivered %d times, want exactly 1", n)
	}
}

func TestPendingDeliveryClearedOnBotChangeOrReplaced(t *testing.T) {
	t.Run("botId change discards old bot queue", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		r.g.Push(t, dm(testOwner, "m-oldbot", "old bot turn"))
		d := r.gen(t)
		threadID := r.threadID(t, d)
		r.g.WaitFrames(t, cmdRespond, 1)

		r.g.Drop()
		r.waitState(t, StateConnecting)
		r.fc.waitArmedFor(t, time.Second)
		insertAssistant(t, r, threadID, "a-oldbot", "OLD BOT ANSWER")
		completeSync(t, r, threadID, "a-oldbot")

		r.setSettings(wecomJSON(map[string]any{"botId": "bot-second-bot"}))
		r.apply(t)
		r.waitState(t, StateConnected)
		if r.g.LastAuth()["bot_id"] != "bot-second-bot" {
			t.Fatalf("new socket authenticated bot_id %v, want bot-second-bot", r.g.LastAuth()["bot_id"])
		}
		if err := r.s.CronSend(context.Background(), testOwner, "probe after bot change"); err != nil {
			t.Fatalf("CronSend after bot change: %v", err)
		}
		for _, f := range r.g.Frames(cmdSend) {
			if md, ok := f.Body()["markdown"].(map[string]any); ok && strings.Contains(fmt.Sprint(md["content"]), "OLD BOT ANSWER") {
				t.Fatalf("old bot's pending answer leaked onto new bot connection: %s", f.Raw)
			}
		}
	})
	t.Run("replaced discards pending queue", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		r.g.Push(t, dm(testOwner, "m-kickpend", "turn before kick"))
		d := r.gen(t)
		threadID := r.threadID(t, d)
		r.g.WaitFrames(t, cmdRespond, 1)

		r.g.Drop()
		r.waitState(t, StateConnecting)
		r.fc.waitArmedFor(t, time.Second)
		insertAssistant(t, r, threadID, "a-kickpend", "KICKED BOT ANSWER")
		completeSync(t, r, threadID, "a-kickpend")

		r.s.link.mu.Lock()
		gen := r.s.link.gen
		r.s.link.mu.Unlock()
		r.s.link.ended(gen, why{kind: endKick, err: errKicked})
		r.waitState(t, StateReplaced)
		if err := r.s.Reconnect(context.Background()); err != nil {
			t.Fatalf("Reconnect: %v", err)
		}
		r.waitState(t, StateConnected)
		if err := r.s.CronSend(context.Background(), testOwner, "probe after replace"); err != nil {
			t.Fatalf("CronSend after reconnect: %v", err)
		}
		for _, f := range r.g.Frames(cmdSend) {
			if md, ok := f.Body()["markdown"].(map[string]any); ok && md["content"] == "KICKED BOT ANSWER" {
				t.Fatal("replaced bot's pending answer delivered after manual reconnect")
			}
		}
	})
}

func TestGroupBufferedStreamingAndChunking(t *testing.T) {
	for _, marker := range []string{"NO_REPLY", "(no output)"} {
		t.Run("silent "+marker, func(t *testing.T) {
			r := newRig(t, rootJSON(wecomJSON(nil)))
			r.start(t)
			r.g.Push(t, groupMsg("wrG1", testOwner, "gm-s", "text", "quiet"))
			d := r.gen(t)
			threadID := r.threadID(t, d)
			insertAssistant(t, r, threadID, "a-sil", marker)
			completeSync(t, r, threadID, "a-sil")
			if n := r.g.Count(cmdRespond) + r.g.Count(cmdSend); n != 0 {
				t.Fatalf("%d gateway frames for silent group marker %q, want 0", n, marker)
			}
		})
	}

	t.Run("group streams after non-silent text and finishes whole", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		req := r.g.Push(t, groupMsg("wrG1", testOwner, "gm-stream", "text", "tell me"))
		d := r.gen(t)
		threadID := r.threadID(t, d)
		r.s.link.handleWS(wsObj("message_delta", map[string]any{"threadId": threadID, "messageId": "a-gs",
			"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": "Here"}}}))
		waitUntil(t, func() bool { return r.g.Count(cmdRespond) >= 1 }, 2*time.Second, "group stream bubble opened once text cannot be silent marker")
		f0 := r.g.Frames(cmdRespond)[0]
		s0 := streamOf(t, f0)
		if f0.F.Headers.ReqID != req || s0["finish"] != false || s0["content"] != "Here" {
			t.Fatalf("first group stream frame = %v req %s, want finish=false content Here on req %s", s0, f0.F.Headers.ReqID, req)
		}
		r.s.link.handleWS(wsObj("message_delta", map[string]any{"threadId": threadID, "messageId": "a-gs",
			"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": " is the group answer."}}}))
		insertAssistant(t, r, threadID, "a-gs", "Here is the group answer.")
		completeSync(t, r, threadID, "a-gs")
		finFound := false
		for _, f := range r.g.Frames(cmdRespond) {
			s := streamOf(t, f)
			if s["finish"] == true && s["content"] == "Here is the group answer." {
				finFound = true
			}
		}
		if !finFound {
			t.Fatal("group stream did not finish with complete text")
		}
	})

	t.Run("21 KiB group answer chunked without truncation or oversize frames", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		r.g.Push(t, groupMsg("wrG1", testOwner, "gm-big", "text", "long please"))
		d := r.gen(t)
		threadID := r.threadID(t, d)
		big := strings.Repeat("长", 7168) // 21 504 bytes (21 KiB)
		insertAssistant(t, r, threadID, "a-big-g", big)
		completeSync(t, r, threadID, "a-big-g")

		for _, f := range r.g.Frames(cmdRespond) {
			content := ""
			if s, ok := f.Body()["stream"].(map[string]any); ok {
				content, _ = s["content"].(string)
			} else if md, ok := f.Body()["markdown"].(map[string]any); ok {
				content, _ = md["content"].(string)
			}
			if len(content) > streamBubbleMax {
				t.Fatalf("group frame content %d bytes exceeds %d markdown/stream limit: %.80s…", len(content), streamBubbleMax, content)
			}
		}
		var parts []string
		for _, f := range r.g.Frames(cmdSend) {
			md, _ := f.Body()["markdown"].(map[string]any)
			c, _ := md["content"].(string)
			if len(c) > streamBubbleMax || len([]rune(c)) > 4000 {
				t.Fatalf("markdown chunk has %d bytes / %d runes, over limit", len(c), len([]rune(c)))
			}
			parts = append(parts, c)
		}
		if len(parts) < 2 {
			t.Fatalf("21 KiB group answer sent as %d proactive markdown chunks, want chunked delivery", len(parts))
		}
		if got := strings.Join(parts, ""); got != big {
			t.Fatalf("reassembled group chunks length %d, want full %d bytes without truncation", len(got), len(big))
		}
	})

	t.Run("35k private fallback not cut at 30k", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.g.FailAfter(cmdRespond, 1, 846605, "no reply context")
		r.start(t)
		r.g.Push(t, dm(testOwner, "m-longpriv", "long private"))
		d := r.gen(t)
		threadID := r.threadID(t, d)
		r.g.WaitFrames(t, cmdRespond, 1)
		r.s.link.handleWS(wsObj("message_delta", map[string]any{"threadId": threadID, "messageId": "a-long",
			"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": "working"}}}))
		r.fc.waitArmed(t, r.s.streamEvery)
		r.fc.Advance(2 * time.Second)
		r.g.WaitFrames(t, cmdRespond, 2)

		long := strings.Repeat("z", 35000)
		insertAssistant(t, r, threadID, "a-long", long)
		completeSync(t, r, threadID, "a-long")
		var parts []string
		for _, f := range r.g.Frames(cmdSend) {
			md, _ := f.Body()["markdown"].(map[string]any)
			c, _ := md["content"].(string)
			if len(c) > streamBubbleMax || len([]rune(c)) > 4000 {
				t.Fatalf("fallback chunk %d bytes / %d runes over limit", len(c), len([]rune(c)))
			}
			parts = append(parts, c)
		}
		if got := strings.Join(parts, ""); got != long {
			t.Fatalf("private fallback joined length = %d runes, want full %d (no 30k cut or ellipsis)", len([]rune(got)), len(long))
		}
	})
}

func TestLateAckAfterTimeoutDoesNotConfirmNextFrame(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	c := r.s.current()
	r.g.Hold(cmdRespond)
	ctx := context.Background()

	aCh := make(chan error, 1)
	go func() { _, err := c.request(ctx, "reqLate", cmdRespond, map[string]any{"n": "A-first"}); aCh <- err }()
	r.g.WaitFrames(t, cmdRespond, 1)
	bCh := make(chan error, 1)
	go func() { _, err := c.request(ctx, "reqLate", cmdRespond, map[string]any{"n": "B-queued"}); bCh <- err }()
	waitForQueue(t, c, "reqLate", 2)

	r.fc.waitArmedFor(t, r.s.ackTimeout)
	r.fc.Advance(r.s.ackTimeout)
	select {
	case err := <-aCh:
		if !errors.Is(err, errAckTimeout) {
			t.Fatalf("A err = %v, want errAckTimeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("A did not time out")
	}

	// A's late ack arrives after A's timeout; it must never confirm B.
	r.g.Release(10)
	var bErr error
	select {
	case bErr = <-bCh:
	case <-time.After(2 * time.Second):
		t.Fatal("B waiter never resolved after A timeout and late ack release")
	}
	if bErr == nil {
		t.Fatal("B was reported delivered-success by A's late ack after A's timeout")
	}
	for _, f := range r.g.Frames(cmdRespond) {
		if f.Str("n") == "B-queued" {
			t.Fatal("B was written to the wire on a req_id that already timed out")
		}
	}
	r.g.SetHold(cmdRespond, false)
	r.g.Release(10)
	if _, err := c.request(ctx, "reqHealthy", cmdRespond, map[string]any{"n": "healthy"}); err != nil {
		t.Fatalf("healthy req_id failed after tainted req_id aborted: %v", err)
	}
}

func TestStreamAckTimeoutFallsBackToProactiveFreshReqID(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.Push(t, dm(testOwner, "m-st-timeout", "stream timeout test"))
	d := r.gen(t)
	threadID := r.threadID(t, d)
	ph := r.g.WaitFrames(t, cmdRespond, 1)[0]
	streamReqID := ph.F.Headers.ReqID

	r.g.Hold(cmdRespond)
	r.s.link.handleWS(wsObj("message_delta", map[string]any{"threadId": threadID, "messageId": "a-t1",
		"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": "partial"}}}))
	r.fc.waitArmed(t, r.s.streamEvery)
	r.fc.Advance(2 * time.Second)
	r.g.WaitFrames(t, cmdRespond, 2)
	r.fc.waitArmedFor(t, r.s.ackTimeout)
	r.fc.Advance(r.s.ackTimeout)

	insertAssistant(t, r, threadID, "a-t1", "Final after stream ack timeout")
	go func() { r.s.link.complete(threadID, "a-t1") }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && r.g.Count(cmdSend) == 0 {
		r.fc.Advance(6 * time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	sends := r.g.Frames(cmdSend)
	if len(sends) == 0 {
		t.Fatal("stream final was not sent via proactive aibot_send_msg after stream ack timeout")
	}
	s0 := sends[0]
	if md, _ := s0.Body()["markdown"].(map[string]any); s0.Body()["msgtype"] != "markdown" || md["content"] != "Final after stream ack timeout" {
		t.Fatalf("proactive fallback frame = %s", s0.Raw)
	}
	if s0.F.Headers.ReqID == streamReqID || !strings.HasPrefix(s0.F.Headers.ReqID, cmdSend+"_") {
		t.Fatalf("proactive fallback req_id = %q, want fresh aibot_send_msg_ id != stream req_id %q", s0.F.Headers.ReqID, streamReqID)
	}
}

func TestRateLimitHourWindowOneThousand(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	ctx := context.Background()

	for i := 0; i < 30; i++ {
		if err := r.s.SendText(ctx, testOwner, "m"); err != nil {
			t.Fatal(err)
		}
	}
	done31 := make(chan error, 1)
	go func() { done31 <- r.s.SendText(ctx, testOwner, "31st") }()
	waitFor(t, func() bool { return r.fc.armedFor(time.Minute) || r.fc.armedFor(2*time.Second) }, "rate limit timer armed")
	r.fc.Advance(2 * time.Second)
	select {
	case <-done31:
		t.Fatal("31st message went out at t=2s (token refill instead of sustained 30/min window)")
	case <-time.After(50 * time.Millisecond):
	}
	r.fc.Advance(57 * time.Second)
	if n := r.g.Count(cmdSend); n != 30 {
		t.Fatalf("%d sends at t=59s, want still 30", n)
	}
	r.fc.Advance(2 * time.Second)
	select {
	case err := <-done31:
		if err != nil {
			t.Fatalf("31st after window slide: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("31st still blocked at t=61s")
	}

	r2 := newRig(t, rootJSON(wecomJSON(nil)))
	r2.start(t)
	sent := 0
	for batch := 0; batch < 34; batch++ {
		n := 30
		if batch == 33 {
			n = 10
		}
		if batch > 0 {
			r2.fc.Advance(61 * time.Second)
		}
		ch := make(chan error, n)
		for i := 0; i < n; i++ {
			go func(k int) { ch <- r2.s.SendText(ctx, testOwner, fmt.Sprintf("b%d-%d", batch, k)) }(i)
		}
		for i := 0; i < n; i++ {
			if err := recvErr(t, ch, "hour batch send"); err != nil {
				t.Fatalf("batch %d send: %v", batch, err)
			}
		}
		sent += n
	}
	if sent != 1000 || r2.g.Count(cmdSend) != 1000 {
		t.Fatalf("sent %d, gateway got %d, want 1000", sent, r2.g.Count(cmdSend))
	}
	r2.fc.Advance(5 * time.Second) // t=2018 s: last-minute has only 10 stamps (< 30), so only the hour limit can block.
	done1001 := make(chan error, 1)
	go func() { done1001 <- r2.s.SendText(ctx, testOwner, "1001st") }()
	select {
	case <-done1001:
		t.Fatal("1001st message went out inside the hour window while minute window had room")
	case <-time.After(100 * time.Millisecond):
	}
	if n := r2.g.Count(cmdSend); n != 1000 {
		t.Fatalf("%d sends before hour expiry, want 1000", n)
	}
	r2.fc.Advance(1584 * time.Second) // t = 2018 + 1584 = 3602 s
	select {
	case err := <-done1001:
		if err != nil {
			t.Fatalf("1001st after hour window slid: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("1001st still blocked after hour window expired")
	}
}

func TestRateLimitCancelWhileWaiting(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	for i := 0; i < 30; i++ {
		if err := r.s.SendText(context.Background(), testOwner, "x"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.s.SendText(ctx, testOwner, "cancelled 31st") }()
	waitFor(t, func() bool {
		r.fc.mu.Lock()
		defer r.fc.mu.Unlock()
		now := r.fc.now
		for _, tm := range r.fc.timers {
			if d := tm.at.Sub(now); d >= 2*time.Second && d <= time.Minute && d != 30*time.Second {
				return true
			}
		}
		return false
	}, "rate window wait timer armed")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled SendText err = %v, want context.Canceled", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("cancelled SendText did not return promptly")
	}
	if n := r.g.Count(cmdSend); n != 30 {
		t.Fatalf("%d sends after cancelled wait, want 30 (cancelled caller did not consume or send)", n)
	}
}

func TestCancelledQueuedAndPreCancelledFramesNotWritten(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	c := r.s.current()
	r.g.Hold(cmdRespond)

	aDone := make(chan error, 1)
	go func() {
		_, err := c.request(context.Background(), "reqA", cmdRespond, map[string]any{"n": "A-keep"})
		aDone <- err
	}()
	r.g.WaitFrames(t, cmdRespond, 1)

	ctxB, cancelB := context.WithCancel(context.Background())
	bDone := make(chan error, 1)
	go func() {
		_, err := c.request(ctxB, "reqA", cmdRespond, map[string]any{"n": "B-cancelled"})
		bDone <- err
	}()
	waitForQueue(t, c, "reqA", 2)
	cancelB()
	select {
	case err := <-bDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("B returned %v, want context.Canceled", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("queued caller B did not return on ctx cancel")
	}

	ctxC, cancelC := context.WithCancel(context.Background())
	cancelC()
	if _, err := c.request(ctxC, "reqC", cmdRespond, map[string]any{"n": "C-precancelled"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled request err = %v, want context.Canceled", err)
	}

	dDone := make(chan error, 1)
	go func() {
		_, err := c.request(context.Background(), "reqD", cmdRespond, map[string]any{"n": "D-healthy"})
		dDone <- err
	}()
	waitFor(t, func() bool { return r.g.Count(cmdRespond) >= 2 }, "healthy caller D reached gateway")
	r.g.SetHold(cmdRespond, false)
	r.g.Release(50)
	select {
	case err := <-dDone:
		if err != nil {
			t.Fatalf("healthy caller D failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("healthy caller D did not complete")
	}
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatalf("caller A failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller A did not complete")
	}
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.pending["reqA"] == nil && (c.queues["reqA"] == nil || len(c.queues["reqA"].items) == 0)
	}, "reqA queue drained")

	var got []string
	for _, f := range r.g.Frames(cmdRespond) {
		got = append(got, f.Str("n"))
	}
	joined := strings.Join(got, ",")
	if strings.Contains(joined, "B-cancelled") || strings.Contains(joined, "C-precancelled") {
		t.Fatalf("cancelled frames were written to socket: %v", got)
	}
	if joined != "A-keep,D-healthy" {
		t.Fatalf("wire frames = %v, want [A-keep D-healthy]", got)
	}
	if st := r.s.Status(); st.State != StateConnected {
		t.Fatalf("shared connection state = %s after caller cancels, want connected (still alive)", st.State)
	}
}

func TestReaderNotBlockedByFullInboxAndSlowDownload(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	gate := make(chan struct{})
	var gateOnce sync.Once
	started := make(chan struct{})
	var startOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		startOnce.Do(func() { close(started) })
		<-gate
		_, _ = w.Write([]byte("slow downloaded bytes"))
	}))
	t.Cleanup(func() {
		gateOnce.Do(func() { close(gate) })
		srv.Close()
	})
	r.start(t)

	r.g.Push(t, map[string]any{"msgid": "slow-file-1", "chattype": "single", "from": map[string]any{"userid": testOwner},
		"msgtype": "file", "file": map[string]any{"url": srv.URL}})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}

	l := r.s.link
	for len(l.inbox) < cap(l.inbox) {
		l.inbox <- &frame{CMD: cmdCallback, Headers: frameHeaders{ReqID: newReqID("fill")}, Body: dm(testOwner, newReqID("fillmsg"), "fill")}
	}
	d0, _, _ := r.g.Stats()

	r.g.Push(t, dm(testOwner, "overflow-after-full", "one more callback to block reader"))
	r.g.SendRaw(t, map[string]any{
		"cmd":     cmdEvent,
		"headers": map[string]any{"req_id": newReqID("evkick")},
		"body": map[string]any{"msgid": "ev-kick-slow", "msgtype": "event", "chattype": "single",
			"event": map[string]any{"eventtype": eventKicked}},
	})

	start := time.Now()
	deadline := start.Add(time.Second)
	for time.Now().Before(deadline) && r.s.Status().State != StateReplaced {
		time.Sleep(5 * time.Millisecond)
	}
	elapsed := time.Since(start)
	if r.s.Status().State != StateReplaced {
		t.Fatalf("state = %s after %v with full inbox and blocked download, want replaced in <1s (reader blocked)", r.s.Status().State, elapsed)
	}

	select {
	case <-gate:
		t.Fatal("test gate closed before assertion")
	default:
	}
	r.fc.Advance(10 * time.Minute)
	assertGatewayCountStays(t, r.g, cmdSubscribe, 1, 100*time.Millisecond)
	if d, _, _ := r.g.Stats(); d != d0 {
		t.Fatalf("bot dialed %d more times after replaced while download blocked", d-d0)
	}

	gateOnce.Do(func() { close(gate) })
	if err := r.s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-l.done:
	case <-time.After(3 * time.Second):
		t.Fatal("link done not closed after Close: leaked bridge/reader loops")
	}
	waitFor(t, func() bool { _, a, _ := r.g.Stats(); return a == 0 }, "gateway saw socket close")
}

func makeSparse(t *testing.T, dir, name string, size int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMediaSizeChecksBeforeReadAndSharedPaths(t *testing.T) {
	t.Run("SendFile rejects over-20MiB sparse before read or upload", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		p := makeSparse(t, t.TempDir(), "huge-sparse.bin", (20<<20)+1)
		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		err := r.s.SendFile(context.Background(), testOwner, p, "")
		runtime.ReadMemStats(&m1)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "large") {
			t.Fatalf("SendFile on >20 MiB sparse = %v, want clear too-large error", err)
		}
		if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 5<<20 {
			t.Fatalf("SendFile allocated %d bytes before rejecting >20 MiB file (read whole file into RAM?)", alloc)
		}
		if n := r.g.Count(cmdUploadInit) + r.g.Count(cmdSend); n != 0 {
			t.Fatalf("%d upload/send frames for rejected >20 MiB file, want 0", n)
		}
	})
	t.Run("small files under 5 bytes rejected cleanly", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		for i, n := range []int64{0, 4} {
			p := writeFile(t, t.TempDir(), fmt.Sprintf("tiny%d.bin", i), n)
			if err := r.s.SendFile(context.Background(), testOwner, p, ""); err == nil {
				t.Fatalf("%d-byte file SendFile succeeded, want min size rejection", n)
			}
		}
		if n := r.g.Count(cmdUploadInit); n != 0 {
			t.Fatalf("%d uploads for tiny files, want 0", n)
		}
	})
	t.Run("12MiB image downgrades to file on SendFile and uploads cleanly", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		p := makeSparse(t, t.TempDir(), "img12.png", 12<<20)
		if err := r.s.SendFile(context.Background(), testOwner, p, ""); err != nil {
			t.Fatalf("SendFile 12 MiB image: %v", err)
		}
		inits := r.g.Frames(cmdUploadInit)
		if len(inits) != 1 || inits[0].Body()["type"] != "file" {
			t.Fatalf("12 MiB image init type = %v, want file", inits[0].Body()["type"])
		}
		sends := r.g.WaitFrames(t, cmdSend, 1)
		if sends[0].Body()["msgtype"] != "file" {
			t.Fatalf("12 MiB image media body msgtype = %v, want file", sends[0].Body()["msgtype"])
		}
	})
	t.Run("auto-attachment over-20MiB enforces same limit and keeps text answer", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		p := makeSparse(t, t.TempDir(), "report-huge.bin", (20<<20)+7)
		r.g.Push(t, dm(testOwner, "m-auto-big", "send me the big file"))
		d := r.gen(t)
		threadID := r.threadID(t, d)
		insertAssistant(t, r, threadID, "a-auto-big", "Here is the summary of the big report: "+p)
		completeSync(t, r, threadID, "a-auto-big")
		if n := r.g.Count(cmdUploadInit); n != 0 {
			t.Fatalf("auto-attachment uploaded %d times for >20 MiB file, want 0 uploads", n)
		}
		foundText := false
		for _, f := range r.g.Frames(cmdRespond) {
			if s, ok := f.Body()["stream"].(map[string]any); ok && s["finish"] == true && strings.Contains(s["content"].(string), "Here is the summary") {
				foundText = true
			}
		}
		if !foundText {
			t.Fatal("text answer not delivered cleanly when attachment skipped")
		}
		r.s.link.sendAttachment(testOwner, p)
		if n := r.g.Count(cmdUploadInit); n != 0 {
			t.Fatalf("direct sendAttachment uploaded >20 MiB file (%d inits)", n)
		}
	})
}

func TestApplySettingsSerializedBeforeRead(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	firstJSON := rootJSON(wecomJSON(nil))
	firstIn := make(chan struct{})
	gate1 := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	secondJSON := ""
	r.s.cfg.Settings = func(ctx context.Context) (*jsonx.Object, error) {
		mu.Lock()
		calls++
		n := calls
		sec := secondJSON
		mu.Unlock()
		if n == 1 {
			close(firstIn)
			select {
			case <-gate1:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			v, err := jsonx.Parse([]byte(firstJSON))
			if err != nil {
				return nil, err
			}
			o, _ := jsonx.AsObject(v)
			return o, nil
		}
		v, err := jsonx.Parse([]byte(sec))
		if err != nil {
			return nil, err
		}
		o, _ := jsonx.AsObject(v)
		return o, nil
	}

	done1Ch, done2Ch := make(chan struct{}), make(chan struct{})
	var err1, err2 error
	go func() { err1 = r.s.ApplySettings(context.Background()); close(done1Ch) }()
	<-firstIn
	mu.Lock()
	secondJSON = rootJSON(wecomJSON(map[string]any{"enabled": false}))
	mu.Unlock()
	go func() { err2 = r.s.ApplySettings(context.Background()); close(done2Ch) }()

	// On serialized read+apply, call 2 cannot apply before call 1 finishes reading.
	select {
	case <-done2Ch:
	case <-time.After(300 * time.Millisecond):
	}
	close(gate1)
	for i, ch := range []chan struct{}{done1Ch, done2Ch} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("ApplySettings call %d hung", i+1)
		}
	}
	if err1 != nil || err2 != nil {
		t.Fatalf("ApplySettings errors: %v, %v", err1, err2)
	}
	r.waitState(t, StateStopped)
	r.fc.Advance(10 * time.Second)
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if st := r.s.Status(); st.State != StateStopped {
			t.Fatalf("older enabled settings overwrote newer disable: state = %s", st.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCloseRespectsContextAndJoinsLoops(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	l := r.s.link
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := r.s.Close(ctx)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("Close on cancelled ctx took %v", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Close(cancelled ctx) err = %v, want context.Canceled", err)
	}
	waitUntil(t, func() bool {
		select {
		case <-l.done:
			return true
		default:
			return false
		}
	}, 3*time.Second, "link run loop and its child loops joined after Close")
	waitFor(t, func() bool { _, a, _ := r.g.Stats(); return a == 0 }, "gateway socket closed after Close")
}

func TestSubscribeAckMissingErrcodeOrWithheld(t *testing.T) {
	t.Run("withheld subscribe ack never allows business SendText", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.g.Hold(cmdSubscribe)
		r.apply(t)
		r.g.WaitFrames(t, cmdSubscribe, 1)

		tctx, tcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		err := r.s.SendText(tctx, testOwner, "early business message")
		tcancel()
		if !errors.Is(err, errNotConnected) {
			t.Fatalf("SendText before subscription confirmed = %v, want errNotConnected", err)
		}
		if n := r.g.Count(cmdSend); n != 0 {
			t.Fatalf("%d business cmdSend frames written to socket before auth, want 0", n)
		}
		if r.s.Status().State == StateConnected {
			t.Fatal("state connected while subscribe ack still withheld")
		}

		r.g.SetHold(cmdSubscribe, false)
		r.g.Release(1)
		r.waitState(t, StateConnected)
		if err := r.s.SendText(context.Background(), testOwner, "after auth"); err != nil {
			t.Fatalf("SendText after subscription confirmed: %v", err)
		}
		if n := r.g.Count(cmdSend); n != 1 {
			t.Fatalf("%d cmdSend after auth, want 1", n)
		}
	})

	t.Run("subscribe ack without errcode not authenticated", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.g.SetOmitErrCode(cmdSubscribe, true)
		r.apply(t)
		r.g.WaitFrames(t, cmdSubscribe, 1)
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if st := r.s.Status(); st.State == StateConnected {
				t.Fatalf("bot became connected on subscribe ack with no errcode field: %+v", st)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if n := r.g.Count(cmdSend); n != 0 {
			t.Fatalf("%d cmdSend frames sent without auth", n)
		}
	})

	t.Run("ping ack without errcode does not prove heartbeat", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		r.start(t)
		r.g.SetOmitErrCode(cmdPing, true)
		for i := 1; i <= 2; i++ {
			r.fc.waitArmedFor(t, 30*time.Second)
			r.fc.Advance(30 * time.Second)
			r.g.WaitFrames(t, cmdPing, i)
		}
		r.fc.waitArmedFor(t, 30*time.Second)
		r.fc.Advance(30 * time.Second)
		r.waitState(t, StateConnecting)

		r.g.SetOmitErrCode(cmdPing, false)
		r.fc.waitArmedFor(t, time.Second)
		r.fc.Advance(time.Second)
		r.waitState(t, StateConnected)
	})
}

func TestVoiceTranscriptionHookAndClearFallback(t *testing.T) {
	t.Run("Transcribe hook supplies voice text", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, _ = w.Write([]byte("fake-amr-voice-bytes"))
		}))
		t.Cleanup(srv.Close)
		var mu sync.Mutex
		calls := 0
		var gotPath string
		r.s.cfg.Transcribe = func(ctx context.Context, audioPath string) (string, error) {
			mu.Lock()
			calls++
			gotPath = audioPath
			mu.Unlock()
			b, err := os.ReadFile(audioPath)
			if err != nil || len(b) == 0 {
				return "", errors.New("audio file missing or empty")
			}
			return "turn left at the corner", nil
		}
		r.start(t)
		r.g.Push(t, map[string]any{"msgid": "v-audio-1", "chattype": "single", "from": map[string]any{"userid": testOwner},
			"msgtype": "voice", "voice": map[string]any{"url": srv.URL, "content": ""}})
		d := r.gen(t)
		text := turnText(d)
		mu.Lock()
		c, p := calls, gotPath
		mu.Unlock()
		if c != 1 || p == "" {
			t.Fatalf("Transcribe called %d times (path %q), want once with downloaded audio path", c, p)
		}
		if !strings.Contains(text, "turn left at the corner") {
			t.Fatalf("turn prompt %q does not contain Whisper transcript", text)
		}
		if strings.Contains(text, p) || strings.Contains(text, "audio is at") {
			t.Fatalf("turn prompt %q still exposes raw audio path instead of transcript", text)
		}
	})

	t.Run("nil Transcribe sends clear feedback and starts no turn", func(t *testing.T) {
		r := newRig(t, rootJSON(wecomJSON(nil)))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, _ = w.Write([]byte("fake-amr-voice-bytes"))
		}))
		t.Cleanup(srv.Close)
		r.start(t)
		r.g.Push(t, map[string]any{"msgid": "v-audio-2", "chattype": "single", "from": map[string]any{"userid": testOwner},
			"msgtype": "voice", "voice": map[string]any{"url": srv.URL, "content": ""}})
		waitUntil(t, func() bool {
			return len(r.th.Frames("generate_response")) > 0 || r.g.Count(cmdRespond) > 0
		}, 3*time.Second, "voice feedback or turn")
		if n := len(r.th.Frames("generate_response")); n != 0 {
			t.Fatalf("%d model turns started for untranscribed voice without Whisper, want 0", n)
		}
		replies := r.g.Frames(cmdRespond)
		if len(replies) != 1 {
			t.Fatalf("%d replies for voice without Whisper, want 1 clear notice", len(replies))
		}
		md, _ := replies[0].Body()["markdown"].(map[string]any)
		content, _ := md["content"].(string)
		if !strings.Contains(content, "收到语音但当前未配置语音转写") {
			t.Fatalf("voice notice = %q, want clear 未配置语音转写 feedback", content)
		}
	})
}
