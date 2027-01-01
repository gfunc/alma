package wecom

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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

	r.apply(t)
	if d, _, _ := r.g.Stats(); d != 5 {
		t.Fatalf("dials = %d after the same settings, want 5", d)
	}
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

	r.fc.waitArmedFor(t, time.Second)
	r.fc.Advance(time.Second)
	r.waitState(t, StateConnected)
	if d, _, _ := r.g.Stats(); d != 2 {
		t.Fatalf("dials = %d, want 2", d)
	}
	if st := r.s.Status(); st.LastError != "" {
		t.Errorf("LastError = %q once reconnected, want empty", st.LastError)
	}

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
	for i := 0; i < 20; i++ {
		r.fc.Advance(30 * time.Second)
	}
	for i := 0; i < 5; i++ {
		r.apply(t)
	}
	if d, _, _ := r.g.Stats(); d != 1 {
		t.Fatalf("dials = %d while replaced, want 1", d)
	}
	if st := r.s.Status(); st.State != StateReplaced {
		t.Fatalf("state = %s after ApplySettings, want replaced", st.State)
	}

	if err := r.s.Reconnect(ctx); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
	if d, a, _ := r.g.Stats(); d != 2 || a != 1 {
		t.Fatalf("dials %d, authenticated %d; want 2, 1", d, a)
	}

	old.l.ended(old.gen, why{kind: endKick, err: errKicked})
	old.handle(&frame{CMD: cmdEvent, Headers: frameHeaders{ReqID: "ev-late"},
		Body: map[string]any{"event": map[string]any{"eventtype": eventKicked}}})
	old.close()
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

	r.g.SetCloseOnDial(false)
	r.fc.waitArmedFor(t, 8*time.Second)
	r.fc.Advance(8 * time.Second)
	r.waitState(t, StateConnected)
	r.g.Settle(cmdSubscribe)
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

func TestReplyQueueSendsOneAtATimeAndAbortsTaintedReqIDAfterTimeout(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	c := r.s.current()
	r.g.Hold(cmdRespond)
	ctx := context.Background()

	call := func(reqID, n string) chan error {
		ch := make(chan error, 1)
		go func() {
			_, err := c.request(ctx, reqID, cmdRespond, map[string]any{"n": n})
			ch <- err
		}()
		return ch
	}
	waitErr := func(ch chan error, what string) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
			return nil
		}
	}

	a := call("reqA", "a")
	r.g.WaitFrames(t, cmdRespond, 1)
	b := call("reqA", "b")
	waitForQueue(t, c, "reqA", 2)
	cc := call("reqA", "c")
	waitForQueue(t, c, "reqA", 3)
	if n := r.g.Count(cmdRespond); n != 1 {
		t.Fatalf("%d frames on the wire with the first unanswered, want 1", n)
	}

	x := call("reqB", "x")
	r.g.WaitFrames(t, cmdRespond, 2)

	r.g.Release(1)
	if err := waitErr(a, "a"); err != nil {
		t.Fatalf("a: %v", err)
	}
	r.g.Release(1)
	if err := waitErr(x, "x"); err != nil {
		t.Fatalf("x: %v", err)
	}
	waitFor(t, func() bool {
		for _, f := range r.g.Frames(cmdRespond) {
			if f.Str("n") == "b" {
				return true
			}
		}
		return false
	}, "b on the wire after a answered")

	r.fc.waitArmedFor(t, r.s.ackTimeout)
	r.fc.Advance(r.s.ackTimeout)
	if err := waitErr(b, "b timeout"); !errors.Is(err, errAckTimeout) {
		t.Fatalf("b: %v, want the ack timeout", err)
	}
	r.g.SetHold(cmdRespond, false)
	r.g.Release(20)

	if err := waitErr(cc, "c after b timeout"); err == nil {
		t.Fatal("c on timed-out reqA was reported successful instead of failing without a wire write")
	}
	if _, err := c.request(ctx, "reqA", cmdRespond, map[string]any{"n": "d-after-timeout"}); err == nil {
		t.Fatal("new request on tainted reqA succeeded after timeout")
	}
	if err := waitErr(call("reqB", "y-after-timeout"), "healthy reqB"); err != nil {
		t.Fatalf("healthy reqB failed after reqA timed out: %v", err)
	}
	for _, f := range r.g.Frames(cmdRespond) {
		if f.Str("n") == "c" || f.Str("n") == "d-after-timeout" {
			t.Fatalf("aborted frame %s was written to wire on timed-out reqA", f.Str("n"))
		}
	}
}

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
	if code := r.g.CloseStatus(); code != int(websocket.StatusNormalClosure) {
		t.Errorf("the gateway saw close status %d, want a normal close frame (%d)", code, websocket.StatusNormalClosure)
	}

	for i := 0; i < 20; i++ {
		r.fc.Advance(30 * time.Second)
	}
	r.setSettings(wecomJSON(map[string]any{"enabled": false}))
	r.apply(t)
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
	if r.s.link.settings().MentionOnly {
		t.Fatal("policy-only settings change was not applied")
	}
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

func TestBotWSDialSendsExactWebSocketKeyCasing(t *testing.T) {
	rawURL := newCaseSensitiveWSServer(t)

	t.Run("negative control plain dial gets 404", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, resp, err := websocket.Dial(ctx, rawURL, nil)
		if conn != nil {
			conn.CloseNow()
		}
		if err == nil {
			t.Fatal("plain websocket.Dial succeeded against case-sensitive server")
		}
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		if status != http.StatusNotFound {
			t.Fatalf("plain websocket.Dial status = %d, err = %v; want 404", status, err)
		}
	})

	t.Run("botWSDial succeeds", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := botWSDial(ctx, rawURL)
		if err != nil {
			t.Fatalf("botWSDial failed: %v", err)
		}
		if conn == nil {
			t.Fatal("botWSDial returned nil conn without error")
		}
		if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Errorf("close: %v", err)
		}
	})
}

func newCaseSensitiveWSServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveCaseSensitiveHandshake(conn)
		}
	}()

	return "ws://" + ln.Addr().String()
}

func serveCaseSensitiveHandshake(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	var block []byte
	chunk := make([]byte, 1024)
	for !bytes.Contains(block, []byte("\r\n\r\n")) {
		n, err := conn.Read(chunk)
		if n > 0 {
			block = append(block, chunk[:n]...)
			if len(block) > 64<<10 {
				return
			}
		}
		if err != nil {
			return
		}
	}

	if !bytes.Contains(block, []byte("Sec-WebSocket-Key:")) || bytes.Contains(block, []byte("Sec-Websocket-Key:")) {
		_, _ = io.WriteString(conn, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}

	var key string
	for _, line := range strings.Split(string(block), "\r\n") {
		if strings.HasPrefix(line, "Sec-WebSocket-Key:") {
			key = strings.TrimSpace(strings.TrimPrefix(line, "Sec-WebSocket-Key:"))
			break
		}
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")

	buf := make([]byte, 256)
	_, _ = conn.Read(buf)
	_, _ = conn.Write([]byte{0x88, 0x02, 0x03, 0xe8})
}
