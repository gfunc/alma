package wecom

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAuthSuccessConnects(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.apply(t)
	st := r.waitState(t, StateConnected)

	auth := r.g.WaitFrames(t, cmdSubscribe, 1)[0]
	if !strings.HasPrefix(auth.F.Headers.ReqID, "aibot_subscribe_") {
		t.Errorf("auth req_id = %q, want the aibot_subscribe_ prefix", auth.F.Headers.ReqID)
	}
	if auth.Str("bot_id") != testBot || auth.Str("secret") != testSecret {
		t.Errorf("auth body = %v, want bot_id %q and the secret", auth.Body(), testBot)
	}
	if st.LastError != "" {
		t.Errorf("LastError = %q, want empty", st.LastError)
	}
	if st.ConnectedAt == nil || !st.ConnectedAt.Equal(r.fc.Now()) {
		t.Errorf("ConnectedAt = %v, want the clock's now", st.ConnectedAt)
	}

	// A heartbeat every 30 s, and none before.
	r.g.Settle(cmdPing)
	if n := r.g.Count(cmdPing); n != 0 {
		t.Fatalf("%d heartbeats before 30 s, want none", n)
	}
	for i := 1; i <= 40; i++ {
		r.fc.Advance(30 * time.Second)
		pings := r.g.WaitFrames(t, cmdPing, i)
		if pings[i-1].F.Body != nil {
			t.Fatalf("heartbeat %d carries a body: %v", i, pings[i-1].F.Body)
		}
		if !strings.HasPrefix(pings[i-1].F.Headers.ReqID, "ping_") {
			t.Fatalf("heartbeat %d req_id = %q, want the ping_ prefix", i, pings[i-1].F.Headers.ReqID)
		}
	}
	// Twenty minutes of answered heartbeats, one connection throughout.
	if st := r.s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s after twenty minutes, want connected", st.State)
	}
	if d, a, m := r.g.Stats(); d != 1 || a != 1 || m != 1 {
		t.Fatalf("dials %d, authenticated %d, most at once %d; want 1, 1, 1", d, a, m)
	}
}

func TestAuthRefusedIsBoundedAndKeepsSecretOut(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.g.SetAuth(40001, "invalid secret "+testSecret)
	r.apply(t)

	// Five subscriptions, each after a wait that doubles: 1, 2, 4, 8 s.
	r.g.WaitFrames(t, cmdSubscribe, 1)
	for i := 2; i <= 5; i++ {
		delay := time.Duration(1<<(i-2)) * time.Second
		r.fc.waitArmedFor(t, delay)
		r.fc.Advance(delay)
		r.g.WaitFrames(t, cmdSubscribe, i)
	}
	r.waitState(t, StateError)
	r.g.Settle(cmdSubscribe)
	if d, a, _ := r.g.Stats(); d != 5 || a != 0 {
		t.Fatalf("dials %d, authenticated %d; want 5, 0", d, a)
	}

	st := r.s.Status()
	if !strings.Contains(st.LastError, "40001") {
		t.Errorf("LastError = %q, want the gateway's code", st.LastError)
	}
	if strings.Contains(st.LastError, testSecret) || strings.Contains(r.logs.String(), testSecret) {
		t.Errorf("the secret is in LastError %q or the logs:\n%s", st.LastError, r.logs.String())
	}

	// The settings that failed, applied again, start nothing.
	r.apply(t)
	time.Sleep(50 * time.Millisecond)
	if d, _, _ := r.g.Stats(); d != 5 {
		t.Fatalf("dials = %d after the same settings, want 5", d)
	}
	// A new secret does.
	r.g.SetAuth(0, "")
	r.setSettings(wecomJSON(map[string]any{"secret": "rotated-secret-value"}))
	r.apply(t)
	r.waitState(t, StateConnected)
	if d, _, _ := r.g.Stats(); d != 6 {
		t.Fatalf("dials = %d, want 6", d)
	}
}

func TestSingleConnectionUnderConcurrentRestarts(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_ = r.s.ApplySettings(ctx)
			} else {
				_ = r.s.Reconnect(ctx)
			}
		}(i)
	}
	wg.Wait()
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
	if _, a, m := r.g.Stats(); a != 1 || m != 1 {
		t.Fatalf("authenticated now %d, most at once %d; want 1, 1", a, m)
	}
	if err := r.s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	r.waitState(t, StateStopped)
	waitFor(t, func() bool { _, a, _ := r.g.Stats(); return a == 0 }, "the gateway to see the close")
}

func TestHeartbeatMissedTwiceReconnects(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.SetDropPings(true)

	// Two heartbeats go unanswered; the third tick finds the link dead.
	for i := 1; i <= 2; i++ {
		r.fc.Advance(30 * time.Second)
		r.g.WaitFrames(t, cmdPing, i)
	}
	r.fc.Advance(30 * time.Second)
	st := r.waitState(t, StateConnecting)
	r.g.Settle(cmdPing)
	if n := r.g.Count(cmdPing); n != 2 {
		t.Fatalf("%d heartbeats, want 2", n)
	}
	if st.LastError == "" {
		t.Errorf("LastError is empty on a dead link")
	}

	// Back on its own after the 1 s backoff.
	r.fc.waitArmedFor(t, time.Second)
	r.fc.Advance(time.Second)
	r.waitState(t, StateConnected)
	if d, _, _ := r.g.Stats(); d != 2 {
		t.Fatalf("dials = %d, want 2", d)
	}
	if st := r.s.Status(); st.LastError != "" {
		t.Errorf("LastError = %q once reconnected, want empty", st.LastError)
	}

	// Answered again: ten more minutes, no third dial.
	r.g.SetDropPings(false)
	for i := 1; i <= 20; i++ {
		r.fc.Advance(30 * time.Second)
		r.g.WaitFrames(t, cmdPing, 2+i)
	}
	if d, _, _ := r.g.Stats(); d != 2 {
		t.Fatalf("dials = %d after ten answered minutes, want 2", d)
	}
	r.waitState(t, StateConnected)
}

func TestKickLeavesReplacedUntilManualReconnect(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	old := r.s.current()
	if old == nil {
		t.Fatal("no session while connected")
	}
	ctx := context.Background()

	r.g.Kick(t)
	st := r.waitState(t, StateReplaced)
	if !strings.Contains(strings.ToLower(st.LastError), "replaced") {
		t.Errorf("LastError = %q, want it to say the bot was replaced", st.LastError)
	}
	// Ten minutes and five settings applications dial nothing.
	for i := 0; i < 20; i++ {
		r.fc.Advance(30 * time.Second)
	}
	for i := 0; i < 5; i++ {
		r.apply(t)
	}
	time.Sleep(50 * time.Millisecond)
	if d, _, _ := r.g.Stats(); d != 1 {
		t.Fatalf("dials = %d while replaced, want 1", d)
	}
	if st := r.s.Status(); st.State != StateReplaced {
		t.Fatalf("state = %s after ApplySettings, want replaced", st.State)
	}

	// The manual reconnect is the way back.
	if err := r.s.Reconnect(ctx); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
	if d, a, _ := r.g.Stats(); d != 2 || a != 1 {
		t.Fatalf("dials %d, authenticated %d; want 2, 1", d, a)
	}

	// The old connection's late events (its kick reported again, a second
	// close, a frame it never got to) leave the new one alone.
	old.l.ended(old.gen, why{kind: endKick, err: errKicked})
	old.handle(&frame{CMD: cmdEvent, Headers: frameHeaders{ReqID: "ev-late"},
		Body: map[string]any{"event": map[string]any{"eventtype": eventKicked}}})
	old.close()
	time.Sleep(50 * time.Millisecond)
	if st := r.s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s after the old connection's late events, want connected", st.State)
	}
	if d, a, _ := r.g.Stats(); d != 2 || a != 1 {
		t.Fatalf("dials %d, authenticated %d after the stale events; want 2, 1", d, a)
	}
}

func TestDialsThatNeverAuthenticateBackOff(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.g.SetCloseOnDial(true)
	r.apply(t)

	// Dials at 0, 1, 3 and 7 s: the wait doubles from 1 s.
	for i := 0; i < 4; i++ {
		if i > 0 {
			r.fc.waitArmedFor(t, time.Duration(1<<(i-1))*time.Second)
			r.fc.Advance(time.Duration(1<<(i-1)) * time.Second)
		}
		waitFor(t, func() bool { d, _, _ := r.g.Stats(); return d == i+1 }, "the next dial")
		r.g.Settle(cmdSubscribe)
		if d, _, _ := r.g.Stats(); d != i+1 {
			t.Fatalf("dials = %d, want %d", d, i+1)
		}
	}
	st := r.waitState(t, StateConnecting)
	if st.LastError == "" {
		t.Errorf("LastError is empty while the dials fail")
	}

	// A dial that gets through is connected, and the next drop waits 1 s.
	r.g.SetCloseOnDial(false)
	r.fc.waitArmedFor(t, 8*time.Second)
	r.fc.Advance(8 * time.Second)
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
	// This dial's generation goes stale once it is dropped and a newer
	// dial is up: its report is dropped by its own lifetime.
	stale := r.s.current()
	if stale == nil {
		t.Fatal("no session while connected")
	}
	r.g.Drop()
	r.waitState(t, StateConnecting)
	r.fc.waitArmedFor(t, time.Second)
	r.fc.Advance(time.Second)
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
	if d, a, _ := r.g.Stats(); d != 6 || a != 1 {
		t.Fatalf("dials %d, authenticated %d; want 6, 1", d, a)
	}
	if stale.l.ended(stale.gen, why{kind: endKick, err: errKicked}) {
		t.Fatal("a stale generation's report was taken")
	}
	if st := r.s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s after the stale report, want connected", st.State)
	}
	if d, _, _ := r.g.Stats(); d != 6 {
		t.Fatalf("dials = %d after the stale report, want 6", d)
	}
}

func TestReplyQueueSendsOneAtATimeAndMovesOnAfterATimeout(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	c := r.s.current()
	r.g.Hold(cmdRespond)
	ctx := context.Background()

	type result struct {
		err error
	}
	call := func(reqID, n string) chan result {
		ch := make(chan result, 1)
		go func() {
			_, err := c.request(ctx, reqID, cmdRespond, map[string]any{"n": n})
			ch <- result{err}
		}()
		return ch
	}
	// Nothing comes back before the gateway has the first frame.
	a := call("reqA", "a")
	r.g.WaitFrames(t, cmdRespond, 1)
	b := call("reqA", "b")
	waitForQueue(t, c, "reqA", 2)
	cc := call("reqA", "c")
	waitForQueue(t, c, "reqA", 3)
	time.Sleep(40 * time.Millisecond)
	if n := r.g.Count(cmdRespond); n != 1 {
		t.Fatalf("%d frames on the wire with the first unanswered, want 1", n)
	}

	// Another req_id is a queue of its own.
	x := call("reqB", "x")
	frames := r.g.WaitFrames(t, cmdRespond, 2)
	if frames[1].Str("n") != "x" {
		t.Fatalf("second frame = %q, want x of reqB", frames[1].Str("n"))
	}

	// The answers come in the order the frames did; the first lets the
	// second of reqA go.
	r.g.Release(1)
	if err := (<-a).err; err != nil {
		t.Fatalf("a: %v", err)
	}
	r.g.Release(1)
	if err := (<-x).err; err != nil {
		t.Fatalf("reqB: %v", err)
	}
	frames = r.g.WaitFrames(t, cmdRespond, 3)
	if frames[2].Str("n") != "b" {
		var ns []string
		for _, f := range r.g.Frames(cmdRespond) {
			ns = append(ns, f.Str("n")+"("+f.F.Headers.ReqID+")")
		}
		t.Fatalf("third frame = %q, want b; frames so far %v", frames[2].Str("n"), ns)
	}

	// No answer for it: 5 s later the queue has moved on to the third.
	r.g.Settle(cmdRespond)
	r.fc.Advance(5 * time.Second)
	frames = r.g.WaitFrames(t, cmdRespond, 4)
	if frames[3].Str("n") != "c" {
		t.Fatalf("fourth frame = %q, want c", frames[3].Str("n"))
	}
	if err := (<-b).err; !errors.Is(err, errAckTimeout) {
		t.Fatalf("b: %v, want the ack timeout", err)
	}
	r.g.Release(10)
	<-cc
	var order []string
	for _, f := range r.g.Frames(cmdRespond) {
		order = append(order, f.Str("n"))
	}
	if got := strings.Join(order, ""); got != "axbc" {
		t.Fatalf("frames went out as %q, want axbc", got)
	}
}

// waitForQueue waits until n frames of reqID are queued, in the order the
// test asked for them.
func waitForQueue(t *testing.T, c *session, reqID string, n int) int {
	t.Helper()
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.queues[reqID] != nil && len(c.queues[reqID].items) >= n
	}, fmt.Sprintf("%d frames queued for %s", n, reqID))
	return n
}

func TestCloseStopsAndDisabledStaysStopped(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	ctx := context.Background()
	if err := r.s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st := r.waitState(t, StateStopped)
	if st.LastError != "" || st.ConnectedAt != nil {
		t.Errorf("stopped status = %+v, want no error and no connectedAt", st)
	}
	waitFor(t, func() bool { _, a, _ := r.g.Stats(); return a == 0 }, "the gateway to see the close")
	// Closed as a WebSocket should be: a close frame, then the socket.
	if code := r.g.CloseStatus(); code != int(websocket.StatusNormalClosure) {
		t.Errorf("the gateway saw close status %d, want a normal close frame (%d)", code, websocket.StatusNormalClosure)
	}

	for i := 0; i < 20; i++ {
		r.fc.Advance(30 * time.Second)
	}
	r.setSettings(wecomJSON(map[string]any{"enabled": false}))
	r.apply(t)
	time.Sleep(30 * time.Millisecond)
	if d, _, _ := r.g.Stats(); d != 1 {
		t.Fatalf("dials = %d after Close and disabled settings, want 1", d)
	}
	if n := r.g.Count(cmdPing); n != 0 {
		t.Fatalf("%d heartbeats after Close, want none", n)
	}
	r.waitState(t, StateStopped)
}

func TestApplySettingsRestartsOnlyWhenTheConnectionSettingsChange(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)

	r.setSettings(wecomJSON(map[string]any{"mentionOnly": false}))
	r.apply(t)
	time.Sleep(50 * time.Millisecond)
	if d, _, _ := r.g.Stats(); d != 1 {
		t.Fatalf("dials = %d after a policy-only change, want 1", d)
	}
	r.waitState(t, StateConnected)

	r.setSettings(wecomJSON(map[string]any{"mentionOnly": false, "secret": "rotated-secret-value"}))
	r.apply(t)
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
	if d, a, m := r.g.Stats(); d != 2 || a != 1 || m != 1 {
		t.Fatalf("dials %d, authenticated %d, most %d after a new secret; want 2, 1, 1", d, a, m)
	}
	auth := r.g.Frames(cmdSubscribe)[1]
	if auth.Str("secret") != "rotated-secret-value" {
		t.Fatalf("the second subscription still carries the old secret")
	}
}

func TestEnabledWithoutCredentialsIsAnErrorAndDialsNothing(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(map[string]any{"botId": "", "secret": ""})))
	err := r.s.ApplySettings(context.Background())
	if err == nil || !strings.Contains(err.Error(), "botId") {
		t.Fatalf("ApplySettings = %v, want an error naming botId", err)
	}
	r.waitState(t, StateStopped)
	if d, _, _ := r.g.Stats(); d != 0 {
		t.Fatalf("dials = %d without credentials, want 0", d)
	}
}
