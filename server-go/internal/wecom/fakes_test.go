package wecom

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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

type GWFrame struct {
	At     time.Time
	AtReal time.Time
	F      frame
	Raw    string
}

func (g GWFrame) Body() map[string]any {
	m, _ := g.F.Body.(map[string]any)
	return m
}

func (g GWFrame) Str(k string) string {
	s, _ := g.Body()[k].(string)
	return s
}

type FakeGateway struct {
	t   *testing.T
	URL string
	srv *httptest.Server

	mu        sync.Mutex
	conns     int
	authed    int
	maxAuthed int
	dials     int
	frames    []GWFrame
	fc        *FakeClock

	closeSeen int
	authCode  int
	authMsg   string
	dropPings bool
	closeNow  bool
	hold      map[string]bool
	held      []map[string]any
	omitErr   map[string]bool
	failAfter map[string]int
	failCode  int
	failMsg   string
	tried     map[string]int
	uploads   map[string]string
	lastAuth  map[string]any

	conn *websocket.Conn
	wmu  sync.Mutex
}

func NewFakeGateway(t *testing.T, fc *FakeClock) *FakeGateway {
	g := &FakeGateway{t: t, fc: fc, closeSeen: -1, hold: map[string]bool{}, omitErr: map[string]bool{}, failAfter: map[string]int{}, tried: map[string]int{}, uploads: map[string]string{}}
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
	c.SetReadLimit(64 << 20)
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
	g.mu.Lock()
	closeNow := g.closeNow
	g.mu.Unlock()
	if closeNow {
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
			g.writeMap(c, rep)
		}
	}
}

func (g *FakeGateway) ackMap(f *frame, code int, msg string) map[string]any {
	m := map[string]any{
		"headers": map[string]any{"req_id": f.Headers.ReqID},
		"errcode": code,
		"errmsg":  msg,
	}
	if g.omitErr[f.CMD] {
		delete(m, "errcode")
	}
	return m
}

func (g *FakeGateway) answer(c *websocket.Conn, f *frame, authed *bool) (rep map[string]any, now bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch f.CMD {
	case cmdSubscribe:
		g.lastAuth, _ = f.Body.(map[string]any)
		if g.authCode != 0 {
			rep = g.ackMap(f, g.authCode, g.authMsg)
			if g.hold[f.CMD] {
				g.held = append(g.held, rep)
				return nil, false
			}
			return rep, true
		}
		g.authed++
		*authed = true
		if g.authed > g.maxAuthed {
			g.maxAuthed = g.authed
		}
		g.conn = c
		rep = g.ackMap(f, 0, "ok")
		if g.hold[f.CMD] {
			g.held = append(g.held, rep)
			return nil, false
		}
		return rep, true
	case cmdPing:
		if g.dropPings {
			return nil, false
		}
		return g.ackMap(f, 0, "ok"), true
	case cmdRespond, cmdSend, cmdUploadInit, cmdUploadChunk, cmdUploadFinish:
		g.tried[f.CMD]++
		if lim, ok := g.failAfter[f.CMD]; ok && g.tried[f.CMD] > lim {
			return g.ackMap(f, g.failCode, g.failMsg), true
		}
		rep = g.ackMap(f, 0, "ok")
		body, _ := f.Body.(map[string]any)
		switch f.CMD {
		case cmdUploadInit:
			id := fmt.Sprintf("up%d", g.tried[cmdUploadInit])
			g.uploads[f.Headers.ReqID] = id
			rep["body"] = map[string]any{"upload_id": id}
		case cmdUploadFinish:
			up, _ := body["upload_id"].(string)
			rep["body"] = map[string]any{"media_id": "media-" + up, "type": "file", "created_at": "2026-12-26T09:00:00Z"}
		}
		if g.hold[f.CMD] {
			g.held = append(g.held, rep)
			return nil, false
		}
		return rep, true
	}
	return nil, false
}

func (g *FakeGateway) writeMap(c *websocket.Conn, m map[string]any) {
	raw, _ := json.Marshal(m)
	g.wmu.Lock()
	defer g.wmu.Unlock()
	if g.conn != c && g.conn != nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Write(wctx, websocket.MessageText, raw)
}

// SendRaw sends one arbitrary JSON frame from the gateway to the bot.
func (g *FakeGateway) SendRaw(t *testing.T, m map[string]any) {
	t.Helper()
	raw, err := json.Marshal(m)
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
		t.Fatalf("gateway raw write: %v", err)
	}
}

// SetOmitErrCode makes acks to cmd omit the errcode field on the wire.
func (g *FakeGateway) SetOmitErrCode(cmd string, v bool) {
	g.mu.Lock()
	g.omitErr[cmd] = v
	g.mu.Unlock()
}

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
		g.writeMap(c, rep)
	}
}

func (g *FakeGateway) Hold(cmd string) {
	g.SetHold(cmd, true)
}

func (g *FakeGateway) SetHold(cmd string, v bool) {
	g.mu.Lock()
	g.hold[cmd] = v
	g.mu.Unlock()
}

func (g *FakeGateway) Push(t *testing.T, body map[string]any) string {
	req, _ := g.PushAt(t, body)
	return req
}

func (g *FakeGateway) PushAt(t *testing.T, body map[string]any) (string, time.Time) {
	t.Helper()
	req := newReqID("cb")
	at := time.Now()
	g.send(t, &frame{CMD: cmdCallback, Headers: frameHeaders{ReqID: req}, Body: body})
	return req, at
}

func (g *FakeGateway) Kick(t *testing.T) {
	t.Helper()
	g.send(t, &frame{CMD: cmdEvent, Headers: frameHeaders{ReqID: newReqID("ev")},
		Body: map[string]any{"msgid": "ev1", "msgtype": "event", "chattype": "single", "event": map[string]any{"eventtype": eventKicked}}})
	g.Drop()
}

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

func (g *FakeGateway) FailAfter(cmd string, n, code int, msg string) {
	g.mu.Lock()
	g.failAfter[cmd], g.failCode, g.failMsg = n, code, msg
	g.mu.Unlock()
}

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

func (g *FakeGateway) WaitFrames(t *testing.T, cmd string, n int) []GWFrame {
	t.Helper()
	waitFor(t, func() bool { return g.Count(cmd) >= n }, fmt.Sprintf("%d %s frames", n, cmd))
	return g.Frames(cmd)
}

func (g *FakeGateway) Settle(cmd string) {
	n := g.Count(cmd)
	deadline := time.Now().Add(30 * time.Millisecond)
	for time.Now().Before(deadline) {
		if g.Count(cmd) != n {
			n = g.Count(cmd)
			deadline = time.Now().Add(30 * time.Millisecond)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (g *FakeGateway) Stats() (dials, authed, maxAuthed int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dials, g.authed, g.maxAuthed
}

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

type FakeThreads struct {
	t   *testing.T
	URL string
	srv *httptest.Server

	mu           sync.Mutex
	conn         *websocket.Conn
	dials        int
	inbox        []map[string]any
	at           []time.Time
	wmu          sync.Mutex
	db           *sql.DB
	autoAccept   bool
	dropFirstGen bool
	refuse       bool
	acceptedOpt  map[string]string // optimisticId → user row id
	optRow       map[string]map[string]any
	opts         []string
	droppedOpts  []string
	runStatus    func(threadID string) map[string]any
}

func NewFakeThreads(t *testing.T) *FakeThreads {
	f := &FakeThreads{t: t, acceptedOpt: map[string]string{}, optRow: map[string]map[string]any{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	f.URL = "ws" + strings.TrimPrefix(f.srv.URL, "http")
	t.Cleanup(f.srv.Close)
	return f
}

func (f *FakeThreads) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	refuse := f.refuse
	f.mu.Unlock()
	if refuse {
		http.Error(w, "refused by the test", http.StatusServiceUnavailable)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		f.serveHTTP(w, r)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	f.mu.Lock()
	f.dials++
	f.conn = c
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		if f.conn == c {
			f.conn = nil
		}
		f.mu.Unlock()
	}()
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
		if m["type"] == "generate_response" {
			f.mu.Lock()
			drop := f.dropFirstGen
			if drop {
				f.dropFirstGen = false
			}
			d := mapField(m, "data")
			um := mapField(d, "userMessageMetadata")
			opt, _ := um["optimisticId"].(string)
			if drop {
				f.droppedOpts = append(f.droppedOpts, opt)
			}
			f.mu.Unlock()
			if drop {
				_ = c.Close(websocket.StatusNormalClosure, "drop before acceptance")
				return
			}
		}
		f.mu.Lock()
		f.inbox = append(f.inbox, m)
		f.at = append(f.at, time.Now())
		f.mu.Unlock()
		if m["type"] == "generate_response" {
			f.afterGenerate(c, m)
		}
	}
}

func mapField(m map[string]any, k string) map[string]any {
	v, _ := m[k].(map[string]any)
	return v
}

func (f *FakeThreads) afterGenerate(c *websocket.Conn, m map[string]any) {
	f.mu.Lock()
	auto := f.autoAccept
	db := f.db
	d := mapField(m, "data")
	threadID, _ := d["threadId"].(string)
	umMeta := mapField(d, "userMessageMetadata")
	opt, _ := umMeta["optimisticId"].(string)
	f.opts = append(f.opts, opt)
	if !auto || opt == "" {
		f.mu.Unlock()
		return
	}
	if rowID, ok := f.acceptedOpt[opt]; ok {
		row := f.optRow[opt]
		f.mu.Unlock()
		_ = rowID
		f.writeTo(c, map[string]any{"type": "message_added", "data": row})
		return
	}
	rowID := newReqID("user")
	meta := map[string]any{}
	for k, v := range umMeta {
		meta[k] = v
	}
	meta["optimisticId"] = opt
	um := mapField(d, "userMessage")
	userMsg := map[string]any{"id": rowID, "role": "user", "parts": um["parts"]}
	row := map[string]any{"id": rowID, "threadId": threadID, "message": userMsg, "metadata": meta}
	f.acceptedOpt[opt] = rowID
	f.optRow[opt] = row
	f.mu.Unlock()

	if db != nil {
		msgB, _ := json.Marshal(userMsg)
		metaB, _ := json.Marshal(meta)
		now := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
		_, _ = db.Exec(`INSERT INTO chat_messages (id, thread_id, message, timestamp, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			rowID, threadID, string(msgB), now, string(metaB), now, now)
		_, _ = db.Exec(`UPDATE chat_threads SET is_generating = 1 WHERE id = ?`, threadID)
	}
	f.writeTo(c, map[string]any{"type": "message_added", "data": row})
}

func (f *FakeThreads) writeTo(c *websocket.Conn, m map[string]any) {
	raw, _ := json.Marshal(m)
	f.wmu.Lock()
	defer f.wmu.Unlock()
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Write(wctx, websocket.MessageText, raw)
}

func (f *FakeThreads) serveHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/threads/") && strings.HasSuffix(p, "/run-status") {
		threadID := strings.TrimSuffix(strings.TrimPrefix(p, "/api/threads/"), "/run-status")
		f.mu.Lock()
		fn := f.runStatus
		db := f.db
		f.mu.Unlock()
		out := map[string]any{"id": threadID, "busy": false, "state": "idle"}
		if fn != nil {
			out = fn(threadID)
		} else if db != nil {
			var gen bool
			if db.QueryRow(`SELECT is_generating FROM chat_threads WHERE id = ?`, threadID).Scan(&gen) == nil && gen {
				out["busy"] = true
				out["state"] = "running"
				out["activity"] = map[string]any{"generating": true}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	http.NotFound(w, r)
}

func (f *FakeThreads) SetRunStatus(fn func(threadID string) map[string]any) {
	f.mu.Lock()
	f.runStatus = fn
	f.mu.Unlock()
}

func (f *FakeThreads) Drop() {
	f.mu.Lock()
	c := f.conn
	f.conn = nil
	f.mu.Unlock()
	if c != nil {
		c.CloseNow()
	}
}

// SetRefuse makes the server turn the bridge's dials away until cleared:
// the bridge has no socket to the server meanwhile.
func (f *FakeThreads) SetRefuse(v bool) {
	f.mu.Lock()
	f.refuse = v
	f.mu.Unlock()
}

func (f *FakeThreads) Dials() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

func (f *FakeThreads) SetDropFirstGenerate(v bool) {
	f.mu.Lock()
	f.dropFirstGen = v
	f.mu.Unlock()
}

func (f *FakeThreads) DroppedOpts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.droppedOpts...)
}

func (f *FakeThreads) Opts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.opts...)
}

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

func (f *FakeThreads) Times() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time{}, f.at...)
}

func (f *FakeThreads) Wait(t *testing.T, typ string) map[string]any {
	t.Helper()
	waitFor(t, func() bool { return len(f.Frames(typ)) > 0 }, "a "+typ+" frame")
	d, _ := f.Frames(typ)[0]["data"].(map[string]any)
	return d
}

func (f *FakeThreads) Delta(threadID, messageID, text string) {
	f.Emit("message_delta", map[string]any{"threadId": threadID, "messageId": messageID,
		"deltas": []any{map[string]any{"type": "text_append", "partType": "text", "text": text}}})
}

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
	gens     int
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

var (
	tplDBDir  string
	tplDBPath string
	tplDBErr  error
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "wecom-testdb-tpl-")
	if err != nil {
		tplDBErr = err
	} else {
		tplDBDir = dir
		tplDBPath = filepath.Join(dir, store.DBFile)
		_, tplDBErr = schema.Migrate(context.Background(), tplDBPath)
	}
	code := m.Run()
	if tplDBDir != "" {
		_ = os.RemoveAll(tplDBDir)
	}
	os.Exit(code)
}

func NewTestDB(t *testing.T) *sql.DB {
	t.Helper()
	if tplDBErr != nil {
		t.Fatalf("template schema migrate: %v", tplDBErr)
	}
	path := filepath.Join(t.TempDir(), store.DBFile)
	raw, err := os.ReadFile(tplDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	return NewTestDB(t)
}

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
	return newRigWith(t, settings, nil)
}

// newRigWith is newRig with extra service config (a chat's binding resolver).
func newRigWith(t *testing.T, settings string, extra func(*Config)) *rig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	r := &rig{t: t, fc: NewFakeClock(), th: NewFakeThreads(t), db: testDB(t), data: t.TempDir(), logs: &syncBuffer{}, settings: settings}
	r.th.db = r.db
	r.th.autoAccept = true
	r.g = NewFakeGateway(t, r.fc)
	cfg := Config{
		DB:       func() *sql.DB { return r.db },
		Settings: func(context.Context) (*jsonx.Object, error) { return parseObj(t, r.settings), nil },
		DataDir:  r.data,
		WSURL:    func() string { return r.th.URL },
		Logf:     r.logs.logf,
		Now:      r.fc.Now,
		BotWSURL: r.g.URL,
		Backoff:  time.Second,
	}
	if extra != nil {
		extra(&cfg)
	}
	r.s = New(cfg)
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

func dm(from, id, text string) map[string]any {
	return map[string]any{"msgid": id, "aibotid": testBot, "chattype": "single",
		"from": map[string]any{"userid": from}, "msgtype": "text", "text": map[string]any{"content": text}}
}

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
		m["image"] = map[string]any{"url": "http://127.0.0.1:1/nope.png", "aeskey": "x"}
	}
	return m
}
