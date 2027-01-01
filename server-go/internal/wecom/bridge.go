package wecom

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/internal/chanbind"
	"github.com/yetone/alma/server-go/internal/channelcontinue"
	"github.com/yetone/alma/server-go/internal/chanops"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/lazyre"
	"github.com/yetone/alma/server-go/internal/nooutput"
	"github.com/yetone/alma/server-go/internal/threadshttp"
)

const (
	turnMax     = 60 * time.Minute
	seenMax     = 10000
	pendingTTL  = 10 * time.Minute
	pendingCap  = 64
	steerWindow = 30 * time.Minute
	stopTTL     = 10 * time.Minute

	noActiveTurn = "当前没有活跃的生成任务"
	stopNotSent  = "⚠️ 停止请求未送达（连接不可用），请稍后重试 /stop"
	stoppedNote  = "🛑 生成已停止"

	helpText = "/new [标题] — 开始新对话 (start a new conversation)\n" +
		"/continue [序号] — 接着聊 Alma 桌面上的对话 (continue an Alma desktop conversation)\n" +
		"/stop — 停止当前生成 (stop the running generation)\n" +
		"/model — 显示当前模型 (show the current model)\n" +
		"/help — 显示本帮助 (this help)"
)

const Group = "wecom"

type attachment struct {
	kind        string
	url, aesKey string
}

type msg struct {
	reqID          string
	msgID          string
	chatID         string
	chatTp         string
	userID         string
	msgTp          string
	text           string
	atts           []attachment
	fromQuote      bool
	mentionPresent bool
	mentioned      bool
}

func (m *msg) group() bool { return m.chatTp == "group" }

func (m *msg) chat() string {
	if m.group() {
		return m.chatID
	}
	return m.userID
}

func mentionEvidence(body map[string]any) (present, mentioned bool) {
	aibotid := str(body["aibotid"])
	for _, k := range []string{"bot_mentioned", "mentioned", "is_mentioned"} {
		if b, ok := body[k].(bool); ok {
			return true, b
		}
	}
	for _, k := range []string{"mentions", "at_list"} {
		if arr, ok := body[k].([]any); ok {
			present = true
			for _, item := range arr {
				switch v := item.(type) {
				case string:
					if v != "" && v == aibotid {
						mentioned = true
					}
				case map[string]any:
					id := str(v["userid"])
					if id == "" {
						id = str(v["aibotid"])
					}
					if id == "" {
						id = str(v["bot_id"])
					}
					if (id != "" && id == aibotid) || v["is_bot"] == true || v["bot"] == true {
						mentioned = true
					}
				}
			}
			return present, mentioned
		}
	}
	return false, false
}

func parseMsg(reqID string, f *frame) (*msg, bool) {
	body := bodyOf(f)
	if body == nil {
		return nil, false
	}
	tp := str(body["msgtype"])
	from, _ := body["from"].(map[string]any)
	m := &msg{reqID: reqID, msgTp: tp, chatTp: str(body["chattype"])}
	m.msgID = str(body["msgid"])
	m.chatID = str(body["chatid"])
	m.userID = str(from["userid"])
	if m.userID == "" || tp == "" || tp == "event" {
		return nil, false
	}
	m.mentionPresent, m.mentioned = mentionEvidence(body)
	content := func(o map[string]any, k string) string {
		c, _ := o[k].(map[string]any)
		return str(c["content"])
	}
	media := func(o map[string]any, k, kind string) {
		c, _ := o[k].(map[string]any)
		if u := str(c["url"]); u != "" {
			m.atts = append(m.atts, attachment{kind: kind, url: u, aesKey: str(c["aeskey"])})
		}
	}
	var texts []string
	switch tp {
	case "mixed":
		if mixed, ok := body["mixed"].(map[string]any); ok {
			if items, ok := mixed["msg_item"].([]any); ok {
				for _, it := range items {
					item, _ := it.(map[string]any)
					switch str(item["msgtype"]) {
					case "text":
						texts = append(texts, content(item, "text"))
					case "image":
						media(item, "image", "image")
					}
				}
			}
		}
	case "voice":
		texts = append(texts, content(body, "voice"))
		media(body, "voice", "voice")
	default:
		texts = append(texts, content(body, "text"))
		media(body, "image", "image")
		media(body, "file", "file")
		media(body, "video", "video")
	}
	ownText := strings.Join(texts, "")
	_, hasQuote := body["quote"].(map[string]any)
	if ownText == "" {
		if q, ok := body["quote"].(map[string]any); ok {
			texts = append(texts, content(q, "text"), content(q, "voice"))
			m.fromQuote = hasQuote
		}
	}
	m.text = strings.TrimSpace(strings.Join(texts, "\n"))
	return m, true
}

// msgCache remembers the message ids seen lately (the first seenMax): the
// gateway may push one twice.
type msgCache struct {
	mu    sync.Mutex
	seen  map[string]bool
	order []string
}

func (c *msgCache) first(id string) bool {
	if id == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen[id] {
		return false
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[id] = true
	c.order = append(c.order, id)
	if len(c.order) > seenMax {
		delete(c.seen, c.order[0])
		c.order = c.order[1:]
	}
	return true
}

type steerTarget struct {
	reqID  string
	chatID string
	group  bool
	at     time.Time
}

type turn struct {
	threadID        string
	chatID          string
	reqID           string
	group           bool
	subID           string
	baseAssistantID string
	started         time.Time

	mu              sync.Mutex
	stream          *stream
	text            string
	followText      string
	counted         map[string]string
	deliveredIDs    map[string]bool
	mainDone        bool
	mainAssistantID string
	steers          []steerTarget
	accepted        bool
}

func (t *turn) snapshotText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.text
}

func (t *turn) followSnapshot() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.followText
}

func (t *turn) isMainDone() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mainDone
}

func (t *turn) isAccepted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.accepted
}

func (t *turn) setAccepted() {
	t.mu.Lock()
	t.accepted = true
	t.mu.Unlock()
}

type turnBook struct {
	mu   sync.Mutex
	byID map[string]*turn
	// stops are the threads whose turn the user stopped with /stop, until
	// stopTTL passes or a turn starts there: the stopped turn's late
	// completion frames must not deliver its answer.
	stops map[string]time.Time
}

func (b *turnBook) get(threadID string) *turn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.byID[threadID]
}

func (b *turnBook) pruneLocked(now time.Time) {
	for id, other := range b.byID {
		if now.Sub(other.started) > turnMax {
			delete(b.byID, id)
		}
	}
	for id, at := range b.stops {
		if now.Sub(at) > stopTTL {
			delete(b.stops, id)
		}
	}
}

func (b *turnBook) live(threadID string, now time.Time) *turn {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	return b.byID[threadID]
}

func (b *turnBook) put(t *turn, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.byID == nil {
		b.byID = map[string]*turn{}
	}
	b.pruneLocked(now)
	b.byID[t.threadID] = t
	delete(b.stops, t.threadID)
}

func (b *turnBook) markStopped(threadID string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stops == nil {
		b.stops = map[string]time.Time{}
	}
	b.pruneLocked(now)
	b.stops[threadID] = now
}

func (b *turnBook) clearStop(threadID string) {
	b.mu.Lock()
	delete(b.stops, threadID)
	b.mu.Unlock()
}

func (b *turnBook) stoppedRecently(threadID string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	_, ok := b.stops[threadID]
	return ok
}

func (b *turnBook) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.byID)
}

func (b *turnBook) takeIf(threadID string, t *turn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.byID[threadID] != t {
		return false
	}
	delete(b.byID, threadID)
	return true
}

func (b *turnBook) list() []*turn {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*turn, 0, len(b.byID))
	for _, t := range b.byID {
		out = append(out, t)
	}
	return out
}

func (b *turnBook) detachAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range b.byID {
		t.mu.Lock()
		st := t.stream
		t.mu.Unlock()
		if st != nil {
			st.detach()
		}
	}
}

type submission struct {
	id       string
	typ      string
	threadID string
	raw      []byte
}

type pendingDelivery struct {
	chatID    string
	parts     []string
	createdAt time.Time
}

type wsGen struct {
	conn    *websocket.Conn
	out     chan []byte
	gctx    context.Context
	gcancel context.CancelFunc
	wg      sync.WaitGroup
	done    chan struct{}
}

type threadsLink struct {
	mu   sync.Mutex
	open bool
	cur  *wsGen
}

func (l *link) wsLoop() {
	for l.ctx.Err() == nil {
		wsURL := ""
		if l.s.cfg.WSURL != nil {
			wsURL = l.s.cfg.WSURL()
		}
		if wsURL == "" {
			select {
			case <-l.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if l.wsConnectOnce() {
			// A connected generation that later drops retries after 1 s.
			select {
			case <-l.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if l.ctx.Err() != nil {
			return
		}
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (l *link) wsConnectOnce() bool {
	wsURL := ""
	if l.s.cfg.WSURL != nil {
		wsURL = l.s.cfg.WSURL()
	}
	if wsURL == "" {
		return false
	}
	dctx, dcancel := context.WithTimeout(l.ctx, 10*time.Second)
	conn, err := botWSDial(dctx, wsURL)
	dcancel()
	if err != nil {
		l.logf("WS error: %v", err)
		return false
	}
	conn.SetReadLimit(64 << 20)
	gctx, gcancel := context.WithCancel(l.ctx)
	gen := &wsGen{conn: conn, out: make(chan []byte, 256), gctx: gctx, gcancel: gcancel, done: make(chan struct{})}

	l.ws.mu.Lock()
	if l.ctx.Err() != nil {
		l.ws.mu.Unlock()
		gcancel()
		conn.CloseNow()
		return false
	}
	l.ws.cur = gen
	l.ws.open = true
	l.ws.mu.Unlock()

	gen.wg.Add(1)
	go func() {
		defer gen.wg.Done()
		for {
			select {
			case <-gctx.Done():
				return
			case raw := <-gen.out:
				wctx, cancel := context.WithTimeout(gctx, 30*time.Second)
				err := conn.Write(wctx, websocket.MessageText, raw)
				cancel()
				if err != nil {
					gcancel()
					conn.CloseNow()
					return
				}
			}
		}
	}()

	l.bridgeConnected(gen)

loop:
	for {
		_, data, err := conn.Read(gctx)
		if err != nil {
			break
		}
		v, err := jsonx.Parse(data)
		if err != nil {
			continue
		}
		m, _ := jsonx.AsObject(v)
		if m == nil {
			continue
		}
		select {
		case l.wsEvents <- m:
		case <-l.ctx.Done():
			break loop
		case <-gctx.Done():
			break loop
		}
	}

	gcancel()
	conn.CloseNow()
	gen.wg.Wait()
	close(gen.done)
	l.ws.mu.Lock()
	if l.ws.cur == gen {
		l.ws.cur = nil
		l.ws.open = false
	}
	l.ws.mu.Unlock()
	return true
}

func (l *link) wsEventsLoop() {
	for {
		if l.ctx.Err() != nil {
			return
		}
		select {
		case <-l.ctx.Done():
			return
		case m := <-l.wsEvents:
			if l.ctx.Err() != nil {
				return
			}
			l.handleWS(m)
		}
	}
}

func (l *link) wsIsOpen() bool {
	l.ws.mu.Lock()
	defer l.ws.mu.Unlock()
	return l.ws.open && l.ws.cur != nil
}

func (l *link) wsCurrent() *wsGen {
	l.ws.mu.Lock()
	defer l.ws.mu.Unlock()
	if !l.ws.open || l.ws.cur == nil {
		return nil
	}
	return l.ws.cur
}

// wsSubmit records an unacknowledged submission before enqueueing it on the
// current socket generation. Unacknowledged submissions survive socket drops
// and are reconciled/resent with the same optimisticId on the next socket.
func (l *link) wsSubmit(typ string, data *jsonx.Object, subID, threadID string) error {
	raw := jsonx.Marshal(obj("type", typ, "data", data))
	l.subMu.Lock()
	if l.subs == nil {
		l.subs = map[string]*submission{}
	}
	if _, ok := l.subs[subID]; !ok {
		l.subs[subID] = &submission{id: subID, typ: typ, threadID: threadID, raw: raw}
	}
	l.subMu.Unlock()
	if g := l.wsCurrent(); g != nil {
		select {
		case g.out <- raw:
		default:
			l.logf("WS send queue full; submission %s kept for reconnect", subID)
		}
	}
	return nil
}

func (l *link) markSubAccepted(threadID, opt string) {
	if opt != "" {
		l.subMu.Lock()
		delete(l.subs, opt)
		l.subMu.Unlock()
	}
	if threadID == "" {
		return
	}
	if t := l.turns.get(threadID); t != nil {
		t.mu.Lock()
		if opt != "" && t.subID == opt {
			t.accepted = true
		}
		t.mu.Unlock()
	}
}

func (l *link) markThreadGenAccepted(threadID string) {
	l.subMu.Lock()
	for id, s := range l.subs {
		if s.threadID == threadID && s.typ == "generate_response" {
			delete(l.subs, id)
		}
	}
	l.subMu.Unlock()
	if t := l.turns.get(threadID); t != nil {
		t.setAccepted()
	}
}

func (l *link) submissionInDB(threadID, opt string) bool {
	if opt == "" {
		return false
	}
	db, err := l.db()
	if err != nil {
		return false
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	var id string
	err = db.QueryRowContext(ctx, `SELECT id FROM chat_messages WHERE thread_id = ? AND json_valid(metadata) AND json_extract(metadata, '$.optimisticId') = ? LIMIT 1`, threadID, opt).Scan(&id)
	return err == nil && id != ""
}

func (l *link) bridgeConnected(gen *wsGen) {
	l.subMu.Lock()
	pending := make([]*submission, 0, len(l.subs))
	for _, s := range l.subs {
		cp := *s
		pending = append(pending, &cp)
	}
	l.subMu.Unlock()
	for _, s := range pending {
		if l.submissionInDB(s.threadID, s.id) {
			l.markSubAccepted(s.threadID, s.id)
			continue
		}
		select {
		case gen.out <- s.raw:
		case <-gen.gctx.Done():
			return
		default:
		}
	}
	go l.reconcileLoop(gen)
}

func (l *link) reconcileLoop(gen *wsGen) {
	for attempt := 0; attempt < 12; attempt++ {
		if l.ctx.Err() != nil || gen.gctx.Err() != nil {
			return
		}
		l.reconcileTurnsOnce()
		timer := time.NewTimer(400 * time.Millisecond)
		select {
		case <-l.ctx.Done():
			timer.Stop()
			return
		case <-gen.gctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (l *link) reconcileTurnsOnce() {
	turns := l.turns.list()
	for _, t := range turns {
		if l.ctx.Err() != nil {
			return
		}
		if t.isMainDone() {
			continue
		}
		if !t.isAccepted() && l.submissionInDB(t.threadID, t.subID) {
			t.setAccepted()
		}
		if !t.isAccepted() {
			continue
		}
		busy, known := l.runStatusBusy(t.threadID)
		if !known {
			busy = l.dbGenerating(t.threadID)
		}
		if busy {
			continue
		}
		rowID, m := l.findAssistantRow(t.threadID, "")
		if rowID == "" || rowID == t.baseAssistantID || m == nil {
			continue
		}
		l.completeFrom(t.threadID, rowID, Platform)
	}
}

func (l *link) dbGenerating(threadID string) bool {
	db, err := l.db()
	if err != nil {
		return true // when store unreadable, do not declare a turn finished
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	var gen bool
	if db.QueryRowContext(ctx, `SELECT is_generating FROM chat_threads WHERE id = ?`, threadID).Scan(&gen) != nil {
		return true
	}
	return gen
}

func (l *link) httpBase() string {
	if l.s.cfg.WSURL == nil {
		return ""
	}
	raw := l.s.cfg.WSURL()
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	u.Path = strings.TrimSuffix(u.Path, "/ws/threads")
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/")
}

func (l *link) fetchRunStatus(threadID string) (*jsonx.Object, bool) {
	base := l.httpBase()
	if base == "" || threadID == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(l.ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/threads/"+url.PathEscape(threadID)+"/run-status?reply=1", nil)
	if err != nil {
		return nil, false
	}
	client := l.s.cfg.HTTP()
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, false
	}
	v, err := jsonx.Parse(raw)
	if err != nil {
		return nil, false
	}
	o, ok := jsonx.AsObject(v)
	return o, ok && o != nil
}

func (l *link) runStatusBusy(threadID string) (busy, known bool) {
	o, ok := l.fetchRunStatus(threadID)
	if !ok {
		return false, false
	}
	b, isBool := o.Val("busy").(bool)
	return b, isBool
}

func (l *link) findAssistantRow(threadID, assistantMessageID string) (string, *jsonx.Object) {
	db, err := l.db()
	if err != nil {
		return "", nil
	}
	rows, err := threadshttp.ThreadMessages(db, threadID)
	if err != nil {
		return "", nil
	}
	parseRow := func(v any) *jsonx.Object {
		o, _ := jsonx.AsObject(v)
		if o == nil {
			return nil
		}
		mv := o.Val("message")
		if s, ok := mv.(string); ok {
			pv, err := jsonx.Parse([]byte(s))
			if err != nil {
				return nil
			}
			mv = pv
		}
		m, _ := jsonx.AsObject(mv)
		return m
	}
	if assistantMessageID != "" {
		for _, r := range rows {
			o, _ := jsonx.AsObject(r)
			if o == nil || jsonx.ToString(o.Val("id")) != assistantMessageID || jsonx.Truthy(o.Val("parentToolCallId")) {
				continue
			}
			m := parseRow(r)
			if m != nil && m.Val("role") == "assistant" {
				return assistantMessageID, m
			}
		}
		return "", nil
	}
	for i := len(rows) - 1; i >= 0; i-- {
		o, _ := jsonx.AsObject(rows[i])
		if o == nil || jsonx.Truthy(o.Val("parentToolCallId")) {
			continue
		}
		m := parseRow(rows[i])
		if m != nil && m.Val("role") == "assistant" {
			return jsonx.ToString(o.Val("id")), m
		}
	}
	return "", nil
}

func (l *link) assistantText(threadID, assistantMessageID, fallback string) string {
	_, m := l.findAssistantRow(threadID, assistantMessageID)
	if m != nil {
		if parts, ok := m.Val("parts").([]any); ok {
			if s := answerText(parts); s != "" {
				return s
			}
		}
	}
	return fallback
}

func (l *link) wecomThreadChat(threadID string) (string, bool) {
	db, err := l.db()
	if err != nil {
		return "", false
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	var chatID string
	if db.QueryRowContext(ctx, `SELECT external_chat_id FROM channel_mappings WHERE thread_id = ? AND platform = ? AND is_active = 1 ORDER BY updated_at DESC LIMIT 1`, threadID, Platform).Scan(&chatID) != nil || chatID == "" {
		return "", false
	}
	return chatID, true
}

func (l *link) isDelivered(threadID, assistantMessageID string) bool {
	l.delivMu.Lock()
	defer l.delivMu.Unlock()
	return l.delivered[threadID+"\x00"+assistantMessageID]
}

func (l *link) claimDelivered(threadID, assistantMessageID string) bool {
	if assistantMessageID == "" {
		return true
	}
	l.delivMu.Lock()
	defer l.delivMu.Unlock()
	k := threadID + "\x00" + assistantMessageID
	if l.delivered[k] {
		return false
	}
	l.delivered[k] = true
	l.delivOrd = append(l.delivOrd, k)
	if len(l.delivOrd) > 1024 {
		delete(l.delivered, l.delivOrd[0])
		l.delivOrd = l.delivOrd[1:]
	}
	return true
}

func (l *link) markDelivered(threadID, assistantMessageID string) {
	_ = l.claimDelivered(threadID, assistantMessageID)
}

func (l *link) noteRecentSteer(threadID string, now time.Time) {
	l.srMu.Lock()
	l.steerAt[threadID] = now
	l.srMu.Unlock()
}

func (l *link) hasRecentSteer(threadID string, now time.Time) bool {
	l.srMu.Lock()
	defer l.srMu.Unlock()
	at, ok := l.steerAt[threadID]
	return ok && now.Sub(at) >= 0 && now.Sub(at) < steerWindow
}

func (l *link) inboxLoop() {
	for {
		if l.ctx.Err() != nil {
			return
		}
		select {
		case <-l.ctx.Done():
			return
		case f := <-l.inbox:
			if f == nil || l.ctx.Err() != nil {
				continue
			}
			m, ok := parseMsg(f.Headers.ReqID, f)
			if !ok || !l.seen.first(m.msgID) {
				continue
			}
			set := l.settings()
			if !allowed(m, set) {
				l.logf("ignored a %s message from %s in %s: not on the allowlist", m.msgTp, m.userID, orString(m.chatID, "a direct chat"))
				continue
			}
			// Before the mention filter: an unanswered message is still context for the group's next turn.
			if m.group() {
				l.history.add(m.chatID, historyLine{messageID: m.msgID, userID: m.userID, text: m.text, at: l.s.cfg.Now()})
			}
			if !answered(m, set) {
				l.logf("ignored a %s message from %s in %s: not a mention", m.msgTp, m.userID, orString(m.chatID, "a direct chat"))
				continue
			}
			if err := l.handle(m); err != nil {
				l.logf("message %s failed: %v", m.msgID, err)
				_ = l.replyOnce(m.reqID, m.chat(), "⚠️ "+err.Error())
			}
		}
	}
}

func (l *link) logf(format string, args ...any) { l.s.logf(format, args...) }

func str(v any) string {
	s, _ := v.(string)
	return s
}

func (l *link) session() *session {
	l.mu.Lock()
	c := l.sess
	l.mu.Unlock()
	if c == nil || !c.isAuthed() || c.closed() || l.ctx.Err() != nil {
		return nil
	}
	return c
}

func allowed(m *msg, set Settings) bool {
	if !set.AllowlistOnly {
		return true
	}
	if !slices.Contains(set.AllowedUserIDs, m.userID) {
		return false
	}
	return !m.group() || len(set.AllowedChatIDs) == 0 || slices.Contains(set.AllowedChatIDs, m.chatID)
}

func answered(m *msg, set Settings) bool {
	if !mentionFiltered(m, set) {
		return true
	}
	if m.mentionPresent {
		return m.mentioned
	}
	if m.fromQuote {
		return false
	}
	return m.msgTp == "text" || m.msgTp == "mixed"
}

func mentionFiltered(m *msg, set Settings) bool {
	return m.group() && set.MentionOnly && !slices.Contains(set.NoMentionChatIDs, m.chatID)
}

func (l *link) binding(chatID string) (chanbind.Binding, bool) {
	if l.s.cfg.BoundChannel == nil || chatID == "" {
		return chanbind.Binding{}, false
	}
	return l.s.cfg.BoundChannel(l.ctx, Platform, chatID)
}

func (l *link) handle(m *msg) error {
	if m.msgTp == "text" || m.msgTp == "mixed" {
		if handled, err := l.command(m); handled || err != nil {
			return err
		}
	}
	var images, notes, voiceTexts []string
	voiceNoWhisper, voiceErrNote := false, ""
	for _, a := range m.atts {
		if a.kind == "voice" && m.text != "" {
			continue
		}
		if a.kind == "voice" {
			if l.s.cfg.Transcribe == nil {
				voiceNoWhisper = true
				continue
			}
			if a.url == "" {
				voiceErrNote = "收到语音但音频不可用，请发送文字消息 (voice audio unavailable)"
				continue
			}
		}
		if a.url == "" {
			notes = append(notes, "[The user sent a "+a.kind+" that could not be downloaded]")
			continue
		}
		dir := filepath.Join(l.s.cfg.DataDir, "wecom", "downloads", shortHash(m.chat()))
		ctx, cancel := context.WithTimeout(l.ctx, 2*time.Minute)
		p, err := l.download(ctx, a.url, a.aesKey, dir, a.kind+"-"+safeName(m.msgID))
		cancel()
		if err != nil {
			l.logf("the %s of message %s could not be downloaded: %v", a.kind, m.msgID, err)
			if a.kind == "voice" {
				voiceErrNote = "⚠️ 语音下载失败，请稍后重试或发送文字 (voice download failed)"
				continue
			}
			notes = append(notes, "[The user sent a "+a.kind+" that could not be downloaded]")
			continue
		}
		switch a.kind {
		case "image":
			images = append(images, p)
		case "voice":
			tr := l.s.cfg.Transcribe
			tctx, tcancel := context.WithTimeout(l.ctx, 60*time.Second)
			txt, terr := tr(tctx, p)
			tcancel()
			if terr != nil {
				l.logf("voice transcription failed for %s: %v", m.msgID, terr)
				voiceErrNote = "⚠️ 语音转写失败，请发送文字或稍后重试 (voice transcription failed)"
				continue
			}
			txt = strings.TrimSpace(txt)
			if txt == "" {
				voiceErrNote = "⚠️ 语音没有识别出文字，请发送文字消息 (empty voice transcript)"
				continue
			}
			voiceTexts = append(voiceTexts, txt)
		default:
			notes = append(notes, "[The user sent a "+a.kind+": "+p+"]")
		}
	}
	if voiceNoWhisper {
		return l.replyOnce(m.reqID, m.chat(), "收到语音但当前未配置语音转写，请发送文字消息 (voice transcription not configured)")
	}
	if voiceErrNote != "" && strings.TrimSpace(m.text) == "" && len(images) == 0 {
		return l.replyOnce(m.reqID, m.chat(), voiceErrNote)
	}
	baseParts := []string{}
	if m.text != "" {
		baseParts = append(baseParts, m.text)
	}
	baseParts = append(baseParts, voiceTexts...)
	text := strings.TrimSpace(strings.Join(baseParts, "\n"))
	if len(notes) > 0 {
		text = strings.TrimSpace(text + "\n\n" + strings.Join(notes, "\n"))
	}
	if text == "" && len(images) == 0 {
		if m.msgTp == "voice" {
			return l.replyOnce(m.reqID, m.chat(), "⚠️ 语音消息没有转写内容 (this voice message has no transcript)")
		}
		return nil
	}
	if text == "" {
		text = "[image]"
	}
	if m.group() {
		text = m.userID + ": " + text
	}
	return l.dispatch(m, text, images)
}

func (l *link) replyOnce(reqID, chatID, text string) error {
	c := l.session()
	if c == nil {
		return fmt.Errorf("%w (state %s)", errNotConnected, l.s.Status().State)
	}
	_, err := l.reply(l.ctx, c, chatID, reqID, markdownBody(text))
	return err
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func stableSubID(msgID string) string {
	if msgID == "" {
		return newReqID("wecom-sub")
	}
	id := "wecom-" + msgID
	if len(id) > 200 {
		sum := sha256.Sum256([]byte(msgID))
		return "wecom-" + hex.EncodeToString(sum[:24])
	}
	return id
}

func orString(v, or string) string {
	if v == "" {
		return or
	}
	return v
}

var errNoDB = errors.New("database not open")

func (l *link) db() (*sql.DB, error) {
	if l.s.cfg.DB == nil {
		return nil, errNoDB
	}
	if db := l.s.cfg.DB(); db != nil {
		return db, nil
	}
	return nil, errNoDB
}

func (l *link) opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(l.ctx, 10*time.Second)
}

func randomUUID() string {
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func obj(kv ...any) *jsonx.Object {
	o := jsonx.NewObject()
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}

func or(vs ...any) any {
	for _, v := range vs {
		if jsonx.Truthy(v) {
			return v
		}
	}
	return vs[len(vs)-1]
}

// mapping returns the chat's thread, storing RAW sender userid in
// external_user_id (memory consumers build namespace as platform + ":" +
// external_user_id, so external_user_id must not carry a wecom: prefix).
// Group threads update external_user_id to the current speaker before each
// turn/steer enqueue so the active thread mapping names this message's speaker.
func (l *link) mapping(chatID, sender, title string, model, workspaceID any) (string, error) {
	db, err := l.db()
	if err != nil {
		return "", err
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	now := l.s.cfg.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	var threadID string
	err = db.QueryRowContext(ctx, `SELECT thread_id FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 ORDER BY updated_at DESC LIMIT 1`, Platform, chatID).Scan(&threadID)
	if err == nil {
		if _, uerr := db.ExecContext(ctx, `UPDATE channel_mappings SET external_user_id = ?, updated_at = ? WHERE platform = ? AND external_chat_id = ? AND is_active = 1`, sender, now, Platform, chatID); uerr != nil {
			return "", uerr
		}
		return threadID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	threadID, err = chanops.CreateThread(ctx, db, title, model, workspaceID, nil)
	if err != nil {
		return "", err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
		randomUUID(), Platform, chatID, sender, threadID, now, now); err != nil {
		return "", err
	}
	return threadID, nil
}

// command handles a /word in any case, the rest of the line its argument;
// an unknown word is left for the model (handled=false).
func (l *link) command(m *msg) (handled bool, err error) {
	text := strings.TrimSpace(m.text)
	if !strings.HasPrefix(text, "/") {
		return false, nil
	}
	word := text[1:]
	args := ""
	if i := strings.IndexFunc(word, unicode.IsSpace); i >= 0 {
		word, args = word[:i], strings.TrimSpace(word[i:])
	}
	switch strings.ToLower(word) {
	case "new", "reset", "clear", "continue":
		if bd, ok := l.binding(m.chat()); ok {
			return true, l.replyOnce(m.reqID, m.chat(), chanbind.LockedReply(channelcontinue.ZH, bd.BotName))
		}
	}
	switch strings.ToLower(word) {
	case "new", "reset", "clear":
		return true, l.newConversation(m, args)
	case "continue":
		db, err := l.db()
		if err != nil {
			return true, err
		}
		ctx, cancel := l.opCtx()
		defer cancel()
		set := l.settings()
		reply, err := channelcontinue.Run(ctx, db, channelcontinue.ZH, Platform, m.chat(), m.userID, args, m.group(),
			channelcontinue.Who{Owner: set.OwnerID, Listed: set.AllowlistOnly})
		if err != nil {
			return true, err
		}
		return true, l.replyOnce(m.reqID, m.chat(), reply)
	case "stop":
		return true, l.stopChat(m)
	case "model":
		return true, l.replyOnce(m.reqID, m.chat(), "🤖 当前模型: "+l.currentModel(m))
	case "help", "start":
		return true, l.replyOnce(m.reqID, m.chat(), helpText)
	}
	return false, nil
}

// newConversation is /new [title]: a thread of the chat's own (New Chat
// untitled), the previous one its parent.
func (l *link) newConversation(m *msg, title string) error {
	if title == "" {
		title = "New Chat"
	}
	db, err := l.db()
	if err != nil {
		return err
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	now := l.s.cfg.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	l.mapMu.Lock()
	defer l.mapMu.Unlock()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var parent string
	if err := tx.QueryRowContext(ctx, `SELECT thread_id FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 ORDER BY updated_at DESC LIMIT 1`, Platform, m.chat()).Scan(&parent); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	defaultModel, workspaceID := l.chatDefaults(m, l.settings())
	var parentID any
	if parent != "" {
		parentID = parent
	}
	threadID, err := chanops.CreateThreadTx(ctx, tx, title, defaultModel, workspaceID, parentID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE channel_mappings SET is_active = 0, updated_at = ? WHERE platform = ? AND external_chat_id = ? AND is_active = 1`, now, Platform, m.chat()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
		randomUUID(), Platform, m.chat(), m.userID, threadID, now, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	hint := ""
	if parent != "" {
		hint = "（继承自 " + parent[:min(8, len(parent))] + "…）"
	}
	return l.replyOnce(m.reqID, m.chat(), "✅ 新对话已创建: \""+title+"\""+hint)
}

// stopChat is /stop: the chat's live turn is stopped on the server and
// closed here (its bubble, its steers); idle, the chat is told so. A stop
// with no socket to go out on leaves the turn live, so the answer the
// server finishes anyway still arrives.
func (l *link) stopChat(m *msg) error {
	var live *turn
	for _, t := range l.turns.list() {
		if t.chatID == m.chat() && !t.isMainDone() {
			live = t
			break
		}
	}
	if live == nil {
		return l.replyOnce(m.reqID, m.chat(), noActiveTurn)
	}
	// stop_generation is acked by event, not optimisticId: sent raw so wsSubmit never resends it.
	if !l.wsSend("stop_generation", obj("threadId", live.threadID)) {
		return l.replyOnce(m.reqID, m.chat(), stopNotSent)
	}
	// Marked before the close, so no late frame lands in between.
	l.turns.markStopped(live.threadID, l.s.clock.Now())
	if !l.stopped(live.threadID) {
		// A completion ended the turn first: nothing was stopped.
		l.turns.clearStop(live.threadID)
		return l.replyOnce(m.reqID, m.chat(), noActiveTurn)
	}
	return l.replyOnce(m.reqID, m.chat(), stoppedNote)
}

func (l *link) currentModel(m *msg) string {
	set := l.settings()
	defaultModel, _ := l.chatDefaults(m, set)
	var own any
	if set.DefaultModel != "" {
		own = set.DefaultModel
	}
	model := or(own, l.threadModel(l.activeThread(m.chat())), defaultModel)
	if bd, ok := l.binding(m.chat()); ok && bd.Model != "" {
		model = bd.Model
	}
	if !jsonx.Truthy(model) {
		return "未设置"
	}
	return jsonx.ToString(model)
}

// wsSend queues one frame on the current socket; false when there is no
// socket or its queue is full.
func (l *link) wsSend(typ string, data *jsonx.Object) bool {
	g := l.wsCurrent()
	if g == nil {
		return false
	}
	select {
	case g.out <- jsonx.Marshal(obj("type", typ, "data", data)):
		return true
	default:
		return false
	}
}

func (l *link) threadModel(threadID string) any {
	db, err := l.db()
	if err != nil {
		return nil
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	var m sql.NullString
	if db.QueryRowContext(ctx, `SELECT model FROM chat_threads WHERE id = ?`, threadID).Scan(&m) != nil || !m.Valid {
		return nil
	}
	return m.String
}

func (l *link) activeThread(chatID string) string {
	db, err := l.db()
	if err != nil {
		return ""
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	var threadID string
	_ = db.QueryRowContext(ctx, `SELECT thread_id FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 ORDER BY updated_at DESC LIMIT 1`, Platform, chatID).Scan(&threadID)
	return threadID
}

// chatDefaults is the channel's default model (its own, else the chat's) and the chat's bound workspace.
func (l *link) chatDefaults(m *msg, set Settings) (defaultModel, workspaceID any) {
	ctx, cancel := l.opCtx()
	st := l.s.settings(ctx)
	cancel()
	var own any
	if set.DefaultModel != "" {
		own = set.DefaultModel
	}
	defaultModel = or(own, subObject(st, "chat").Val("defaultModel"))
	if db, err := l.db(); err == nil {
		ctx, cancel := l.opCtx()
		if id, err := chanops.Workspace(ctx, db, st, l.s.cfg.DataDir, Platform, m.chat()); err == nil && id != "" {
			workspaceID = id
		}
		cancel()
	}
	return defaultModel, workspaceID
}

func (l *link) dispatch(m *msg, text string, images []string) error {
	set := l.settings()
	defaultModel, workspaceID := l.chatDefaults(m, set)
	var own any
	if set.DefaultModel != "" {
		own = set.DefaultModel
	}
	name := "Chat"
	if m.group() {
		name = m.chatID
	} else if m.userID != "" {
		name = m.userID
	}
	parts := []any{obj("type", "text", "text", text)}
	for _, p := range images {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		mime := http.DetectContentType(data)
		if !strings.HasPrefix(mime, "image/") {
			mime = "image/png"
		}
		parts = append(parts, obj("type", "file", "url", "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(data), "mediaType", mime))
	}
	userMessage := obj("role", "user", "parts", parts)
	now := l.s.clock.Now()
	subID := stableSubID(m.msgID)
	isOwner := set.OwnerID != "" && m.userID == set.OwnerID
	userMeta := map[string]any{
		"optimisticId":   subID,
		"externalUserId": m.userID,
		"senderId":       m.userID,
		"isOwner":        isOwner,
	}

	l.mapMu.Lock()
	defer l.mapMu.Unlock()
	var threadID string
	var err error
	bd, bound := l.binding(m.chat())
	if bound {
		db, err := l.db()
		if err != nil {
			return err
		}
		ctx, cancel := l.opCtx()
		threadID, err = chanbind.Route(ctx, db, Platform, m.chat(), m.userID, bd)
		cancel()
		if err != nil {
			return err
		}
	} else if threadID, err = l.mapping(m.chat(), m.userID, "WeCom · "+name, defaultModel, workspaceID); err != nil {
		return err
	}
	model := or(own, l.threadModel(threadID), defaultModel)
	if bd.Model != "" {
		model = bd.Model
	}
	if !jsonx.Truthy(model) {
		return errors.New("no model configured. Please set a default model in Alma settings (请在 Alma 设置中选择默认模型)")
	}

	if t := l.turns.live(threadID, now); t != nil && !t.isMainDone() {
		t.mu.Lock()
		t.steers = append(t.steers, steerTarget{reqID: m.reqID, chatID: m.chat(), group: m.group(), at: now})
		t.mu.Unlock()
		l.noteRecentSteer(threadID, now)
		data := obj("threadId", threadID, "model", model, "userMessage", userMessage, "userMessageMetadata", userMeta,
			"externalUserId", m.userID, "senderId", m.userID, "isOwner", isOwner, "source", Platform)
		if bound {
			data.Set("botId", bd.BotID)
		}
		return l.wsSubmit("steer_generation", data, subID, threadID)
	}

	prevAssistantID, _ := l.findAssistantRow(threadID, "")
	t := &turn{threadID: threadID, chatID: m.chat(), reqID: m.reqID, group: m.group(), subID: subID,
		baseAssistantID: prevAssistantID, started: now, counted: map[string]string{}, deliveredIDs: map[string]bool{}}
	if prevAssistantID != "" {
		l.markDelivered(threadID, prevAssistantID)
	}
	if !m.group() {
		if c := l.s.current(); c != nil {
			t.stream = l.newStream(c, m.reqID, m.chat())
		}
	}
	l.turns.put(t, now)
	if t.stream != nil {
		t.stream.start()
	}
	data := obj("threadId", threadID, "model", model, "userMessage", userMessage, "userMessageMetadata", userMeta,
		"ephemeralContext", l.ephemeral(m), "externalUserId", m.userID, "senderId", m.userID, "isOwner", isOwner, "source", Platform)
	if bound {
		data.Set("botId", bd.BotID)
	}
	if err := l.wsSubmit("generate_response", data, subID, threadID); err != nil {
		l.turns.takeIf(threadID, t)
		return err
	}
	return nil
}

func subObject(o *jsonx.Object, k string) *jsonx.Object {
	if o == nil {
		return nil
	}
	v, _ := jsonx.AsObject(o.Val(k))
	return v
}

func (l *link) ephemeral(m *msg) string {
	set := l.settings()
	e := "[System: The user is chatting via WeCom (企业微信), sender userid: wecom:" + m.userID + ", chatId: " + m.chat()
	if mentionFiltered(m, set) {
		e += `, a group chat; each message starts with who said it; you are sent only the messages that @-mention you, and whatever else the gateway delivered is in the history below`
	} else if m.group() {
		e += `, a group chat; each message starts with who said it, and you see every message sent in it`
	} else {
		e += ", a one-to-one chat"
	}
	if set.OwnerID != "" && m.userID == set.OwnerID {
		e += "; the sender is the bot's owner"
	} else {
		e += "; the sender is not the owner"
	}
	e += ". WeCom is just the communication channel; you live on the user's computer with full access to it." +
		" Your text reply is sent back to this chat automatically as WeCom Markdown (headings, bold, lists, links and code work; tables do not) — do not send it yourself." +
		" Any absolute path of an existing image or document in your reply is sent as an attachment." +
		" To send something to this chat at another time, use `alma send text --platform wecom --chat \"" + m.chat() + "\" \"<text>\"` or `alma send file --platform wecom --chat \"" + m.chat() + "\" <path>`." +
		" Keep replies concise — this is chat. In a group, reply exactly NO_REPLY when the message needs no answer." +
		" ALWAYS reply in the language the user writes in.]"
	if m.group() {
		e += l.history.context(m.chatID, m.msgID)
	}
	return e
}

// The bot's own answer is context for the group's later turns.
func (l *link) rememberReply(t *turn, clean string) {
	if t.group && strings.TrimSpace(clean) != "" && !isSilentText(clean) {
		l.history.add(t.chatID, historyLine{userID: "Alma", text: clean, at: l.s.clock.Now()})
	}
}

func isReplyText(t string) bool { return t == "text" || t == "output_text" }

func deltaText(d any) string {
	o, _ := jsonx.AsObject(d)
	if o == nil {
		return ""
	}
	switch str(o.Val("type")) {
	case "text_append":
		if isReplyText(str(o.Val("partType"))) {
			return str(o.Val("text"))
		}
	case "text-delta":
		return str(o.Val("textDelta"))
	case "part_add":
		part := subObject(o, "part")
		if part != nil && !jsonx.Truthy(part.Val("parentToolCallId")) && isReplyText(str(part.Val("type"))) {
			return str(part.Val("text"))
		}
	}
	return ""
}

// firstText reads an assistant row ({id, message}) such as message_added's data.
func firstText(v any) string {
	row, _ := jsonx.AsObject(v)
	if row == nil || jsonx.Truthy(row.Val("parentToolCallId")) {
		return ""
	}
	m := subObject(row, "message")
	if m == nil || m.Val("role") != "assistant" {
		return ""
	}
	parts, _ := m.Val("parts").([]any)
	return answerText(parts)
}

func (l *link) handleWS(m *jsonx.Object) {
	if m == nil {
		return
	}
	data := subObject(m, "data")
	if data == nil {
		return
	}
	typ, _ := m.Val("type").(string)
	if typ == "thread_generating" {
		threadID := str(data.Val("threadId"))
		if threadID == "" {
			threadID = str(data.Val("id"))
		}
		if threadID != "" && data.Val("isGenerating") == true {
			l.markThreadGenAccepted(threadID)
		}
		return
	}
	threadID := str(data.Val("threadId"))
	if threadID == "" {
		return
	}
	switch typ {
	case "message_added":
		meta := subObject(data, "metadata")
		opt := ""
		if meta != nil {
			opt = str(meta.Val("optimisticId"))
		}
		if opt == "" {
			if inner := subObject(data, "message"); inner != nil {
				if im := subObject(inner, "metadata"); im != nil {
					opt = str(im.Val("optimisticId"))
				}
			}
		}
		if opt != "" {
			l.markSubAccepted(threadID, opt)
		}
		// Pass the row itself: data carries both id and message.
		if text := firstText(data); text != "" {
			l.noteRow(threadID, str(data.Val("id")), text)
		}
	case "message_delta":
		msgID := str(data.Val("messageId"))
		deltas, _ := data.Val("deltas").([]any)
		for _, d := range deltas {
			if text := deltaText(d); text != "" {
				l.noteDelta(threadID, msgID, text)
			}
		}
	case "generation_completed":
		l.markThreadGenAccepted(threadID)
		l.completeFrom(threadID, str(data.Val("assistantMessageId")), str(data.Val("source")))
	case "generation_error":
		l.fail(threadID, str(data.Val("error")))
	case "generation_stopped":
		l.stopped(threadID)
	}
}

func (l *link) noteRow(threadID, rowID, full string) {
	if full == "" {
		return
	}
	t := l.turns.get(threadID)
	if t == nil {
		return
	}
	t.mu.Lock()
	st := t.stream
	mainDone := t.mainDone
	group := t.group
	if mainDone {
		if rowID == "" {
			t.followText = full
		} else {
			counted := t.counted[rowID]
			if strings.HasPrefix(full, counted) && len(full) > len(counted) {
				t.followText += full[len(counted):]
				t.counted[rowID] = full
			}
		}
		t.mu.Unlock()
		return
	}
	if rowID == "" {
		if t.text == "" {
			t.text = full
		}
	} else {
		counted := t.counted[rowID]
		if strings.HasPrefix(full, counted) && len(full) > len(counted) {
			t.text += full[len(counted):]
			t.counted[rowID] = full
		}
	}
	cur := t.text
	t.mu.Unlock()

	if st != nil {
		st.update(cur)
	} else if group {
		l.maybeOpenGroupStream(t, cur)
	}
}

func (l *link) noteDelta(threadID, messageID, text string) {
	if text == "" {
		return
	}
	t := l.turns.get(threadID)
	if t == nil {
		return
	}
	t.mu.Lock()
	st := t.stream
	mainDone := t.mainDone
	group := t.group
	if mainDone {
		t.followText += text
		if messageID != "" {
			t.counted[messageID] += text
		}
		t.mu.Unlock()
		return
	}
	t.text += text
	if messageID != "" {
		t.counted[messageID] += text
	}
	cur := t.text
	t.mu.Unlock()

	if st != nil {
		st.update(cur)
	} else if group {
		l.maybeOpenGroupStream(t, cur)
	}
}

func (l *link) maybeOpenGroupStream(t *turn, cur string) {
	if mayBeGroupSilent(cur) {
		return
	}
	c := l.s.current()
	if c == nil {
		return
	}
	t.mu.Lock()
	if t.stream != nil || t.mainDone {
		st := t.stream
		t.mu.Unlock()
		if st != nil {
			st.update(cur)
		}
		return
	}
	st := l.newStream(c, t.reqID, t.chatID)
	st.text = cur // first stream frame carries accumulated text, not the placeholder
	t.stream = st
	t.mu.Unlock()
	st.start()
}

func isSilentText(text string) bool {
	return chanops.IsSilentReply(text) || nooutput.IsWholeSentinel(text)
}

// mayBeGroupSilent reports whether accumulated group text is still a prefix
// of a silent sentinel (so the group bubble must stay unopened).
func mayBeGroupSilent(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || isSilentText(t) {
		return true
	}
	u := strings.ToLower(strings.TrimLeft(t, "\"'`_*~([（【"))
	u = strings.Join(strings.Fields(u), " ")
	if u == "" {
		return true
	}
	for _, cand := range []string{"no_reply", "no output", "(no output)"} {
		if strings.HasPrefix(cand, u) {
			return true
		}
	}
	squash := strings.ReplaceAll(u, " ", "")
	for _, cand := range []string{"no_reply", "nooutput", "nooutput)"} {
		if strings.HasPrefix(cand, squash) {
			return true
		}
	}
	return false
}

func (l *link) sendTurnText(t *turn, text string) {
	t.mu.Lock()
	st := t.stream
	t.mu.Unlock()
	if st != nil {
		if err := st.finish(text); err != nil {
			l.logf("stream finish for %s failed: %v", t.chatID, err)
		}
		return
	}
	if text == "" {
		return
	}
	_ = l.deliverMarkdownDurable(t.chatID, splitText(text))
}

func (l *link) complete(threadID, assistantMessageID string) {
	l.completeFrom(threadID, assistantMessageID, Platform)
}

func (l *link) completeFrom(threadID, assistantMessageID, source string) {
	if assistantMessageID != "" && l.isDelivered(threadID, assistantMessageID) {
		return
	}
	now := l.s.clock.Now()
	t := l.turns.get(threadID)
	if t == nil {
		l.completeUnclaimed(threadID, assistantMessageID, source, now)
		return
	}

	t.mu.Lock()
	if assistantMessageID != "" && t.deliveredIDs[assistantMessageID] {
		t.mu.Unlock()
		return
	}
	if t.mainDone {
		if assistantMessageID != "" {
			t.deliveredIDs[assistantMessageID] = true
		}
		followText := t.followText
		t.steers = nil
		t.mu.Unlock()
		if assistantMessageID == "" || l.claimDelivered(threadID, assistantMessageID) {
			text := l.assistantText(threadID, assistantMessageID, followText)
			clean, files := splitAnswer(text)
			if strings.TrimSpace(clean) != "" && !isSilentText(clean) {
				_ = l.deliverMarkdownDurable(t.chatID, splitText(clean))
				l.rememberReply(t, clean)
			}
			for _, f := range files {
				l.sendAttachment(t.chatID, f)
			}
		}
		l.turns.takeIf(threadID, t)
		return
	}

	t.mainDone = true
	t.mainAssistantID = assistantMessageID
	if assistantMessageID != "" {
		t.deliveredIDs[assistantMessageID] = true
	}
	t.accepted = true
	steerCount := len(t.steers)
	t.mu.Unlock()

	if assistantMessageID == "" || l.claimDelivered(threadID, assistantMessageID) {
		text := l.assistantText(threadID, assistantMessageID, t.snapshotText())
		clean, files := splitAnswer(text)
		textSilent := strings.TrimSpace(clean) == "" || isSilentText(clean)
		if t.group {
			if !textSilent {
				l.sendTurnText(t, clean)
				l.rememberReply(t, clean)
			}
		} else {
			t.mu.Lock()
			hasStream := t.stream != nil
			t.mu.Unlock()
			if hasStream {
				l.sendTurnText(t, clean)
			} else if textSilent {
				_ = l.deliverMarkdownDurable(t.chatID, []string{emptyReplyNote})
			} else {
				l.sendTurnText(t, clean)
			}
		}
		for _, f := range files {
			l.sendAttachment(t.chatID, f)
		}
	}

	if steerCount == 0 {
		l.turns.takeIf(threadID, t)
	}
}

func (l *link) completeUnclaimed(threadID, assistantMessageID, source string, now time.Time) {
	if l.turns.stoppedRecently(threadID, now) {
		return
	}
	if source != Platform && source != "steering-followup" && !l.hasRecentSteer(threadID, now) {
		return
	}
	chatID, ok := l.wecomThreadChat(threadID)
	if !ok {
		return
	}
	effID := assistantMessageID
	if effID == "" {
		effID, _ = l.findAssistantRow(threadID, "")
		if effID == "" {
			return
		}
	}
	if !l.claimDelivered(threadID, effID) {
		return
	}
	text := l.assistantText(threadID, effID, "")
	clean, files := splitAnswer(text)
	if strings.TrimSpace(clean) != "" && !isSilentText(clean) {
		_ = l.deliverMarkdownDurable(chatID, splitText(clean))
	}
	for _, f := range files {
		l.sendAttachment(chatID, f)
	}
}

func (l *link) deliverMarkdownDurable(chatID string, parts []string) error {
	if len(parts) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Minute)
	defer cancel()
	for i, part := range parts {
		if part == "" {
			continue
		}
		c := l.s.current()
		if c == nil {
			l.enqueuePending(chatID, nonEmpty(parts[i:]))
			return nil
		}
		if _, err := l.proactive(ctx, c, chatID, markdownBody(part)); err != nil {
			l.enqueuePending(chatID, nonEmpty(parts[i:]))
			return nil
		}
	}
	return nil
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func (l *link) enqueuePending(chatID string, parts []string) {
	parts = nonEmpty(parts)
	if len(parts) == 0 || chatID == "" || l.ctx.Err() != nil {
		return
	}
	now := l.s.clock.Now()
	l.pendMu.Lock()
	kept := l.pending[:0]
	for _, p := range l.pending {
		if now.Sub(p.createdAt) <= pendingTTL {
			kept = append(kept, p)
		}
	}
	l.pending = append(kept, &pendingDelivery{chatID: chatID, parts: parts, createdAt: now})
	dropped := 0
	for len(l.pending) > pendingCap {
		l.pending = l.pending[1:]
		dropped++
	}
	l.pendMu.Unlock()
	if dropped > 0 {
		l.noteOverload("WeCom: pending delivery queue full; dropped %d oldest undelivered results", dropped)
	}
	go l.flushPending()
}

func (l *link) clearPending() {
	l.pendMu.Lock()
	l.pending = nil
	l.pendGen++
	l.pendMu.Unlock()
}

// flushPending runs only on an authenticated StateConnected session and
// removes each part (and item) from the queue ONLY after its send got an
// errcode==0 ack. Items survive network/backoff gaps within one link lifetime.
func (l *link) flushPending() {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	for l.ctx.Err() == nil {
		if l.s.Status().State != StateConnected {
			return
		}
		l.pendMu.Lock()
		now := l.s.clock.Now()
		kept := l.pending[:0]
		for _, p := range l.pending {
			if now.Sub(p.createdAt) <= pendingTTL {
				kept = append(kept, p)
			}
		}
		l.pending = kept
		if len(l.pending) == 0 {
			l.pendMu.Unlock()
			return
		}
		item := l.pending[0]
		gen := l.pendGen
		l.pendMu.Unlock()

		c := l.s.current()
		if c == nil {
			return
		}
		part := item.parts[0]
		if _, err := l.proactive(l.ctx, c, item.chatID, markdownBody(part)); err != nil {
			return
		}
		l.pendMu.Lock()
		if l.pendGen == gen && len(l.pending) > 0 && l.pending[0] == item {
			item.parts = item.parts[1:]
			if len(item.parts) == 0 {
				l.pending = l.pending[1:]
			}
		}
		l.pendMu.Unlock()
	}
}

func (l *link) fail(threadID, errText string) {
	t := l.turns.get(threadID)
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.mainDone {
		t.mu.Unlock()
		return
	}
	t.mainDone = true
	st := t.stream
	t.steers = nil
	t.mu.Unlock()

	if errText == "" {
		errText = "Unknown error"
	}
	if t.group && chanops.IsEmptyStreamError(errText) {
		l.turns.takeIf(threadID, t)
		return
	}
	note := "⚠️ " + errText
	if st != nil {
		_ = st.finish(note)
	} else {
		_ = l.deliverMarkdownDurable(t.chatID, splitText(note))
	}
	l.turns.takeIf(threadID, t)
}

// stopped closes the thread's live turn as stopped and reports whether
// this call ended it: false when it had ended already or was not tracked.
func (l *link) stopped(threadID string) bool {
	t := l.turns.get(threadID)
	if t == nil {
		return false
	}
	t.mu.Lock()
	if t.mainDone {
		t.mu.Unlock()
		return false
	}
	st := t.stream
	t.mainDone = true
	t.steers = nil
	t.mu.Unlock()

	if st != nil {
		if err := st.finish("⏹️ 已停止 (stopped)"); err != nil {
			l.logf("the stop note to %s could not be sent: %v", t.chatID, err)
		}
	}
	l.turns.takeIf(threadID, t)
	return true
}

func (l *link) sendAttachment(chatID, path string) {
	f, size, kind, err := openUploadFile(path)
	if err != nil {
		l.logf("attachment skipped (%s): %v", filepath.Base(path), err)
		return
	}
	defer f.Close()
	c := l.session()
	if c == nil {
		l.logf("%s could not be sent: the bot is not connected", filepath.Base(path))
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Minute)
	defer cancel()
	mediaID, err := l.uploadOpen(ctx, c, f, path, size, kind)
	if err == nil {
		_, err = l.proactive(ctx, c, chatID, mediaBody(kind, mediaID))
	}
	if err != nil {
		l.logf("file send failed (%s): %v", filepath.Base(path), err)
	}
}

var reSpaces = lazyre.New(`\s+`)

func answerText(parts []any) string {
	var texts []string
	completion := ""
	for _, p := range parts {
		o, _ := jsonx.AsObject(p)
		if o == nil || jsonx.Truthy(o.Val("parentToolCallId")) {
			continue
		}
		typ := o.Val("type")
		if t, ok := o.Val("text").(string); ok && (typ == "text" || typ == "output_text") {
			texts = append(texts, t)
		}
		if completion == "" && typ == "tool-AttemptCompletion" {
			if out := subObject(o, "output"); out != nil {
				if r, ok := out.Val("result").(string); ok {
					completion = strings.TrimSpace(r)
				}
			}
		}
	}
	text := strings.TrimSpace(strings.Join(texts, "\n"))
	if completion != "" && !strings.Contains(reSpaces.ReplaceAllString(text, " "), reSpaces.ReplaceAllString(completion, " ")) {
		if text == "" {
			return completion
		}
		return text + "\n" + completion
	}
	return text
}

var (
	filePathRe = lazyre.New("(?i)(?:^|[\\s(（`\"'])((?:/|[a-z]:[\\\\/])[^\\s`\"'<>()（）\\[\\]{}]+\\.(?:jpe?g|png|gif|webp|pdf|zip|csv|xlsx?|docx?|pptx?|txt|md|mp3|mp4|wav|ogg|m4a))")
)

func attachableFile(p string) bool {
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	return st.Size() >= minUploadBytes && st.Size() <= maxUploadBytes
}

func splitAnswer(text string) (string, []string) {
	var files []string
	seen := map[string]bool{}
	for _, m := range filePathRe.FindAllStringSubmatchIndex(text, -1) {
		p := text[m[2]:m[3]]
		if seen[p] {
			continue
		}
		if !attachableFile(p) {
			continue
		}
		seen[p] = true
		files = append(files, p)
	}
	if len(files) == 0 {
		return text, nil
	}
	for _, p := range files {
		text = strings.ReplaceAll(text, "`"+p+"`", "")
		text = strings.ReplaceAll(text, p, "")
	}
	return strings.TrimSpace(text), files
}
