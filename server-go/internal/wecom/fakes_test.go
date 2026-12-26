package wecom

// fakes_test.go: an in-test fake WeCom (the long-connection gateway: the
// subscription, the heartbeat, pushed messages and events, the answers to
// replies, sends and uploads; never openws.work.weixin.qq.com), made-up
// credentials, a temp database and a fake /ws/threads.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

const (
	testBot    = "bot-test"
	testSecret = "s3cr3t-test-value-NOT-real"
	testModel  = "test-model"
	testOwner  = "A205820"
)

// waitFor polls cond (a test never sleeps a fixed while for an effect).
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ── fake gateway ──

// GWFrame is one frame the gateway took from the bot.
type GWFrame struct {
	At     time.Time // the fake clock, on receipt
	AtReal time.Time // the wall clock, on receipt
	F      frame
	Raw    string
}

// Body is the frame's body (nil for none).
func (g GWFrame) Body() map[string]any {
	m, _ := g.F.Body.(map[string]any)
	return m
}

// Str is body[k] as a string.
func (g GWFrame) Str(k string) string {
	s, _ := g.Body()[k].(string)
	return s
}

type FakeGateway struct {
	t   *testing.T
	URL string
	srv *httptest.Server

	mu        sync.Mutex
	conns     int // connections open
	authed    int // of them, authenticated
	maxAuthed int
	dials     int
	frames    []GWFrame
	fc        *FakeClock

	closeSeen int // the WebSocket close status the bot sent (-1 for none)
	authCode  int
	authMsg   string
	dropPings bool
	closeNow  bool            // drop right after the handshake: a dial that never authenticates
	hold      map[string]bool // commands whose answers wait for Release
	held      []*frame
	failAfter map[string]int // command → answers that were fine before FailCode
	failCode  int
	failMsg   string
	tried     map[string]int // command → answers so far
	uploads   map[string]string
	lastAuth  map[string]any

	conn *websocket.Conn
	wmu  sync.Mutex
}

func NewFakeGateway(t *testing.T, fc *FakeClock) *FakeGateway {
	g := &FakeGateway{t: t, fc: fc, closeSeen: -1, hold: map[string]bool{}, failAfter: map[string]int{}, tried: map[string]int{}, uploads: map[string]string{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	g.URL = "ws" + strings.TrimPrefix(g.srv.URL, "http")
	t.Cleanup(g.srv.Close)
	return g
}

func (g *FakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 20) // an upload's chunk is a frame of about 700 KB
	g.mu.Lock()
	g.conns++
	g.dials++
	g.mu.Unlock()
	authed := false
	defer func() {
		g.mu.Lock()
		g.conns--
		if authed {
			g.authed--
		}
		if g.conn == c {
			g.conn = nil
		}
		g.mu.Unlock()
	}()
	if g.closeNow {
		return
	}
	ctx := r.Context()
	for {
		_, raw, err := c.Read(ctx)
		if err != nil {
			g.mu.Lock()
			g.closeSeen = int(websocket.CloseStatus(err))
			g.mu.Unlock()
			return
		}
		var f frame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		rep, now := g.answer(c, &f, &authed)
		g.mu.Lock()
		g.frames = append(g.frames, GWFrame{At: g.fc.Now(), AtReal: time.Now(), F: f, Raw: string(raw)})
		g.mu.Unlock()
		if rep != nil && now {
			g.write(c, rep)
		}
	}
}

// answer is the gateway's reply to a frame; now is whether it goes out at
// once (a held one waits for Release).
func (g *FakeGateway) answer(c *websocket.Conn, f *frame, authed *bool) (rep *frame, now bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch f.CMD {
	case cmdSubscribe:
		g.lastAuth, _ = f.Body.(map[string]any)
		if g.authCode != 0 {
			return &frame{Headers: f.Headers, ErrCode: g.authCode, ErrMsg: g.authMsg}, true
		}
		g.authed++
		*authed = true
		if g.authed > g.maxAuthed {
			g.maxAuthed = g.authed
		}
		g.conn = c
		return &frame{Headers: f.Headers, ErrMsg: "ok"}, true
	case cmdPing:
		if g.dropPings {
			return nil, false
		}
		return &frame{Headers: f.Headers, ErrMsg: "ok"}, true
	case cmdRespond, cmdSend, cmdUploadInit, cmdUploadChunk, cmdUploadFinish:
		g.tried[f.CMD]++
		if lim, ok := g.failAfter[f.CMD]; ok && g.tried[f.CMD] > lim {
			return &frame{Headers: f.Headers, ErrCode: g.failCode, ErrMsg: g.failMsg}, true
		}
		rep = &frame{Headers: f.Headers, ErrMsg: "ok"}
		body, _ := f.Body.(map[string]any)
		switch f.CMD {
		case cmdUploadInit:
			id := fmt.Sprintf("up%d", g.tried[cmdUploadInit])
			g.uploads[f.Headers.ReqID] = id
			rep.Body = map[string]any{"upload_id": id}
		case cmdUploadFinish:
			up, _ := body["upload_id"].(string)
			rep.Body = map[string]any{"media_id": "media-" + up, "type": "file", "created_at": "2026-12-26T09:00:00Z"}
		}
		if g.hold[f.CMD] {
			g.held = append(g.held, rep)
			return nil, false
		}
		return rep, true
	}
	return nil, false
}

func (g *FakeGateway) write(c *websocket.Conn, f *frame) {
	raw, _ := json.Marshal(f)
	g.wmu.Lock()
	defer g.wmu.Unlock()
	if g.conn != c && g.conn != nil {
		return // a newer connection took over
	}
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Write(wctx, websocket.MessageText, raw)
}

// Release answers the n oldest held frames.
func (g *FakeGateway) Release(n int) {
	for ; n > 0; n-- {
		g.mu.Lock()
		if len(g.held) == 0 || g.conn == nil {
			g.mu.Unlock()
			return
		}
		rep, c := g.held[0], g.conn
		g.held = g.held[1:]
		g.mu.Unlock()
		g.write(c, rep)
	}
}

// Hold keeps a command's answers back.
func (g *FakeGateway) Hold(cmd string) {
	g.mu.Lock()
	g.hold[cmd] = true
	g.mu.Unlock()
}

// Push sends the bot a message (an aibot_msg_callback): its req_id.
func (g *FakeGateway) Push(t *testing.T, body map[string]any) string {
	req, _ := g.PushAt(t, body)
	return req
}

// PushAt is Push, with the moment the message went out (for a latency).
func (g *FakeGateway) PushAt(t *testing.T, body map[string]any) (string, time.Time) {
	t.Helper()
	req := newReqID("cb")
	g.send(t, &frame{CMD: cmdCallback, Headers: frameHeaders{ReqID: req}, Body: body})
	return req, time.Now()
}

// Kick is the server telling the bot another connection took it over,
// then dropping it.
func (g *FakeGateway) Kick(t *testing.T) {
	t.Helper()
	g.send(t, &frame{CMD: cmdEvent, Headers: frameHeaders{ReqID: newReqID("ev")},
		Body: map[string]any{"msgid": "ev1", "msgtype": "event", "chattype": "single", "event": map[string]any{"eventtype": eventKicked}}})
	g.Drop()
}

// Drop closes the connection without a word (a network drop).
func (g *FakeGateway) Drop() {
	g.mu.Lock()
	c := g.conn
	g.mu.Unlock()
	if c != nil {
		c.CloseNow()
	}
}

func (g *FakeGateway) send(t *testing.T, f *frame) {
	t.Helper()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	c := g.conn
	g.mu.Unlock()
	if c == nil {
		t.Fatal("the gateway has no authenticated connection")
	}
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.wmu.Lock()
	defer g.wmu.Unlock()
	if err := c.Write(wctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("gateway write: %v", err)
	}
}

func (g *FakeGateway) SetAuth(code int, msg string) {
	g.mu.Lock()
	g.authCode, g.authMsg = code, msg
	g.mu.Unlock()
}

func (g *FakeGateway) SetDropPings(v bool) {
	g.mu.Lock()
	g.dropPings = v
	g.mu.Unlock()
}

func (g *FakeGateway) SetCloseOnDial(v bool) {
	g.mu.Lock()
	g.closeNow = v
	g.mu.Unlock()
}

// FailAfter makes the command's answers fail with code once n of them
// were fine.
func (g *FakeGateway) FailAfter(cmd string, n, code int, msg string) {
	g.mu.Lock()
	g.failAfter[cmd], g.failCode, g.failMsg = n, code, msg
	g.mu.Unlock()
}

// Frames is every frame of a command ("" for the frames without one), in
// order.
func (g *FakeGateway) Frames(cmd string) []GWFrame {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []GWFrame
	for _, f := range g.frames {
		if f.F.CMD == cmd {
			out = append(out, f)
		}
	}
	return out
}

func (g *FakeGateway) Count(cmd string) int { return len(g.Frames(cmd)) }

// WaitFrames waits for n frames of a command.
func (g *FakeGateway) WaitFrames(t *testing.T, cmd string, n int) []GWFrame {
	t.Helper()
	waitFor(t, func() bool { return g.Count(cmd) >= n }, fmt.Sprintf("%d %s frames", n, cmd))
	return g.Frames(cmd)
}

// Settle waits until no frame of a command has come for a while.
func (g *FakeGateway) Settle(cmd string) {
	for {
		n, at := g.Count(cmd), time.Now()
		if time.Since(at) > 0 {
		}
		time.Sleep(30 * time.Millisecond)
		if g.Count(cmd) == n {
			return
		}
	}
}

// Stats is the dials so far, the authenticated connections now, and the
// most there were at once.
func (g *FakeGateway) Stats() (dials, authed, maxAuthed int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dials, g.authed, g.maxAuthed
}

// CloseStatus is the WebSocket close status the bot sent when its
// connection ended (-1 for none: an abort).
func (g *FakeGateway) CloseStatus() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closeSeen
}

func (g *FakeGateway) LastAuth() map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastAuth
}

// ChunkBytes reassembles an upload's chunks in index order.
func ChunkBytes(frames []GWFrame) ([]int, []byte) {
	type part struct {
		idx int
		b   []byte
	}
	var parts []part
	for _, f := range frames {
		raw, err := base64.StdEncoding.DecodeString(f.Str("base64_data"))
		if err != nil {
			continue
		}
		idx, _ := f.Body()["chunk_index"].(float64)
		parts = append(parts, part{int(idx), raw})
	}
	for i := 1; i < len(parts); i++ {
		for j := i; j > 0 && parts[j].idx < parts[j-1].idx; j-- {
			parts[j], parts[j-1] = parts[j-1], parts[j]
		}
	}
	var idxs []int
	var out []byte
	for _, p := range parts {
		idxs = append(idxs, p.idx)
		out = append(out, p.b...)
	}
	return idxs, out
}

// ── fake /ws/threads ──

type FakeThreads struct {
	t   *testing.T
	URL string
	srv *httptest.Server

	mu    sync.Mutex
	conn  *websocket.Conn
	inbox []map[string]any
	at    []time.Time // when each frame came in (for a latency)
	wmu   sync.Mutex
}

func NewFakeThreads(t *testing.T) *FakeThreads {
	f := &FakeThreads{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	f.URL = "ws" + strings.TrimPrefix(f.srv.URL, "http")
	t.Cleanup(f.srv.Close)
	return f
}

func (f *FakeThreads) serve(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	f.mu.Lock()
	f.conn = c
	f.mu.Unlock()
	ctx := r.Context()
	for {
		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		f.mu.Lock()
		f.inbox = append(f.inbox, m)
		f.at = append(f.at, time.Now())
		f.mu.Unlock()
	}
}

// Emit sends the bot a frame the way /ws/threads does.
func (f *FakeThreads) Emit(typ string, data map[string]any) {
	raw, _ := json.Marshal(map[string]any{"type": typ, "data": data})
	f.mu.Lock()
	c := f.conn
	f.mu.Unlock()
	if c == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.wmu.Lock()
	defer f.wmu.Unlock()
	_ = c.Write(wctx, websocket.MessageText, raw)
}

// Frames is what the bot sent, of a type ("" for all), in order.
func (f *FakeThreads) Frames(typ string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, m := range f.inbox {
		if typ == "" || m["type"] == typ {
			out = append(out, m)
		}
	}
	return out
}

// Times is when each frame came in, as Frames("") lists them.
func (f *FakeThreads) Times() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time{}, f.at...)
}

// Wait waits for a frame of a type and returns its data.
func (f *FakeThreads) Wait(t *testing.T, typ string) map[string]any {
	t.Helper()
	waitFor(t, func() bool { return len(f.Frames(typ)) > 0 }, "a "+typ+" frame")
	d, _ := f.Frames(typ)[0]["data"].(map[string]any)
	return d
}

// Delta streams more reply text (a text_append delta).
func (f *FakeThreads) Delta(threadID, messageID, text string) {
	f.Emit("message_delta", map[string]any{"threadId": threadID, "messageId": messageID,
		"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": text}}})
}

// ── rig ──

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) logf(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fmt.Fprintf(&b.b, format+"\n", args...)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type rig struct {
	gens     int // generate_response frames read so far
	t        *testing.T
	s        *Service
	fc       *FakeClock
	g        *FakeGateway
	th       *FakeThreads
	db       *sql.DB
	data     string
	logs     *syncBuffer
	settings string
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), store.DBFile)
	if _, err := schema.Migrate(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// wecomJSON is settings.wecom as the settings store holds it, with over
// on top of the defaults a saved WeCom section has.
func wecomJSON(over map[string]any) string {
	m := map[string]any{
		"enabled": true, "botId": testBot, "secret": testSecret, "defaultModel": testModel,
		"allowlistOnly": true, "allowedUserIds": []string{testOwner}, "allowedChatIds": []string{},
		"ownerId": testOwner, "mentionOnly": true,
	}
	for k, v := range over {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func rootJSON(wecom string) string {
	return `{"wecom":` + wecom + `,"chat":{"defaultModel":"` + testModel + `"}}`
}

func newRig(t *testing.T, settings string) *rig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	r := &rig{t: t, fc: NewFakeClock(), th: NewFakeThreads(t), db: testDB(t), data: t.TempDir(), logs: &syncBuffer{}, settings: settings}
	r.g = NewFakeGateway(t, r.fc)
	r.s = New(Config{
		DB:       func() *sql.DB { return r.db },
		Settings: func(context.Context) (*jsonx.Object, error) { return parseObj(t, r.settings), nil },
		DataDir:  r.data,
		WSURL:    func() string { return r.th.URL },
		Logf:     r.logs.logf,
		Now:      r.fc.Now,
		BotWSURL: r.g.URL,
		Backoff:  time.Second,
	})
	r.s.SetClock(r.fc)
	t.Cleanup(func() { _ = r.s.Close(context.Background()) })
	return r
}

func parseObj(t *testing.T, s string) *jsonx.Object {
	t.Helper()
	v, err := jsonx.Parse([]byte(s))
	if err != nil {
		t.Fatalf("parse settings %q: %v", s, err)
	}
	o, _ := jsonx.AsObject(v)
	return o
}

func (r *rig) setSettings(wecom string) {
	r.settings = rootJSON(wecom)
}

func (r *rig) apply(t *testing.T) {
	t.Helper()
	if err := r.s.ApplySettings(context.Background()); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
}

// start applies the enabled settings and waits for the connection.
func (r *rig) start(t *testing.T) {
	t.Helper()
	r.apply(t)
	r.waitState(t, StateConnected)
}

func (r *rig) waitState(t *testing.T, st State) Status {
	t.Helper()
	var got Status
	deadline := time.Now().Add(5 * time.Second)
	for got = r.s.Status(); got.State != st; got = r.s.Status() {
		if time.Now().After(deadline) {
			d, a, _ := r.g.Stats()
			t.Fatalf("state = %s (last error %q), want %s; dials %d, authenticated %d; logs:\n%s",
				got.State, got.LastError, st, d, a, r.logs.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
	return got
}

// dm is a direct-chat text message from a user.
func dm(from, id, text string) map[string]any {
	return map[string]any{"msgid": id, "aibotid": testBot, "chattype": "single",
		"from": map[string]any{"userid": from}, "msgtype": "text", "text": map[string]any{"content": text}}
}

// groupMsg is a group message (text unless tp says otherwise).
func groupMsg(chatID, from, id, tp, text string) map[string]any {
	m := map[string]any{"msgid": id, "aibotid": testBot, "chatid": chatID, "chattype": "group",
		"from": map[string]any{"userid": from}, "msgtype": tp}
	if tp == "text" {
		m["text"] = map[string]any{"content": text}
	}
	if tp == "mixed" {
		m["mixed"] = map[string]any{"msg_item": []any{map[string]any{"msgtype": "text", "text": map[string]any{"content": text}}}}
	}
	if tp == "image" {
		// A picture at an address nothing answers: the download fails.
		m["image"] = map[string]any{"url": "http://127.0.0.1:1/nope.png", "aeskey": "x"}
	}
	return m
}
