package memories

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
)

const ovTestSchema = `
CREATE TABLE IF NOT EXISTS chat_threads (id TEXT PRIMARY KEY, is_incognito INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS memories (id TEXT PRIMARY KEY, content TEXT NOT NULL, metadata TEXT NOT NULL, thread_id TEXT REFERENCES chat_threads(id) ON DELETE SET NULL, message_id TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, user_id TEXT);
CREATE TABLE IF NOT EXISTS memory_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS memory_archive (id TEXT PRIMARY KEY, original_id TEXT NOT NULL, content TEXT NOT NULL, metadata TEXT NOT NULL, thread_id TEXT, message_id TEXT, user_id TEXT, original_created_at TEXT NOT NULL, original_updated_at TEXT NOT NULL, archived_at TEXT NOT NULL, archived_reason TEXT NOT NULL, archived_by TEXT NOT NULL, merged_into TEXT);
CREATE TABLE IF NOT EXISTS memory_sleep_runs (id TEXT PRIMARY KEY, started_at TEXT NOT NULL, ended_at TEXT, status TEXT NOT NULL, trigger TEXT NOT NULL, examined INTEGER NOT NULL DEFAULT 0, archived_exact INTEGER NOT NULL DEFAULT 0, archived_expired INTEGER NOT NULL DEFAULT 0, archived_orphan INTEGER NOT NULL DEFAULT 0, archived_similarity INTEGER NOT NULL DEFAULT 0, archived_llm INTEGER NOT NULL DEFAULT 0, error TEXT, input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0);
CREATE VIRTUAL TABLE IF NOT EXISTS memory_embeddings USING vec0(memory_id TEXT PRIMARY KEY, embedding FLOAT[1536]);
CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL);
`

func ovRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func ovParseTestURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid OpenViking test URL %q", raw)
	}
	portStr := u.Port()
	if portStr == "" {
		return nil, fmt.Errorf("OpenViking test URL must carry an explicit port: %q", raw)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1024 || portNum > 65535 || portNum == 1933 {
		return nil, fmt.Errorf("refusing unsafe OpenViking test port %q (1933 and 01933 are production)", portStr)
	}
	return u, nil
}

func TestOVTestURLGuard(t *testing.T) {
	for _, bad := range []string{
		"http://127.0.0.1:1933",
		"http://127.0.0.1:01933",
		"http://127.0.0.1:001933",
		"http://127.0.0.1",
		"ftp://127.0.0.1:19331",
	} {
		if u, err := ovParseTestURL(bad); err == nil {
			t.Errorf("ovParseTestURL(%q) accepted %v, want refusal", bad, u)
		}
	}
	if _, err := ovParseTestURL("http://127.0.0.1:19331"); err != nil {
		t.Errorf("ovParseTestURL on 19331 failed: %v", err)
	}
}

func liveOVTestEnv(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	envFile := os.Getenv("ALMA_TEST_OV_ENV_FILE")
	rawURL := os.Getenv("ALMA_TEST_OV_URL")
	if rawURL == "" {
		rawURL = os.Getenv("ALMA_TEST_OPENVIKING_URL")
	}
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if envFile == "" && rawURL == "" && key == "" {
		t.Skip("set ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY (or ALMA_TEST_OV_ENV_FILE) for real OpenViking tests")
	}
	if envFile != "" {
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("read ALMA_TEST_OV_ENV_FILE %q: %v", envFile, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch k {
			case "ALMA_TEST_OV_URL":
				if rawURL == "" {
					rawURL = v
				}
			case "ALMA_TEST_OV_API_KEY":
				if key == "" {
					key = v
				}
			}
		}
	}
	if rawURL == "" || key == "" {
		t.Fatalf("incomplete OpenViking test env: ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY are required")
	}
	u, err := ovParseTestURL(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := openviking.New(openviking.Config{BaseURL: u.String(), APIKey: key})
	if err != nil {
		t.Fatalf("openviking.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("OpenViking test Identity: %v", err)
	}
	return c, strings.TrimRight(u.String(), "/"), key, memscope.Paths{UserID: id.UserID}
}

type ovCleaner struct {
	t       *testing.T
	c       *openviking.Client
	rawURL  string
	key     string
	files   []string
	sessIDs []string
	mu      sync.Mutex
}

func newOVCleaner(t *testing.T, c *openviking.Client, rawURL, key string) *ovCleaner {
	cl := &ovCleaner{t: t, c: c, rawURL: rawURL, key: key}
	t.Cleanup(func() { cl.cleanAll() })
	return cl
}

func (cl *ovCleaner) trackFile(uri string) string {
	cl.mu.Lock()
	cl.files = append(cl.files, uri)
	cl.mu.Unlock()
	return uri
}

func (cl *ovCleaner) trackSession(sid string) string {
	cl.mu.Lock()
	cl.sessIDs = append(cl.sessIDs, sid)
	cl.mu.Unlock()
	return sid
}

func (cl *ovCleaner) cleanAll() {
	cl.mu.Lock()
	files := append([]string(nil), cl.files...)
	sids := append([]string(nil), cl.sessIDs...)
	cl.files, cl.sessIDs = nil, nil
	cl.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for i := len(files) - 1; i >= 0; i-- {
		uri := files[i]
		if err := cl.c.DeleteFile(ctx, uri, true); err != nil {
			cl.t.Errorf("cleanup DeleteFile %s: %v", uri, err)
			continue
		}
		_, found, err := cl.c.StatFile(ctx, uri)
		if err != nil || found {
			cl.t.Errorf("cleanup verify %s: found=%v err=%v, want deleted", uri, found, err)
		}
	}
	for _, sid := range sids {
		st, _, err := ovRawHTTP(ctx, http.MethodDelete, cl.rawURL, cl.key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
		if err != nil || (st != http.StatusOK && st != http.StatusNotFound) {
			cl.t.Errorf("cleanup session DELETE %s: status=%d err=%v", sid, st, err)
		}
	}
}

func ovRawHTTP(ctx context.Context, method, baseURL, key, path string, query url.Values, body any) (int, map[string]any, error) {
	u := strings.TrimRight(baseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-API-Key", key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	var m map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	return resp.StatusCode, m, nil
}

func ovBaseSettings(rawURL, key string) map[string]any {
	return map[string]any{
		"source":               "openviking",
		"enabled":              true,
		"autoRetrieve":         true,
		"autoSummarize":        true,
		"maxRetrievedMemories": float64(5),
		"openviking": map[string]any{
			"baseUrl":           rawURL,
			"apiKey":            key,
			"recallTimeoutMs":   float64(3000),
			"recallTokenBudget": float64(1600),
			"commitPolicy": map[string]any{
				"messageCountThreshold":    float64(500),
				"pendingTokenThreshold":    float64(50000),
				"idleTimeoutSeconds":       float64(1800),
				"minCommitIntervalSeconds": float64(1200),
				"keepRecentCount":          float64(0),
			},
		},
	}
}

func ovWriteSettings(db *sql.DB, settings map[string]any) error {
	payload := jsonx.MarshalString(map[string]any{"memory": settings})
	_, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, payload)
	return err
}

type ovServiceOpts struct {
	source    string
	incognito map[string]bool
}

func ovOpenTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open %s: %v", path, err)
	}
	if _, err := db.Exec(ovTestSchema); err != nil {
		_ = db.Close()
		t.Fatalf("create schema: %v", err)
	}
	return db
}

func buildOVService(db *sql.DB, rawURL, key string, patch func(map[string]any), embedCalls, rewriteCalls *atomic.Int32, opts ovServiceOpts) (*Service, error) {
	settings := ovBaseSettings(rawURL, key)
	if opts.source != "" {
		settings["source"] = opts.source
	}
	if patch != nil {
		patch(settings)
	}
	if err := ovWriteSettings(db, settings); err != nil {
		return nil, err
	}
	for tid, inc := range opts.incognito {
		n := 0
		if inc {
			n = 1
		}
		if _, err := db.Exec(`INSERT INTO chat_threads (id, is_incognito) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET is_incognito = excluded.is_incognito`, tid, n); err != nil {
			return nil, err
		}
	}
	s := &Service{
		DB:    func() *sql.DB { return db },
		Ready: func(context.Context) (bool, error) { return true, nil },
		Embed: func(ctx context.Context, text *string) (*nodebridge.MemoryEmbedding, error) {
			embedCalls.Add(1)
			return &nodebridge.MemoryEmbedding{JSON: "[0.1,0.2,0.3,0.4]", Dims: 4}, nil
		},
		Rewrite: func(ctx context.Context, q string) (string, error) {
			rewriteCalls.Add(1)
			return q, nil
		},
	}
	return s, nil
}

func ovNewTestService(t *testing.T, rawURL, key string, patch func(map[string]any), opts ovServiceOpts) (*Service, *sql.DB, *router.Registry, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(ovTestSchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	embedCalls := &atomic.Int32{}
	rewriteCalls := &atomic.Int32{}
	s, err := buildOVService(db, rawURL, key, patch, embedCalls, rewriteCalls, opts)
	if err != nil {
		t.Fatalf("build service: %v", err)
	}
	reg := router.New("")
	s.Register(reg)
	return s, db, reg, embedCalls, rewriteCalls
}

func ovHTTPHandler(reg *router.Registry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt := reg.Lookup(r)
		if rt == nil {
			httpx.Error(w, r, 404, "no Go route")
			return
		}
		b, over, err := httpx.ReadBody(r, httpx.BodyLimit)
		if err != nil {
			httpx.Error(w, r, 400, "bad body")
			return
		}
		err = rt.Handler(w, r, b, over)
		if err == nil {
			return
		}
		if errors.Is(err, httpx.ErrDefer) {
			httpx.JSON(w, r, 599, obj("error", "deferred to Node"))
			return
		}
		httpx.Error(w, r, 500, err.Error())
	})
}

func ovDoHTTP(t *testing.T, srv *httptest.Server, method, path string, body any) (int, []byte, *jsonx.Object) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			rdr = strings.NewReader(v)
		default:
			rdr = bytes.NewReader(jsonx.Marshal(v))
		}
	}
	req, err := http.NewRequest(method, srv.URL+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Timeout: 30 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var o *jsonx.Object
	if len(raw) > 0 {
		if v, perr := jsonx.Parse(raw); perr == nil {
			o, _ = jsonx.AsObject(v)
		}
	}
	return resp.StatusCode, raw, o
}

type ovProxiedRequest struct {
	Method string
	Path   string
	Body   string
	Status int
}

type ovFaultProxy struct {
	srv *httptest.Server

	mu       sync.Mutex
	hook     func(idx int, method, path string, body []byte) string
	batchErr int
	seen     []ovProxiedRequest
}

func newOVFaultProxy(t *testing.T, targetURL string) *ovFaultProxy {
	t.Helper()
	target, err := ovParseTestURL(targetURL)
	if err != nil {
		t.Fatalf("fault proxy target must be non-production OV URL: %v", err)
	}
	p := &ovFaultProxy{}
	up := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.seen = append(p.seen, ovProxiedRequest{Method: r.Method, Path: r.URL.Path, Body: string(reqBody)})
		idx := len(p.seen) - 1
		hook := p.hook
		p.mu.Unlock()

		mode := ""
		if hook != nil {
			mode = hook(idx, r.Method, r.URL.Path, reqBody)
		}
		isBatch := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch")
		if mode == "block-502" || mode == "block-502-once" || mode == "block-409" {
			p.mu.Lock()
			if isBatch {
				p.batchErr++
			}
			p.mu.Unlock()
			st := http.StatusBadGateway
			code := "UPSTREAM_FAULT_502"
			if mode == "block-409" {
				st = http.StatusConflict
				code = "INJECTED_CONFLICT_409"
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = w.Write([]byte(`{"status":"error","error":{"code":"` + code + `","message":"injected transport fault proxy"}}`))
			return
		}

		upURL := strings.TrimRight(target.String(), "/") + r.URL.RequestURI()
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, upURL, bytes.NewReader(reqBody))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k, vs := range r.Header {
			switch strings.ToLower(k) {
			case "connection", "keep-alive", "transfer-encoding", "content-length", "host":
				continue
			}
			for _, v := range vs {
				upReq.Header.Add(k, v)
			}
		}
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)
		p.mu.Lock()
		p.seen[idx].Status = resp.StatusCode
		p.mu.Unlock()

		if mode == "drop-after-forward" {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("fault proxy writer does not support hijack")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			_ = conn.Close()
			return
		}
		if mode == "replace-502-after-forward" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"status":"error","error":{"code":"POST_STORE_502","message":"injected 502 after store"}}`))
			return
		}
		for k, vs := range resp.Header {
			switch strings.ToLower(k) {
			case "connection", "keep-alive", "transfer-encoding", "content-length":
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *ovFaultProxy) setHook(h func(idx int, method, path string, body []byte) string) {
	p.mu.Lock()
	p.hook = h
	p.mu.Unlock()
}

func (p *ovFaultProxy) snapshot() []ovProxiedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ovProxiedRequest(nil), p.seen...)
}

func (p *ovFaultProxy) countBatchPosts() int {
	n := 0
	for _, r := range p.snapshot() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/messages/batch") {
			n++
		}
	}
	return n
}

func ovReadSessionMessages(t *testing.T, c *openviking.Client, paths memscope.Paths, sessionID string) []map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fc, found, err := c.ReadFile(ctx, "viking://user/"+paths.UserID+"/sessions/"+sessionID+"/messages.jsonl")
	if err != nil {
		t.Fatalf("read session messages.jsonl: %v", err)
	}
	if !found {
		return nil
	}
	var out []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(fc.Content), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row struct {
			Role  string `json:"role"`
			Parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"parts"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("parse session jsonl line: %v: %s", err, line)
		}
		var texts []string
		for _, pt := range row.Parts {
			if pt.Type == "text" {
				texts = append(texts, pt.Text)
			}
		}
		out = append(out, map[string]string{"role": row.Role, "text": strings.Join(texts, "\n")})
	}
	return out
}

func ovNewBlackholeTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("blackhole listen: %v", err)
	}
	var conns []net.Conn
	var mu sync.Mutex
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return "http://" + ln.Addr().String()
}

func ovDecodeRows(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var flat []map[string]any
	if err := json.Unmarshal(raw, &flat); err == nil {
		if flat == nil {
			flat = []map[string]any{}
		}
		return flat
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("list body is neither array nor page object: %s", raw)
	}
	if page.Items == nil {
		page.Items = []map[string]any{}
	}
	return page.Items
}

func ovRowIDs(rows []map[string]any) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		id, _ := r["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func containsStr(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}
