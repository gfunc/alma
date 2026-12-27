package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// u5FakeGW is an in-process loopback fake WeCom AI Bot WS gateway for server
// unit tests. Never dials any external host; client always connects to 127.0.0.1.
type u5FakeGW struct {
	URL string
	srv *httptest.Server

	mu          sync.Mutex
	wmu         sync.Mutex
	dials       int
	authed      int
	conns       map[*websocket.Conn]bool
	cur         *websocket.Conn
	frames      []map[string]any
	raws        []string
	closeCodes  []int
	authCode    int
	omitErr     bool
	holdSub     bool
	wrongSubReq bool
	nextID      int
}

func newU5FakeGW(t *testing.T) *u5FakeGW {
	t.Helper()
	g := &u5FakeGW{conns: map[*websocket.Conn]bool{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	g.URL = "ws" + strings.TrimPrefix(g.srv.URL, "http")
	t.Cleanup(func() { g.closeAll() })
	return g
}

func (g *u5FakeGW) closeAll() {
	g.mu.Lock()
	cs := make([]*websocket.Conn, 0, len(g.conns))
	for c := range g.conns {
		cs = append(cs, c)
	}
	g.mu.Unlock()
	for _, c := range cs {
		_ = c.CloseNow()
	}
	g.srv.Close()
}

func (g *u5FakeGW) write(c *websocket.Conn, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	g.wmu.Lock()
	defer g.wmu.Unlock()
	wctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = c.Write(wctx, websocket.MessageText, raw)
}

func (g *u5FakeGW) serve(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(64 << 20)
	g.mu.Lock()
	g.dials++
	g.conns[c] = true
	g.cur = c
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.conns, c)
		if g.cur == c {
			g.cur = nil
			for oc := range g.conns {
				g.cur = oc
			}
		}
		g.mu.Unlock()
	}()

	for {
		_, raw, err := c.Read(r.Context())
		if err != nil {
			g.mu.Lock()
			g.closeCodes = append(g.closeCodes, int(websocket.CloseStatus(err)))
			g.mu.Unlock()
			return
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		cmd, _ := m["cmd"].(string)
		g.mu.Lock()
		g.frames = append(g.frames, m)
		g.raws = append(g.raws, string(raw))
		omitErr, holdSub, wrongReq, authCode := g.omitErr, g.holdSub, g.wrongSubReq, g.authCode
		g.mu.Unlock()

		reqID := ""
		if h, ok := m["headers"].(map[string]any); ok {
			reqID, _ = h["req_id"].(string)
		}
		ack := map[string]any{"headers": map[string]any{"req_id": reqID}, "errcode": 0, "errmsg": "ok"}
		switch cmd {
		case "aibot_subscribe":
			if wrongReq {
				ack["headers"] = map[string]any{"req_id": "forged-wrong-req-id-u5"}
				ack["errcode"] = 0
			} else if omitErr {
				delete(ack, "errcode")
			} else {
				ack["errcode"] = authCode
			}
			if holdSub && wrongReq == false && omitErr == false && authCode == 0 {
				continue
			}
			g.write(c, ack)
			if !omitErr && authCode == 0 {
				g.mu.Lock()
				g.authed++
				g.mu.Unlock()
			}
		case "ping", "aibot_respond_msg", "aibot_send_msg":
			g.write(c, ack)
		case "aibot_upload_media_init":
			ack["body"] = map[string]any{"upload_id": "up-u5-" + reqID}
			g.write(c, ack)
		case "aibot_upload_media_chunk":
			g.write(c, ack)
		case "aibot_upload_media_finish":
			upID := ""
			if b, ok := m["body"].(map[string]any); ok {
				upID, _ = b["upload_id"].(string)
			}
			ack["body"] = map[string]any{"media_id": "media-u5-" + upID, "type": "file", "created_at": "2026-12-27T00:00:00Z"}
			g.write(c, ack)
		default:
			g.write(c, ack)
		}
	}
}

func (g *u5FakeGW) pushCallback(body map[string]any) bool {
	g.mu.Lock()
	c := g.cur
	g.nextID++
	id := "cb-u5-" + strconv.Itoa(g.nextID)
	g.mu.Unlock()
	if c == nil {
		return false
	}
	g.write(c, map[string]any{"cmd": "aibot_msg_callback", "headers": map[string]any{"req_id": id}, "body": body})
	return true
}

func (g *u5FakeGW) rawList(cmd string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for i, m := range g.frames {
		c, _ := m["cmd"].(string)
		if cmd == "" || c == cmd {
			out = append(out, g.raws[i])
		}
	}
	return out
}

func (g *u5FakeGW) dialCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dials
}

func (g *u5FakeGW) closeCodesSeen() []int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]int(nil), g.closeCodes...)
}

func (g *u5FakeGW) setAuthBehavior(omitErr bool, authCode int, holdSub, wrongReq bool) {
	g.mu.Lock()
	g.omitErr, g.authCode, g.holdSub, g.wrongSubReq = omitErr, authCode, holdSub, wrongReq
	g.mu.Unlock()
}

// u5ThreadsWSRecorder accepts /ws/threads bridge sockets and records raw frames sent by the bridge.
type u5ThreadsWSRecorder struct {
	URL string
	srv *httptest.Server
	mu  sync.Mutex
	raw []string
}

func newU5ThreadsWSRecorder(t *testing.T) *u5ThreadsWSRecorder {
	t.Helper()
	r := &u5ThreadsWSRecorder{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(64 << 20)
		for {
			_, b, err := c.Read(req.Context())
			if err != nil {
				return
			}
			r.mu.Lock()
			r.raw = append(r.raw, string(b))
			r.mu.Unlock()
		}
	}))
	r.URL = "ws" + strings.TrimPrefix(r.srv.URL, "http")
	t.Cleanup(func() { r.srv.Close() })
	return r
}

func (r *u5ThreadsWSRecorder) framesContaining(sub string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, s := range r.raw {
		if strings.Contains(s, sub) {
			out = append(out, s)
		}
	}
	return out
}

func (r *u5ThreadsWSRecorder) allRaw() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.raw...)
}
