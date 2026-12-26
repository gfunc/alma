package wecom

// bridge.go is the channel: each chat (a direct chat, or a group message
// that mentions the bot) is an Alma thread (platform "wecom" in
// channel_mappings); a message starts a turn over /ws/threads, or steers
// the one running. A direct chat's answer streams into the message's
// bubble; a group's is one reply at the end, so that a NO_REPLY from the
// model is not sent at all (a bubble, once started, cannot be unsent).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/internal/chanops"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/lazyre"
)

const (
	turnMax       = 60 * time.Minute
	maxReplyChars = 30000
	seenMax       = 10000

	helpText = "/new — start a new conversation (新对话)\n/help — this help"
)

// Group is the routes' group name.
const Group = "wecom"

// attachment is a file a user sent: where to fetch it, and its key.
type attachment struct {
	kind        string // image, file, video, voice
	url, aesKey string
}

// msg is a message the gateway pushed (an aibot_msg_callback).
type msg struct {
	reqID  string
	msgID  string
	chatID string // a group's chatid ("" in a direct chat)
	chatTp string // single, group
	userID string // from.userid
	msgTp  string // text, image, mixed, voice, file, video

	text string // the text, a mixed message's texts, a voice's transcript
	atts []attachment
}

// group says whether it came from a group.
func (m *msg) group() bool { return m.chatTp == "group" }

// chat is where its answer goes: the group's chatid, or the sender.
func (m *msg) chat() string {
	if m.group() {
		return m.chatID
	}
	return m.userID
}

// parseMsg reads a pushed message's body (the Node SDK's BaseMessage).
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
	// A quote stands in for the text when the user only mentioned the bot.
	if strings.Join(texts, "") == "" {
		if q, ok := body["quote"].(map[string]any); ok {
			texts = append(texts, content(q, "text"), content(q, "voice"))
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

// first says whether a message id is new.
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

// turn is a thread's running turn.
type turn struct {
	threadID string
	chatID   string
	reqID    string // the message that started it (a group's reply goes on it)
	group    bool
	stream   *stream // nil in a group
	started  time.Time

	mu   sync.Mutex
	text string // the text streamed so far
}

func (t *turn) snapshotText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.text
}

// turnBook is the threads with a running turn.
type turnBook struct {
	mu   sync.Mutex
	byID map[string]*turn
}

func (b *turnBook) get(threadID string) *turn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.byID[threadID]
}

// put notes the turn, forgetting the ones that ran out of time.
func (b *turnBook) put(t *turn, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.byID == nil {
		b.byID = map[string]*turn{}
	}
	for id, other := range b.byID {
		if now.Sub(other.started) > turnMax {
			delete(b.byID, id)
		}
	}
	b.byID[t.threadID] = t
}

// count is how many threads have a running turn.
func (b *turnBook) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.byID)
}

// take is the thread's turn, and no longer the book's.
func (b *turnBook) take(threadID string) *turn {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.byID[threadID]
	delete(b.byID, threadID)
	return t
}

// detachAll marks every running turn's stream over: their connection is
// gone, so their final text goes as a message of the bot's own.
func (b *turnBook) detachAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range b.byID {
		if t.stream != nil {
			t.stream.detach()
		}
	}
}

// threadsLink is the /ws/threads connection: open or not, and its out queue.
type threadsLink struct {
	mu   sync.Mutex
	open bool
	out  chan []byte
}

// inboxLoop is the bridge: one pushed message at a time.
func (l *link) inboxLoop() {
	for {
		select {
		case <-l.ctx.Done():
			return
		case f := <-l.inbox:
			m, ok := parseMsg(f.Headers.ReqID, f)
			if !ok || !l.seen.first(m.msgID) {
				continue
			}
			if !l.admit(m) {
				l.logf("ignored a %s message from %s in %s: not on the allowlist, or not a mention",
					m.msgTp, m.userID, orString(m.chatID, "a direct chat"))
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

// str is v as a string ("" for anything else: jsonx.ToString would say
// "null").
func str(v any) string {
	s, _ := v.(string)
	return s
}

// session is the live connection of this lifetime (nil between two dials).
func (l *link) session() *session {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sess
}

// admit says whether the sender and the chat are welcome. WeCom delivers
// a group message to the bot only when it mentions it, and takes the
// mention out of the text; so under mentionOnly a group's text and mixed
// messages are the mentions, and the rest is turned away. Under the
// allowlist, a direct chat's sender must be allowed; a group must be
// allowed when any group is (the list is then the whole rule for groups),
// and otherwise its sender must be.
func (l *link) admit(m *msg) bool {
	set := l.settings()
	if m.group() && set.MentionOnly && m.msgTp != "text" && m.msgTp != "mixed" {
		return false
	}
	if !set.AllowlistOnly {
		return true
	}
	if m.group() && len(set.AllowedChatIDs) > 0 {
		return slices.Contains(set.AllowedChatIDs, m.chatID)
	}
	return slices.Contains(set.AllowedUserIDs, m.userID)
}

// handle is one welcome message: a command, or a turn.
func (l *link) handle(m *msg) error {
	if m.msgTp == "text" || m.msgTp == "mixed" {
		switch strings.ToLower(strings.TrimSpace(m.text)) {
		case "/new", "/reset", "/clear":
			if err := l.endMapping(m.chat()); err != nil {
				return err
			}
			return l.replyOnce(m.reqID, m.chat(), "✅ New conversation started (已开始新对话)")
		case "/help", "/start":
			return l.replyOnce(m.reqID, m.chat(), helpText)
		}
	}
	var images, notes []string
	for _, a := range m.atts {
		if a.url == "" {
			notes = append(notes, "[The user sent a "+a.kind+" that could not be downloaded]")
			continue
		}
		if a.kind == "voice" && m.text != "" {
			continue // the transcript is the message
		}
		dir := filepath.Join(l.s.cfg.DataDir, "wecom", "downloads", shortHash(m.chat()))
		ctx, cancel := context.WithTimeout(l.ctx, 2*time.Minute)
		p, err := l.download(ctx, a.url, a.aesKey, dir, a.kind+"-"+safeName(m.msgID))
		cancel()
		if err != nil {
			l.logf("the %s of message %s could not be downloaded: %v", a.kind, m.msgID, err)
			notes = append(notes, "[The user sent a "+a.kind+" that could not be downloaded]")
			continue
		}
		switch a.kind {
		case "image":
			images = append(images, p)
		case "voice":
			notes = append(notes, "[The user sent a voice message with no transcript; the audio is at: "+p+"]")
		default:
			notes = append(notes, "[The user sent a "+a.kind+": "+p+"]")
		}
	}
	text := m.text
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

// replyOnce answers a message with markdown, on its req_id (a group's
// reply, a command's answer).
func (l *link) replyOnce(reqID, chatID, text string) error {
	c := l.session()
	if c == nil {
		return fmt.Errorf("%w (state %s)", errNotConnected, l.s.Status().State)
	}
	_, err := l.reply(l.ctx, c, chatID, reqID, markdownBody(text))
	return err
}

// shortHash is a chat's directory name under the download directory.
func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func orString(v, or string) string {
	if v == "" {
		return or
	}
	return v
}

// ── Alma side ──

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

// or is a || b || ….
func or(vs ...any) any {
	for _, v := range vs {
		if jsonx.Truthy(v) {
			return v
		}
	}
	return vs[len(vs)-1]
}

// mapping is the chat's thread, made (with its mapping) when it has none.
func (l *link) mapping(chatID, sender, title string, model, workspaceID any) (string, error) {
	db, err := l.db()
	if err != nil {
		return "", err
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	var threadID string
	err = db.QueryRowContext(ctx, `SELECT thread_id FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 ORDER BY updated_at DESC LIMIT 1`, Platform, chatID).Scan(&threadID)
	if err == nil {
		return threadID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	threadID, err = chanops.CreateThread(ctx, db, title, model, workspaceID, nil)
	if err != nil {
		return "", err
	}
	now := l.s.cfg.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
		randomUUID(), Platform, chatID, "wecom:"+sender, threadID, now, now); err != nil {
		return "", err
	}
	return threadID, nil
}

// endMapping is /new: the chat's next message starts a new thread.
func (l *link) endMapping(chatID string) error {
	db, err := l.db()
	if err != nil {
		return err
	}
	ctx, cancel := l.opCtx()
	defer cancel()
	now := l.s.cfg.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	_, err = db.ExecContext(ctx, `UPDATE channel_mappings SET is_active = 0, updated_at = ? WHERE platform = ? AND external_chat_id = ? AND is_active = 1`, now, Platform, chatID)
	return err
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

// dispatch starts a turn on the chat's thread, or steers the running one.
func (l *link) dispatch(m *msg, text string, images []string) error {
	set := l.settings()
	ctx, cancel := l.opCtx()
	st := l.s.settings(ctx)
	cancel()
	own := any(nil)
	if set.DefaultModel != "" {
		own = set.DefaultModel
	}
	defaultModel := or(own, subObject(st, "chat").Val("defaultModel"))
	var workspaceID any
	if db, err := l.db(); err == nil {
		ctx, cancel := l.opCtx()
		if id, err := chanops.Workspace(ctx, db, st, l.s.cfg.DataDir, Platform, m.chat()); err == nil && id != "" {
			workspaceID = id
		}
		cancel()
	}
	name := "Chat"
	if m.group() {
		name = m.chatID
	} else if m.userID != "" {
		name = m.userID
	}
	threadID, err := l.mapping(m.chat(), m.userID, "WeCom · "+name, defaultModel, workspaceID)
	if err != nil {
		return err
	}
	model := or(own, l.threadModel(threadID), defaultModel)
	if !jsonx.Truthy(model) {
		return errors.New("no model configured. Please set a default model in Alma settings (请在 Alma 设置中选择默认模型)")
	}
	if !l.wsIsOpen() {
		l.waitForSocket()
	}
	if !l.wsIsOpen() {
		return errors.New("Alma connection not available (Alma 内部连接不可用，请稍后重试)")
	}
	c := l.session()
	if c == nil {
		return fmt.Errorf("%w (state %s)", errNotConnected, l.s.Status().State)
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
	l.mu.Lock()
	t := l.turns.get(threadID)
	if t != nil {
		l.mu.Unlock()
		return l.wsSend("steer_generation", obj("threadId", threadID, "model", model, "userMessage", userMessage, "source", Platform))
	}
	t = &turn{threadID: threadID, chatID: m.chat(), reqID: m.reqID, group: m.group(), started: l.s.cfg.Now()}
	if !m.group() {
		t.stream = l.newStream(c, m.reqID, m.chat())
	}
	l.turns.put(t, l.s.cfg.Now())
	l.mu.Unlock()
	if t.stream != nil {
		t.stream.start()
	}
	err = l.wsSend("generate_response", obj("threadId", threadID, "model", model, "userMessage", userMessage, "ephemeralContext", l.ephemeral(m), "source", Platform))
	if err != nil {
		l.turns.take(threadID)
		if t.stream != nil {
			_ = t.stream.finish("⚠️ " + err.Error())
		}
	}
	return err
}

func subObject(o *jsonx.Object, k string) *jsonx.Object {
	v, _ := jsonx.AsObject(o.Val(k))
	return v
}

// ephemeral is the turn's note on where the message came from, and
// whether its sender is the owner (settings.wecom.ownerId).
func (l *link) ephemeral(m *msg) string {
	set := l.settings()
	e := "[System: The user is chatting via WeCom (企业微信), sender userid: wecom:" + m.userID + ", chatId: " + m.chat()
	if m.group() {
		e += `, a group chat; each message starts with who said it, and you only see the messages that @-mention you`
	} else {
		e += ", a one-to-one chat"
	}
	if set.OwnerID != "" && m.userID == set.OwnerID {
		e += "; the sender is the bot's owner"
	} else {
		e += "; the sender is not the owner"
	}
	return e + ". WeCom is just the communication channel; you live on the user's computer with full access to it." +
		" Your text reply is sent back to this chat automatically as WeCom Markdown (headings, bold, lists, links and code work; tables do not) — do not send it yourself." +
		" Any absolute path of an existing image or document in your reply is sent as an attachment." +
		" To send something to this chat at another time, use `alma send text --platform wecom --chat \"" + m.chat() + "\" \"<text>\"` or `alma send file --platform wecom --chat \"" + m.chat() + "\" <path>`." +
		" Keep replies concise — this is chat. In a group, reply exactly NO_REPLY when the message needs no answer." +
		" ALWAYS reply in the language the user writes in.]"
}

func (l *link) waitForSocket() {
	deadline := time.Now().Add(10 * time.Second)
	for !l.wsIsOpen() && time.Now().Before(deadline) && l.ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
}

// --- /ws/threads ---

var errWSClosed = errors.New("WebSocket is not open")

func (l *link) wsIsOpen() bool {
	l.ws.mu.Lock()
	defer l.ws.mu.Unlock()
	return l.ws.open
}

func (l *link) wsSend(typ string, data *jsonx.Object) error {
	raw := jsonx.Marshal(obj("type", typ, "data", data))
	l.ws.mu.Lock()
	defer l.ws.mu.Unlock()
	if !l.ws.open {
		return errWSClosed
	}
	select {
	case l.ws.out <- raw:
		return nil
	default:
		return errors.New("WebSocket send queue full")
	}
}

// wsLoop keeps /ws/threads open: again after 1 s, doubling to 30 s; a
// connection that opens resets the delay.
func (l *link) wsLoop() {
	l.ws.out = make(chan []byte, 64)
	attempts := 0
	for l.ctx.Err() == nil {
		if l.wsConnectOnce() {
			attempts = 0
		}
		if l.ctx.Err() != nil {
			return
		}
		delay := min(time.Second<<min(attempts, 5), 30*time.Second)
		attempts++
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(delay):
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
	conn, _, err := websocket.Dial(dctx, wsURL, nil)
	dcancel()
	if err != nil {
		l.logf("WS error: %v", err)
		return false
	}
	conn.SetReadLimit(64 << 20)
	defer conn.CloseNow()
	l.ws.mu.Lock()
	l.ws.open = true
	for len(l.ws.out) > 0 {
		<-l.ws.out
	}
	l.ws.mu.Unlock()
	defer func() {
		l.ws.mu.Lock()
		l.ws.open = false
		l.ws.mu.Unlock()
	}()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-l.ctx.Done():
				return
			case <-done:
				return
			case raw := <-l.ws.out:
				wctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
				err := conn.Write(wctx, websocket.MessageText, raw)
				cancel()
				if err != nil {
					conn.CloseNow()
					return
				}
			}
		}
	}()
	for {
		_, data, err := conn.Read(l.ctx)
		if err != nil {
			return true
		}
		v, err := jsonx.Parse(data)
		if err != nil {
			continue
		}
		m, _ := jsonx.AsObject(v)
		l.handleWS(m)
	}
}

// handleWS is one frame from /ws/threads: the reply's text as it streams,
// and how the generation ended.
func (l *link) handleWS(m *jsonx.Object) {
	if m == nil {
		return
	}
	data := subObject(m, "data")
	if data == nil {
		return
	}
	threadID := str(data.Val("threadId"))
	if threadID == "" {
		return
	}
	switch m.Val("type") {
	case "message_added":
		if text := firstText(data.Val("message")); text != "" {
			l.noteText(threadID, text, false)
		}
	case "message_delta":
		deltas, _ := data.Val("deltas").([]any)
		for _, d := range deltas {
			if text := deltaText(d); text != "" {
				l.noteText(threadID, text, true)
			}
		}
	case "generation_completed":
		go l.complete(threadID, str(data.Val("assistantMessageId")))
	case "generation_error":
		go l.fail(threadID, str(data.Val("error")))
	case "generation_stopped":
		go l.stopped(threadID)
	}
}

// noteText brings the turn's reply text to its bubble.
func (l *link) noteText(threadID, text string, more bool) {
	t := l.turns.get(threadID)
	if t == nil || t.stream == nil {
		return
	}
	t.mu.Lock()
	if more {
		t.text += text
	} else {
		t.text = text
	}
	current := t.text
	t.mu.Unlock()
	t.stream.update(current)
}

// isReplyText is a part type whose text is the reply's.
func isReplyText(t string) bool { return t == "text" || t == "output_text" }

// deltaText is the reply text one delta carries ("" when it carries none),
// as telegrambridge reads them.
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

// firstText is the reply text in the row a message_added carries (its
// first chunk; deltas only follow it).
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

// complete sends the turn's answer to its chat.
func (l *link) complete(threadID, assistantMessageID string) {
	t := l.turns.take(threadID)
	if t == nil {
		return
	}
	text := t.snapshotText()
	if db, err := l.db(); err == nil {
		ctx, cancel := l.opCtx()
		if m, err := chanops.AssistantMessage(ctx, db, threadID, assistantMessageID); err == nil && m != nil {
			parts, _ := m.Val("parts").([]any)
			if s := answerText(parts); s != "" {
				text = s
			}
		}
		cancel()
	}
	if cut := cut16(text, maxReplyChars); cut != text {
		text = cut + "\n…"
	}
	text, files := splitAnswer(text)
	if t.group && len(files) == 0 && chanops.IsSilentReply(text) {
		l.logf("the group's reply is NO_REPLY: nothing is sent")
		return
	}
	if t.stream != nil {
		if err := t.stream.finish(text); err != nil {
			l.logf("the reply to %s could not be sent: %v", t.chatID, err)
		}
	} else if text != "" {
		if err := l.replyOnce(t.reqID, t.chatID, text); err != nil {
			l.logf("the reply to %s could not be sent: %v", t.chatID, err)
		}
	}
	for _, f := range files {
		l.sendAttachment(t.chatID, f)
	}
}

// fail sends the turn's error to its chat; a group does not hear of an
// empty stream (routine chatter, telegrambridge's rule).
func (l *link) fail(threadID, errText string) {
	t := l.turns.take(threadID)
	if t == nil {
		return
	}
	if errText == "" {
		errText = "Unknown error"
	}
	if t.group && chanops.IsEmptyStreamError(errText) {
		return
	}
	note := "⚠️ " + errText
	if t.stream != nil {
		if err := t.stream.finish(note); err != nil {
			l.logf("the error note to %s could not be sent: %v", t.chatID, err)
		}
	} else if err := l.replyOnce(t.reqID, t.chatID, note); err != nil {
		l.logf("the error note to %s could not be sent: %v", t.chatID, err)
	}
}

// stopped ends the turn the user stopped from Alma; a bubble has to end
// with something visible, a group hears nothing.
func (l *link) stopped(threadID string) {
	t := l.turns.take(threadID)
	if t == nil || t.stream == nil {
		return
	}
	if err := t.stream.finish("⏹️ 已停止 (stopped)"); err != nil {
		l.logf("the stop note to %s could not be sent: %v", t.chatID, err)
	}
}

// sendAttachment uploads a file the answer named and pushes it to the chat.
func (l *link) sendAttachment(chatID, path string) {
	c := l.session()
	if c == nil {
		l.logf("%s could not be sent: the bot is not connected", path)
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Minute)
	defer cancel()
	mediaID, err := l.upload(ctx, c, path)
	if err == nil {
		var st os.FileInfo
		st, err = os.Stat(path)
		if err == nil {
			_, err = l.proactive(ctx, c, chatID, mediaBody(mediaKind(path, st.Size()), mediaID))
		}
	}
	if err != nil {
		l.logf("file send failed (%s): %v", path, err)
	}
}

var reSpaces = lazyre.New(`\s+`)

// AnswerText is a turn's answer: its text parts, and an AttemptCompletion
// result the text does not already hold.
func AnswerText(parts []any) string { return answerText(parts) }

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

// splitAnswer takes out of an answer the absolute paths of files that
// exist (each once), leaving the rest of the text.
func splitAnswer(text string) (string, []string) {
	var files []string
	seen := map[string]bool{}
	for _, m := range filePathRe.FindAllStringSubmatchIndex(text, -1) {
		p := text[m[2]:m[3]]
		if seen[p] {
			continue
		}
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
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

// cut16 is s.slice(0, n) in UTF-16 units.
func cut16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}
