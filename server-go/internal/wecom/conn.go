package wecom

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/internal/jsonx"
)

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

	eventKicked = "disconnected_event"
)

// The connection's limits (the Node SDK's defaults).
const (
	maxMissedHeartbeats = 2
	queueMax            = 500
	backoffMax          = 30 * time.Second
)

// frame is one frame, both ways: {cmd, headers: {req_id}, body}. An answer
// (to the subscription, a heartbeat, a reply) has no cmd and carries
// errcode; a message or an event has cmd and body.
type frame struct {
	CMD     string       `json:"cmd,omitempty"`
	Headers frameHeaders `json:"headers"`
	Body    any          `json:"body,omitempty"`
	ErrCode *int         `json:"errcode,omitempty"`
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
	errClosed         = errorString("WeCom: the connection is closed")
	errAckTimeout     = errorString("WeCom: no acknowledgement in time")
	errNotConnected   = errorString("WeCom: the bot is not connected")
	errKicked         = errorString("WeCom: replaced: another connection took this bot over")
	errDeadLink       = errorString("WeCom: two heartbeats went unanswered")
	errReqIDTainted   = errorString("WeCom: an earlier frame on this req_id was not acknowledged; refusing to reuse req_id")
	errMissingErrCode = errorString("WeCom: the gateway's answer has no errcode field")
)

type errorString string

func (e errorString) Error() string { return string(e) }

type endKind int

const (
	endNet endKind = iota
	endAuth
	endDead
	endKick
)

type why struct {
	kind endKind
	err  error
}

func newReqID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

type link struct {
	s      *Service
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	inbox  chan *frame

	mu        sync.Mutex
	set       Settings
	gen       uint64
	sess      *session
	waits     int
	authFails int
	rates     map[string][]time.Time
	turns     *turnBook
	seen      *msgCache
	history   *groupLedger
	ws        threadsLink

	mapMu     sync.Mutex
	wsEvents  chan *jsonx.Object
	subMu     sync.Mutex
	subs      map[string]*submission
	pendMu    sync.Mutex
	pending   []*pendingDelivery
	pendGen   uint64
	flushMu   sync.Mutex
	delivMu   sync.Mutex
	delivered map[string]bool
	delivOrd  []string
	srMu      sync.Mutex
	steerAt   map[string]time.Time
	warnMu    sync.Mutex
	warnAt    time.Time
}

func newLink(s *Service, set Settings) *link {
	ctx, cancel := context.WithCancel(context.Background())
	return &link{
		s: s, ctx: ctx, cancel: cancel, done: make(chan struct{}), inbox: make(chan *frame, 64),
		set: set, rates: map[string][]time.Time{}, turns: &turnBook{}, seen: &msgCache{}, history: newGroupLedger(s.cfg.Now),
		wsEvents: make(chan *jsonx.Object, 1024), subs: map[string]*submission{},
		delivered: map[string]bool{}, steerAt: map[string]time.Time{},
	}
}

func (l *link) settings() Settings {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.set
}

func (l *link) setSettings(set Settings) {
	l.mu.Lock()
	l.set = set
	l.mu.Unlock()
}

func (l *link) run() {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); l.inboxLoop() }()
	go func() { defer wg.Done(); l.wsLoop() }()
	go func() { defer wg.Done(); l.wsEventsLoop() }()
	l.dialLoop()
	l.cancel()
	wg.Wait()
	close(l.done)
}

func (l *link) stopContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	l.cancel()
	l.clearPending()
	l.mu.Lock()
	c := l.sess
	l.mu.Unlock()
	if c != nil {
		go c.close()
	}
	var out error
	select {
	case <-l.done:
	case <-ctx.Done():
		out = ctx.Err()
	case <-time.After(5 * time.Second):
		l.s.logf("the connection's loop did not stop in time")
		if ctx.Err() != nil {
			out = ctx.Err()
		} else {
			out = errors.New("WeCom: connection stop timed out")
		}
	}
	l.turns.detachAll()
	if out != nil {
		return out
	}
	return ctx.Err()
}

func (l *link) noteOverload(format string, args ...any) {
	l.warnMu.Lock()
	now := time.Now()
	if now.Sub(l.warnAt) < 5*time.Second {
		l.warnMu.Unlock()
		return
	}
	l.warnAt = now
	l.warnMu.Unlock()
	l.s.logf(format, args...)
}

func (l *link) dialLoop() {
	for l.ctx.Err() == nil {
		l.mu.Lock()
		if l.ctx.Err() != nil {
			l.mu.Unlock()
			return
		}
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
		if l.ctx.Err() != nil {
			l.mu.Unlock()
			c.ws.CloseNow()
			return
		}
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

// Tencent's gateway matches Sec-WebSocket-Key case-sensitively and 404s canonical Sec-Websocket-Key.
var wsExactHeaderNames = [...][2]string{
	{"Sec-Websocket-Key", "Sec-WebSocket-Key"},
	{"Sec-Websocket-Version", "Sec-WebSocket-Version"},
	{"Sec-Websocket-Extensions", "Sec-WebSocket-Extensions"},
}

type casePreservingTransport struct {
	base http.RoundTripper
}

func (t casePreservingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	for _, pair := range wsExactHeaderNames {
		if vals, ok := clone.Header[pair[0]]; ok {
			delete(clone.Header, pair[0])
			clone.Header[pair[1]] = vals
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func botWSDial(ctx context.Context, rawURL string) (*websocket.Conn, error) {
	ws, _, err := websocket.Dial(ctx, rawURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: casePreservingTransport{base: http.DefaultTransport}},
	})
	return ws, err
}

func (l *link) dial(gen uint64) (*session, error) {
	dctx, cancel := context.WithTimeout(l.ctx, l.s.dialTimeout)
	ws, err := botWSDial(dctx, l.s.botURL())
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
		pending: map[string]*pendingAck{}, queues: map[string]*queue{}, tainted: map[string]bool{}}, nil
}

func (l *link) retry(err error) bool {
	if l.ctx.Err() != nil {
		return false
	}
	l.mu.Lock()
	if l.ctx.Err() != nil {
		l.mu.Unlock()
		return false
	}
	l.waits++
	wait := backoffWait(l.s.cfg.Backoff, l.waits)
	timer := l.s.clock.After(wait)
	l.mu.Unlock()
	if !l.s.report(l, StateConnecting, err) {
		return false
	}
	select {
	case <-timer:
		return true
	case <-l.ctx.Done():
		return false
	}
}

func backoffWait(base time.Duration, n int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if n > 20 {
		n = 20
	}
	return min(base<<uint(n-1), backoffMax)
}

func (l *link) ended(gen uint64, w why) bool {
	l.mu.Lock()
	if l.ctx.Err() != nil || gen != l.gen {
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
		l.clearPending()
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
		return true
	case <-l.ctx.Done():
		return false
	}
}

func (l *link) authenticated(gen uint64) {
	l.mu.Lock()
	if gen != l.gen || l.ctx.Err() != nil {
		l.mu.Unlock()
		return
	}
	l.waits, l.authFails = 0, 0
	l.mu.Unlock()
	if l.s.report(l, StateConnected, nil) {
		go l.flushPending()
	}
}

// waitToken reserves a send slot in both sliding windows of the chat:
// perMin within any 60 s and perHour within any hour. Timestamps are recorded
// only when a slot is granted (right before the socket write) and never on a
// cancelled context.
func (l *link) waitToken(ctx context.Context, chatID string) error {
	perMin, perHour := l.s.perChat.perMin, l.s.perChat.perHour
	if perMin <= 0 {
		perMin = 30
	}
	if perHour <= 0 {
		perHour = 1000
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if l.ctx.Err() != nil {
			return errClosed
		}
		l.mu.Lock()
		now := l.s.clock.Now()
		stamps := l.rates[chatID]
		hourAgo := now.Add(-time.Hour)
		kept := make([]time.Time, 0, len(stamps)+1)
		for _, ts := range stamps {
			if ts.After(hourAgo) {
				kept = append(kept, ts)
			}
		}
		minAgo := now.Add(-time.Minute)
		minStart := len(kept)
		for i := len(kept) - 1; i >= 0; i-- {
			if kept[i].After(minAgo) {
				minStart = i
			} else {
				break
			}
		}
		minCount := len(kept) - minStart
		var wait time.Duration
		if minCount >= perMin {
			oldestMin := kept[minStart+(minCount-perMin)]
			wait = oldestMin.Add(time.Minute).Sub(now)
		}
		if len(kept) >= perHour {
			oldestHr := kept[len(kept)-perHour]
			if w := oldestHr.Add(time.Hour).Sub(now); w > wait {
				wait = w
			}
		}
		if wait <= 0 {
			l.rates[chatID] = append(kept, now)
			l.mu.Unlock()
			return nil
		}
		l.rates[chatID] = kept
		l.mu.Unlock()

		timer := l.s.clock.After(wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.ctx.Done():
			return errClosed
		case <-timer:
		}
	}
}

func (l *link) proactive(ctx context.Context, c *session, chatID string, body map[string]any) (*frame, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || !c.isAuthed() || c.closed() {
		return nil, errNotConnected
	}
	return c.request(ctx, newReqID(cmdSend), cmdSend, withChat(chatID, body), chatID)
}

func (l *link) reply(ctx context.Context, c *session, chatID, reqID string, body map[string]any) (*frame, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || !c.isAuthed() || c.closed() {
		return nil, errNotConnected
	}
	return c.request(ctx, reqID, cmdRespond, body, chatID)
}

func withChat(chatID string, body map[string]any) map[string]any {
	out := make(map[string]any, len(body)+1)
	out["chatid"] = chatID
	for k, v := range body {
		out[k] = v
	}
	return out
}

func markdownBody(content string) map[string]any {
	return map[string]any{"msgtype": "markdown", "markdown": map[string]any{"content": content}}
}

func mediaBody(kind, mediaID string) map[string]any {
	return map[string]any{"msgtype": kind, kind: map[string]any{"media_id": mediaID}}
}

type queue struct {
	items []*queued
}

type queued struct {
	raw     []byte
	ch      chan answer
	ctx     context.Context
	rateKey string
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

type pendingAck struct {
	item *queued
	stop chan struct{}
}

type session struct {
	l       *link
	gen     uint64
	ws      *websocket.Conn
	rctx    context.Context
	rcancel context.CancelFunc

	end  chan why
	done chan struct{}
	one  sync.Once
	wg   sync.WaitGroup

	mu      sync.Mutex
	pending map[string]*pendingAck
	queues  map[string]*queue
	tainted map[string]bool
	authed  bool
	missed  int
}

func (c *session) isAuthed() bool {
	if c.closed() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.authed
}

func (c *session) run() (w why) {
	defer func() {
		c.close()
		c.wg.Wait()
	}()
	if c.l.ctx.Err() != nil {
		return why{kind: endNet, err: errClosed}
	}
	tick := c.l.s.clock.After(c.l.s.heartbeatEvery)
	read := make(chan why, 1)
	c.wg.Add(1)
	go func() { defer c.wg.Done(); read <- c.read() }()
	sub := make(chan *why, 1)
	go func() { sub <- c.subscribe() }()
	select {
	case w := <-read:
		return w
	case w := <-sub:
		if w != nil {
			return *w
		}
	}
	if c.l.ctx.Err() != nil || c.closed() {
		return why{kind: endNet, err: errClosed}
	}
	c.mu.Lock()
	c.authed = true
	c.mu.Unlock()
	c.l.authenticated(c.gen)
	c.wg.Add(1)
	go func() { defer c.wg.Done(); c.heartbeat(tick) }()
	return <-read
}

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

func (c *session) handle(f *frame) (w why, over bool) {
	id := f.Headers.ReqID
	switch f.CMD {
	case cmdCallback:
		// Reader never blocks on a full inbox: drop the oldest undispatched
		// callback to make room, and keep reading acks, pings and kicks.
		select {
		case c.l.inbox <- f:
		default:
			select {
			case <-c.l.inbox:
			default:
			}
			select {
			case c.l.inbox <- f:
			default:
			}
			c.l.noteOverload("WeCom: message queue full; dropped an older undispatched callback under overload")
		}
		return why{}, false
	case cmdEvent:
		if f.Body != nil && eventOf(f.Body) == eventKicked {
			c.l.s.logf("the gateway says another connection took the bot over")
			return why{kind: endKick, err: errKicked}, true
		}
		return why{}, false
	case "":
		if strings.HasPrefix(id, cmdPing) {
			if f.ErrCode != nil && *f.ErrCode == 0 {
				c.mu.Lock()
				c.missed = 0
				c.mu.Unlock()
			} else {
				c.l.s.logf("heartbeat ack %s without errcode 0: not counted as alive", id)
			}
			return why{}, false
		}
		if strings.HasPrefix(id, cmdSubscribe) {
			if f.ErrCode != nil && *f.ErrCode == 0 {
				c.mu.Lock()
				c.authed = true
				c.mu.Unlock()
			}
			c.ack(f)
			return why{}, false
		}
		if c.ack(f) {
			return why{}, false
		}
		c.l.s.logf("ignoring a stale or unmatched ack for req_id %s", id)
		return why{}, false
	}
	c.l.s.logf("a frame without a known command: %q", f.CMD)
	return why{}, false
}

func eventOf(body any) string {
	m, _ := body.(map[string]any)
	ev, _ := m["event"].(map[string]any)
	t, _ := ev["eventtype"].(string)
	return t
}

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
		if c.closed() || c.l.ctx.Err() != nil {
			return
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

func (c *session) request(ctx context.Context, reqID, cmd string, body any, rateKey ...string) (*frame, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(frame{CMD: cmd, Headers: frameHeaders{ReqID: reqID}, Body: body})
	if err != nil {
		return nil, err
	}
	rk := ""
	if len(rateKey) > 0 {
		rk = rateKey[0]
	}
	item := &queued{raw: raw, ch: make(chan answer, 1), ctx: ctx, rateKey: rk}
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return nil, errClosed
	default:
	}
	if cmd != cmdSubscribe && !c.authed {
		c.mu.Unlock()
		return nil, errNotConnected
	}
	if c.tainted[reqID] {
		c.mu.Unlock()
		return nil, errReqIDTainted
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
		if a.err != nil {
			return a.f, a.err
		}
		if a.f == nil || a.f.ErrCode == nil {
			return a.f, errMissingErrCode
		}
		if *a.f.ErrCode != 0 {
			return a.f, &AckError{Code: *a.f.ErrCode, Message: c.l.s.redact(a.f.ErrMsg)}
		}
		return a.f, nil
	case <-ctx.Done():
		c.dropIfQueued(reqID, item)
		return nil, ctx.Err()
	case <-c.done:
		return nil, errClosed
	case <-c.l.ctx.Done():
		return nil, errClosed
	}
}

func (c *session) dropIfQueued(reqID string, item *queued) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending[reqID]
	if p != nil && p.item == item {
		return // already on the wire; its ack is handled by the session
	}
	q := c.queues[reqID]
	if q == nil {
		return
	}
	for i, it := range q.items {
		if it == item {
			q.items = append(q.items[:i], q.items[i+1:]...)
			break
		}
	}
	if len(q.items) == 0 {
		delete(c.queues, reqID)
	}
}

func (c *session) pump(reqID string) {
	var dropped []*queued
	c.mu.Lock()
	if c.pending[reqID] != nil || c.tainted[reqID] {
		if c.tainted[reqID] {
			if q := c.queues[reqID]; q != nil {
				items := append([]*queued(nil), q.items...)
				delete(c.queues, reqID)
				c.mu.Unlock()
				for _, it := range items {
					it.resolve(answer{err: errReqIDTainted})
				}
				return
			}
		}
		c.mu.Unlock()
		return
	}
	q := c.queues[reqID]
	for q != nil && len(q.items) > 0 && q.items[0].ctx.Err() != nil {
		dropped = append(dropped, q.items[0])
		q.items = q.items[1:]
	}
	if q == nil || len(q.items) == 0 {
		delete(c.queues, reqID)
		c.mu.Unlock()
		for _, d := range dropped {
			d.resolve(answer{err: context.Canceled})
		}
		return
	}
	item := q.items[0]
	p := &pendingAck{item: item, stop: make(chan struct{})}
	c.pending[reqID] = p
	c.mu.Unlock()
	for _, d := range dropped {
		d.resolve(answer{err: context.Canceled})
	}
	go c.writeItem(reqID, p)
}

func (c *session) writeItem(reqID string, p *pendingAck) {
	item := p.item
	if item.rateKey != "" {
		if err := c.l.waitToken(item.ctx, item.rateKey); err != nil {
			c.settleWrite(reqID, p, answer{err: err}, c.l.ctx.Err() == nil && !c.closed())
			return
		}
	}
	if err := item.ctx.Err(); err != nil {
		c.settleWrite(reqID, p, answer{err: err}, !c.closed())
		return
	}
	if c.closed() {
		c.settleWrite(reqID, p, answer{err: errClosed}, false)
		return
	}
	if err := c.writeRaw(item.raw); err != nil {
		c.settleWrite(reqID, p, answer{err: err}, false)
		c.endWith(why{kind: endNet, err: err})
		c.close()
		return
	}
	c.mu.Lock()
	alive := c.pending[reqID] == p
	c.mu.Unlock()
	if alive {
		// Ack timer starts only after the socket write completed.
		go c.ackWait(reqID, p)
	}
}

func (c *session) ackWait(reqID string, p *pendingAck) {
	timer := c.l.s.clock.After(c.l.s.ackTimeout)
	select {
	case <-c.done:
		return
	case <-p.stop:
		return
	case <-timer:
	}
	c.timeoutAck(reqID, p)
}

func (c *session) timeoutAck(reqID string, p *pendingAck) {
	c.mu.Lock()
	if c.pending[reqID] != p {
		c.mu.Unlock()
		return
	}
	delete(c.pending, reqID)
	close(p.stop)
	c.tainted[reqID] = true
	var aborted []*queued
	if q := c.queues[reqID]; q != nil {
		aborted = append(aborted, q.items...)
		delete(c.queues, reqID)
	}
	c.mu.Unlock()

	p.item.resolve(answer{err: errAckTimeout})
	for _, it := range aborted {
		if it != p.item {
			it.resolve(answer{err: errReqIDTainted})
		}
	}
	c.l.s.logf("ack timed out for req_id %s: aborted %d queued frames on that req_id; use fresh req_id", reqID, max(0, len(aborted)-1))
}

func (c *session) settleWrite(reqID string, p *pendingAck, a answer, next bool) {
	c.mu.Lock()
	if c.pending[reqID] != p {
		c.mu.Unlock()
		return
	}
	delete(c.pending, reqID)
	close(p.stop)
	if q := c.queues[reqID]; q != nil {
		for i, it := range q.items {
			if it == p.item {
				q.items = append(q.items[:i], q.items[i+1:]...)
				break
			}
		}
		if len(q.items) == 0 {
			delete(c.queues, reqID)
		}
	}
	c.mu.Unlock()
	p.item.resolve(a)
	if next {
		c.pump(reqID)
	}
}

func (c *session) ack(f *frame) bool {
	reqID := f.Headers.ReqID
	c.mu.Lock()
	p := c.pending[reqID]
	if p == nil {
		c.mu.Unlock()
		return false
	}
	delete(c.pending, reqID)
	close(p.stop)
	if q := c.queues[reqID]; q != nil {
		for i, it := range q.items {
			if it == p.item {
				q.items = append(q.items[:i], q.items[i+1:]...)
				break
			}
		}
		if len(q.items) == 0 {
			delete(c.queues, reqID)
		}
	}
	c.mu.Unlock()
	p.item.resolve(answer{f: f})
	c.pump(reqID)
	return true
}

func (c *session) writeRaw(raw []byte) error {
	wctx, cancel := context.WithTimeout(c.rctx, 10*time.Second)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageText, raw)
}

func (c *session) close() {
	c.one.Do(func() {
		close(c.done)
		c.mu.Lock()
		c.authed = false
		var items []*queued
		for id, p := range c.pending {
			close(p.stop)
			delete(c.pending, id)
		}
		for id, q := range c.queues {
			items = append(items, q.items...)
			delete(c.queues, id)
		}
		c.mu.Unlock()
		for _, it := range items {
			it.resolve(answer{err: errClosed})
		}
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
	})
}
