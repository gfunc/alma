package wecom

// conn.go is the long connection: link is one enabled lifetime (it dials
// again whenever the connection drops, until the bot is stopped or
// replaced); session is one WebSocket connection — the subscription that
// authenticates it, the heartbeat that proves it, the frames it receives,
// and the queue that sends one frame at a time for each req_id and waits
// for its acknowledgement.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The protocol's commands (the Node SDK's WsCmd).
const (
	cmdSubscribe    = "aibot_subscribe"
	cmdPing         = "ping"
	cmdRespond      = "aibot_respond_msg"
	cmdSend         = "aibot_send_msg"
	cmdUploadInit   = "aibot_upload_media_init"
	cmdUploadChunk  = "aibot_upload_media_chunk"
	cmdUploadFinish = "aibot_upload_media_finish"
	cmdCallback     = "aibot_msg_callback"
	cmdEvent        = "aibot_event_callback"

	// eventKicked is the event the server sends the old connection just
	// before it drops it: a new connection has taken the bot over.
	eventKicked = "disconnected_event"
)

// The connection's limits (the Node SDK's defaults).
const (
	maxMissedHeartbeats = 2   // in a row: the link is dead
	queueMax            = 500 // frames waiting for one req_id
	backoffMax          = 30 * time.Second
)

// frame is one frame, both ways: {cmd, headers: {req_id}, body}. An answer
// (to the subscription, a heartbeat, a reply) has no cmd and carries
// errcode; a message or an event has cmd and body.
type frame struct {
	CMD     string       `json:"cmd,omitempty"`
	Headers frameHeaders `json:"headers"`
	Body    any          `json:"body,omitempty"`
	ErrCode int          `json:"errcode,omitempty"`
	ErrMsg  string       `json:"errmsg,omitempty"`
}

type frameHeaders struct {
	ReqID string `json:"req_id"`
}

// AckError is an answer the gateway refused (its errcode and errmsg, the
// errmsg without the secret should the gateway echo it).
type AckError struct {
	Code    int
	Message string
}

func (e *AckError) Error() string {
	return fmt.Sprintf("WeCom: %s (errcode %d)", e.Message, e.Code)
}

var (
	errClosed       = errorString("WeCom: the connection is closed")
	errAckTimeout   = errorString("WeCom: no acknowledgement in time")
	errNotConnected = errorString("WeCom: the bot is not connected")
	errKicked       = errorString("WeCom: replaced: another connection took this bot over")
	errDeadLink     = errorString("WeCom: two heartbeats went unanswered")
)

type errorString string

func (e errorString) Error() string { return string(e) }

// endKind is why a session ended.
type endKind int

const (
	endNet  endKind = iota // dropped, or the subscription went unanswered
	endAuth                // the subscription was refused
	endDead                // two heartbeats went unanswered
	endKick                // another connection took the bot over
)

// why is how run reports a session's end.
type why struct {
	kind endKind
	err  error
}

// newReqID is a request id: the command, the time in milliseconds, and
// eight hex digits (the SDK's generateReqId).
func newReqID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

// bucket is a chat's share of the limit every chat has, replies and
// sends together: the burst at once, then one frame every tick.
type bucket struct {
	tokens float64
	last   time.Time
}

// link is one enabled lifetime: the dial loop, the chat-to-thread bridge
// and the generation counter. Every dial bumps gen; what a session reports
// is dropped once its gen is no longer the current one or its lifetime is
// over, so a late event of an old connection never moves a newer one's
// state or dials again.
type link struct {
	s      *Service
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed when run returns
	inbox  chan *frame   // the messages pushed, one bridge goroutine

	mu        sync.Mutex
	set       Settings
	gen       uint64
	sess      *session
	waits     int // dials in a row that did not authenticate
	authFails int // subscriptions refused in a row
	rates     map[string]*bucket
	turns     *turnBook   // threads with a running turn
	seen      *msgCache   // message ids seen lately
	ws        threadsLink // the /ws/threads connection
}

func newLink(s *Service, set Settings) *link {
	ctx, cancel := context.WithCancel(context.Background())
	return &link{
		s: s, ctx: ctx, cancel: cancel, done: make(chan struct{}), inbox: make(chan *frame, 64),
		set: set, rates: map[string]*bucket{}, turns: &turnBook{}, seen: &msgCache{},
	}
}

func (l *link) settings() Settings {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.set
}

// setSettings replaces the policy the bridge reads (allowed senders,
// mention rule, model): none of it needs a new connection.
func (l *link) setSettings(set Settings) {
	l.mu.Lock()
	l.set = set
	l.mu.Unlock()
}

func (l *link) run() {
	defer close(l.done)
	go l.inboxLoop()
	go l.wsLoop()
	l.dialLoop()
}

// stop ends the lifetime and waits for its loop, so the next one starts
// with this one's connection closed.
func (l *link) stop() {
	l.cancel()
	l.mu.Lock()
	c := l.sess
	l.mu.Unlock()
	if c != nil {
		c.close()
	}
	select {
	case <-l.done:
	case <-time.After(5 * time.Second):
		l.s.logf("the connection's loop did not stop in time")
	}
	l.turns.detachAll()
}

func (l *link) dialLoop() {
	for l.ctx.Err() == nil {
		l.mu.Lock()
		l.gen++
		gen := l.gen
		l.mu.Unlock()
		c, err := l.dial(gen)
		if err != nil {
			if !l.retry(err) {
				return
			}
			continue
		}
		l.mu.Lock()
		l.sess = c
		l.mu.Unlock()
		w := c.run()
		l.mu.Lock()
		if l.sess == c {
			l.sess = nil
		}
		l.mu.Unlock()
		if !l.ended(gen, w) {
			return
		}
	}
}

func (l *link) dial(gen uint64) (*session, error) {
	dctx, cancel := context.WithTimeout(l.ctx, l.s.dialTimeout)
	ws, _, err := websocket.Dial(dctx, l.s.botURL(), nil)
	cancel()
	if err != nil {
		return nil, err
	}
	if l.ctx.Err() != nil {
		ws.CloseNow()
		return nil, l.ctx.Err()
	}
	ws.SetReadLimit(64 << 20)
	// The socket's own context: a stop cancels the lifetime first and
	// ends the session after, so the connection is closed by close alone,
	// close frame first (a read or a write on a cancelled context would
	// abort it).
	rctx, rcancel := context.WithCancel(context.Background())
	return &session{l: l, gen: gen, ws: ws, rctx: rctx, rcancel: rcancel,
		end: make(chan why, 1), done: make(chan struct{}),
		pending: map[string]*pendingAck{}, queues: map[string]*queue{}}, nil
}

// retry waits after a dial that failed; false once the lifetime is over.
func (l *link) retry(err error) bool {
	l.mu.Lock()
	l.waits++
	wait := backoffWait(l.s.cfg.Backoff, l.waits)
	timer := l.s.clock.After(wait)
	l.mu.Unlock()
	if !l.s.report(l, StateConnecting, err) {
		return false
	}
	select {
	case <-timer:
	case <-l.ctx.Done():
		return false
	}
	return true
}

// backoffWait is the n-th wait: base, doubling, to backoffMax at most.
func backoffWait(base time.Duration, n int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if n > 20 {
		n = 20
	}
	return min(base<<uint(n-1), backoffMax)
}

// ended is a connection of this lifetime reporting how it ended. False
// once its report is stale (a newer dial superseded it, or the lifetime
// is over) or when it was the last: replaced, or one refusal too many.
// The next wait is armed before the state is out, so whoever sees the
// state can let the wait elapse.
func (l *link) ended(gen uint64, w why) bool {
	if l.ctx.Err() != nil {
		return false
	}
	l.mu.Lock()
	if gen != l.gen {
		l.mu.Unlock()
		return false
	}
	l.waits++
	wait := backoffWait(l.s.cfg.Backoff, l.waits)
	last := w.kind == endKick
	if w.kind == endAuth {
		l.authFails++
		last = l.authFails >= l.s.maxAuthFails
	}
	var timer <-chan time.Time
	if !last {
		timer = l.s.clock.After(wait)
	}
	l.mu.Unlock()

	switch {
	case w.kind == endKick:
		l.s.report(l, StateReplaced, w.err)
	case last:
		l.s.report(l, StateError, w.err)
		l.s.failed(l)
	default:
		l.s.report(l, StateConnecting, w.err)
	}
	if last {
		return false
	}
	select {
	case <-timer:
	case <-l.ctx.Done():
		return false
	}
	return true
}

// authenticated is the connection's subscription taken: it is the
// service's connection from now on, and the dials before it are forgotten.
func (l *link) authenticated(gen uint64) {
	l.mu.Lock()
	if gen != l.gen {
		l.mu.Unlock()
		return
	}
	l.waits, l.authFails = 0, 0
	l.mu.Unlock()
	l.s.report(l, StateConnected, nil)
}

// takeToken is a frame's turn for a chat under its limit: ok at once, else
// the wait until one is due.
func (l *link) takeToken(chatID string) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.s.cfg.Now()
	b := l.rates[chatID]
	if b == nil {
		b = &bucket{tokens: float64(l.s.perChat.burst), last: now}
		l.rates[chatID] = b
	}
	tick := l.s.perChat.every
	b.tokens = min(float64(l.s.perChat.burst), b.tokens+float64(now.Sub(b.last))/float64(tick))
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return 0, true
	}
	return time.Duration((1 - b.tokens) * float64(tick)), false
}

// waitToken holds a frame back until the chat has a frame to spare.
func (l *link) waitToken(ctx context.Context, chatID string) error {
	for {
		wait, ok := l.takeToken(chatID)
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.ctx.Done():
			return errClosed
		case <-l.s.clock.After(wait):
		}
	}
}

// proactive sends a message of the bot's own to a chat (an aibot_send_msg
// with a req_id of its own), under the chat's limit.
func (l *link) proactive(ctx context.Context, c *session, chatID string, body map[string]any) (*frame, error) {
	if err := l.waitToken(ctx, chatID); err != nil {
		return nil, err
	}
	return c.request(ctx, newReqID(cmdSend), cmdSend, withChat(chatID, body))
}

// reply answers the message of reqID on its chat's limit.
func (l *link) reply(ctx context.Context, c *session, chatID, reqID string, body map[string]any) (*frame, error) {
	if err := l.waitToken(ctx, chatID); err != nil {
		return nil, err
	}
	return c.request(ctx, reqID, cmdRespond, body)
}

// withChat is a send's body: the chat first.
func withChat(chatID string, body map[string]any) map[string]any {
	out := make(map[string]any, len(body)+1)
	out["chatid"] = chatID
	for k, v := range body {
		out[k] = v
	}
	return out
}

// markdownBody is a markdown message.
func markdownBody(content string) map[string]any {
	return map[string]any{"msgtype": "markdown", "markdown": map[string]any{"content": content}}
}

// mediaBody is a file, image, voice or video message by its media id.
func mediaBody(kind, mediaID string) map[string]any {
	return map[string]any{"msgtype": kind, kind: map[string]any{"media_id": mediaID}}
}

// queue is one req_id's frames not sent yet, oldest first.
type queue struct {
	items []*queued
}

// queued is a frame waiting to go out and be answered.
type queued struct {
	raw []byte
	ch  chan answer
}

type answer struct {
	f   *frame
	err error
}

func (q *queued) resolve(a answer) {
	select {
	case q.ch <- a:
	default:
	}
}

// pendingAck is the frame on the wire for a req_id.
type pendingAck struct {
	item *queued
}

// session is one WebSocket connection.
type session struct {
	l       *link
	gen     uint64
	ws      *websocket.Conn
	rctx    context.Context // the socket's (see dial)
	rcancel context.CancelFunc

	end  chan why      // how a goroutine ended it, for run
	done chan struct{} // closed when it ended
	one  sync.Once

	mu      sync.Mutex
	pending map[string]*pendingAck
	queues  map[string]*queue
	missed  int // heartbeats in a row without an answer
}

// run subscribes and reads until the session ends, and says why. The
// reader starts first: the subscription's answer is a frame like any other.
func (c *session) run() why {
	defer c.close()
	tick := c.l.s.clock.After(c.l.s.heartbeatEvery)
	read := make(chan why, 1)
	go func() { read <- c.read() }()
	sub := make(chan *why, 1)
	go func() { sub <- c.subscribe() }()
	select {
	case w := <-read:
		return w // the connection ended first: that is why; close ends the subscription
	case w := <-sub:
		if w != nil {
			return *w
		}
	}
	c.l.authenticated(c.gen)
	go c.heartbeat(tick)
	return <-read
}

// subscribe authenticates the bot (an aibot_subscribe carrying its id and
// secret); nil once the gateway took it.
func (c *session) subscribe() *why {
	set := c.l.settings()
	_, err := c.request(c.l.ctx, newReqID(cmdSubscribe), cmdSubscribe,
		map[string]any{"bot_id": set.BotID, "secret": set.BotSecret})
	if err == nil {
		return nil
	}
	var ack *AckError
	if errors.As(err, &ack) {
		c.l.s.logf("subscription refused: %v", ack)
		return &why{kind: endAuth, err: ack}
	}
	return &why{kind: endNet, err: err}
}

func (c *session) read() why {
	for {
		_, raw, err := c.ws.Read(c.rctx)
		if err != nil {
			select {
			case w := <-c.end:
				return w
			default:
			}
			if c.l.ctx.Err() != nil {
				return why{kind: endNet, err: errClosed}
			}
			return why{kind: endNet, err: err}
		}
		var f frame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		if w, over := c.handle(&f); over {
			return w
		}
	}
}

// handle is one frame the connection took; over says it ends the session.
func (c *session) handle(f *frame) (w why, over bool) {
	id := f.Headers.ReqID
	switch f.CMD {
	case cmdCallback:
		select {
		case c.l.inbox <- f:
		case <-c.done:
		case <-c.l.ctx.Done():
		}
		return why{}, false
	case cmdEvent:
		if f.Body != nil && eventOf(f.Body) == eventKicked {
			// Another connection has the bot now: ours is about to be
			// dropped, and dialing again would only kick it back.
			c.l.s.logf("the gateway says another connection took the bot over")
			return why{kind: endKick, err: errKicked}, true
		}
		return why{}, false
	case "":
		if c.ack(f) {
			return why{}, false
		}
		switch {
		case strings.HasPrefix(id, cmdSubscribe):
			// The subscription's answer after request gave up on it.
		case strings.HasPrefix(id, cmdPing):
			c.mu.Lock()
			defer c.mu.Unlock()
			if f.ErrCode == 0 {
				c.missed = 0
			}
		}
		return why{}, false
	}
	c.l.s.logf("a frame without a known command: %q", f.CMD)
	return why{}, false
}

// eventOf is an event frame's eventtype ("" for none).
func eventOf(body any) string {
	m, _ := body.(map[string]any)
	ev, _ := m["event"].(map[string]any)
	t, _ := ev["eventtype"].(string)
	return t
}

// heartbeat sends a ping every interval; two in a row unanswered end the
// session (the socket is closed, so read returns).
func (c *session) heartbeat(tick <-chan time.Time) {
	every := c.l.s.heartbeatEvery
	for {
		select {
		case <-c.done:
			return
		case <-c.l.ctx.Done():
			return
		case <-tick:
		}
		next := c.l.s.clock.After(every)
		c.mu.Lock()
		dead := c.missed >= maxMissedHeartbeats
		if !dead {
			c.missed++
		}
		c.mu.Unlock()
		if dead {
			c.l.s.logf("%v: dialing again", errDeadLink)
			c.endWith(why{kind: endDead, err: errDeadLink})
			c.close()
			return
		}
		raw, err := json.Marshal(frame{CMD: cmdPing, Headers: frameHeaders{ReqID: newReqID(cmdPing)}})
		if err == nil {
			err = c.writeRaw(raw)
		}
		if err != nil {
			c.endWith(why{kind: endNet, err: err})
			c.close()
			return
		}
		tick = next
	}
}

func (c *session) endWith(w why) {
	select {
	case c.end <- w:
	default:
	}
}

// request queues a frame for reqID behind the ones before it and returns
// the gateway's answer (errAckTimeout when none comes for the frame on
// the wire).
func (c *session) request(ctx context.Context, reqID, cmd string, body any) (*frame, error) {
	raw, err := json.Marshal(frame{CMD: cmd, Headers: frameHeaders{ReqID: reqID}, Body: body})
	if err != nil {
		return nil, err
	}
	item := &queued{raw: raw, ch: make(chan answer, 1)}
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return nil, errClosed
	default:
	}
	q := c.queues[reqID]
	if q == nil {
		q = &queue{}
		c.queues[reqID] = q
	}
	if len(q.items) >= queueMax {
		c.mu.Unlock()
		return nil, fmt.Errorf("WeCom: %d frames already wait for %s", queueMax, reqID)
	}
	q.items = append(q.items, item)
	first := len(q.items) == 1
	c.mu.Unlock()
	if first {
		c.pump(reqID)
	}
	select {
	case a := <-item.ch:
		if a.err == nil && a.f.ErrCode != 0 {
			a.err = &AckError{Code: a.f.ErrCode, Message: c.l.s.redact(a.f.ErrMsg)}
		}
		return a.f, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, errClosed
	}
}

// pump puts the queue's first frame on the wire unless one is there
// already, and arms its timeout.
func (c *session) pump(reqID string) {
	c.mu.Lock()
	if c.pending[reqID] != nil {
		c.mu.Unlock()
		return
	}
	q := c.queues[reqID]
	if q == nil || len(q.items) == 0 {
		delete(c.queues, reqID)
		c.mu.Unlock()
		return
	}
	item := q.items[0]
	c.pending[reqID] = &pendingAck{item: item}
	c.mu.Unlock()
	go c.ackWait(reqID, item)
	if err := c.writeRaw(item.raw); err != nil {
		c.settle(reqID, item, answer{err: err})
	}
}

// ackWait gives the frame on the wire its ackTimeout to be answered.
func (c *session) ackWait(reqID string, item *queued) {
	select {
	case <-c.done:
		return
	case <-c.l.s.clock.After(c.l.s.ackTimeout):
	}
	c.settle(reqID, item, answer{err: errAckTimeout})
}

// ack settles the frame waiting for this answer, when there is one.
func (c *session) ack(f *frame) bool {
	c.mu.Lock()
	p := c.pending[f.Headers.ReqID]
	c.mu.Unlock()
	if p == nil {
		return false
	}
	c.settle(f.Headers.ReqID, p.item, answer{f: f})
	return true
}

// settle answers item, the frame on the wire for reqID (a stale timeout,
// or an answer the frame is no longer waiting for, changes nothing), and
// lets the next one go.
func (c *session) settle(reqID string, item *queued, a answer) {
	c.mu.Lock()
	p := c.pending[reqID]
	q := c.queues[reqID]
	if p == nil || p.item != item || q == nil || q.items[0] != item {
		c.mu.Unlock()
		return
	}
	delete(c.pending, reqID)
	q.items = q.items[1:]
	if len(q.items) == 0 {
		delete(c.queues, reqID)
	}
	c.mu.Unlock()
	item.resolve(a)
	c.pump(reqID)
}

func (c *session) writeRaw(raw []byte) error {
	wctx, cancel := context.WithTimeout(c.rctx, 10*time.Second)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageText, raw)
}

// close ends the session once: a close frame for the peer (for a second
// at most), the socket for sure, and every frame still waiting.
func (c *session) close() {
	c.one.Do(func() {
		close(c.done)
		closed := make(chan struct{})
		go func() {
			_ = c.ws.Close(websocket.StatusNormalClosure, "")
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(time.Second):
		}
		c.rcancel()
		c.ws.CloseNow()
		c.mu.Lock()
		defer c.mu.Unlock()
		for id, q := range c.queues {
			for _, item := range q.items {
				item.resolve(answer{err: errClosed})
			}
			delete(c.queues, id)
		}
		c.pending = map[string]*pendingAck{}
	})
}
