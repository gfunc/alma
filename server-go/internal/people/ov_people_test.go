package people

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
)

func peopleOVTestClient(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	rawURL := os.Getenv("ALMA_TEST_OV_URL")
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if rawURL == "" || key == "" {
		if ef := os.Getenv("ALMA_TEST_OV_ENV_FILE"); ef != "" {
			if b, err := os.ReadFile(ef); err == nil {
				for _, ln := range strings.Split(string(b), "\n") {
					k, v, ok := strings.Cut(ln, "=")
					if !ok {
						continue
					}
					if k == "ALMA_TEST_OV_URL" && rawURL == "" {
						rawURL = v
					}
					if k == "ALMA_TEST_OV_API_KEY" && key == "" {
						key = v
					}
				}
			}
		}
	}
	if rawURL == "" || key == "" {
		t.Skip("set ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY for real OpenViking people tests")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Port() == "" || u.Port() == "1933" {
		t.Fatalf("unsafe OV test URL %q", rawURL)
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return c, strings.TrimRight(rawURL, "/"), key, memscope.Paths{UserID: id.UserID}
}

func peopleTestHandler(reg *router.Registry) http.Handler {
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
		if err == httpx.ErrDefer {
			httpx.JSON(w, r, 599, map[string]string{"error": "deferred"})
			return
		}
		httpx.Error(w, r, 500, err.Error())
	})
}

func TestOVPeopleHTTPWriteThroughAppendAvatarAndDelete(t *testing.T) {
	c, rawURL, key, paths := peopleOVTestClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "alma-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	settingsJSON := fmt.Sprintf(`{"memory":{"source":"openviking","enabled":true,"openviking":{"baseUrl":%q,"apiKey":%q,"personaTimeoutMs":800}}}`, rawURL, key)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, settingsJSON); err != nil {
		t.Fatal(err)
	}
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })

	reg := router.New("")
	(&Service{Dir: func() (string, error) { return filepath.Join(home, ".config", "alma", "people"), nil }}).Register(reg)
	srv := httptest.NewServer(peopleTestHandler(reg))
	t.Cleanup(srv.Close)

	name := "amy-u4-" + strconv.Itoa(int(time.Now().UnixNano()%1000000))
	rel := "people/" + name + ".md"
	scope := memscope.Scope{Kind: memscope.ScopeDefault}
	uri, _ := paths.ArchiveFileURI(scope, rel)
	t.Cleanup(func() {
		_ = c.DeleteFile(context.Background(), uri, true)
	})

	rawContent := "---\ntelegram_id: \"888\"\n---\nAmy raw profile bytes\n"
	st, body := doPeopleHTTP(t, srv, http.MethodPut, "/api/people/"+url.PathEscape(name), map[string]any{"raw": rawContent})
	if st != 200 {
		t.Fatalf("OV PUT /api/people/:name = %d %s, want 200", st, body)
	}
	fc, found, err := c.ReadFile(context.Background(), uri)
	if err != nil || !found || fc.Content != rawContent {
		t.Fatalf("people OV file not byte-preserved: found=%v err=%v content=%q", found, err, fc.Content)
	}
	mirrorPath := filepath.Join(home, ".config", "alma", "people", name+".md")
	if b, err := os.ReadFile(mirrorPath); err != nil || string(b) != rawContent {
		t.Fatalf("people local mirror mismatch: %q %v", b, err)
	}

	st, body = doPeopleHTTP(t, srv, http.MethodPost, "/api/people/"+url.PathEscape(name)+"/avatar", map[string]any{"data": "data:image/png;base64,aGk="})
	if st != 200 {
		t.Fatalf("avatar upload = %d %s", st, body)
	}
	avPath := filepath.Join(home, ".config", "alma", "people", name+".avatar.jpg")
	if b, err := os.ReadFile(avPath); err != nil || string(b) != "hi" {
		t.Fatalf("local avatar binary missing/changed: %q %v", b, err)
	}

	st, body = doPeopleHTTP(t, srv, http.MethodGet, "/api/people/"+url.PathEscape(name), nil)
	if st != 200 || !bytes.Contains(body, []byte(`"hasAvatar":true`)) {
		t.Fatalf("GET person after avatar should report hasAvatar true: %d %s", st, body)
	}

	const N = 20
	var wg sync.WaitGroup
	codes := make([]int, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			codes[idx], _ = doPeopleHTTPCode(srv, http.MethodPost, "/api/people/"+url.PathEscape(name)+"/append", map[string]any{"text": fmt.Sprintf("person_fact_%d_u4", idx)})
		}(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Fatalf("concurrent people append %d returned HTTP %d", i, code)
		}
	}
	fcAfter, _, err := c.ReadFile(context.Background(), uri)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < N; i++ {
		mark := fmt.Sprintf("person_fact_%d_u4", i)
		if got := strings.Count(fcAfter.Content, mark); got != 1 {
			t.Fatalf("OV people marker %q count = %d, want 1", mark, got)
		}
	}
	if !strings.Contains(fcAfter.Content, `telegram_id: "888"`) {
		t.Fatalf("concurrent append lost frontmatter: %q", fcAfter.Content)
	}
	if b, err := os.ReadFile(mirrorPath); err != nil || string(b) != fcAfter.Content {
		t.Fatalf("people local mirror != OV after concurrent appends: %q", b)
	}
	if b, err := os.ReadFile(avPath); err != nil || string(b) != "hi" {
		t.Fatalf("avatar changed during .md updates: %q %v", b, err)
	}

	st, body = doPeopleHTTP(t, srv, http.MethodDelete, "/api/people/"+url.PathEscape(name), nil)
	if st != 200 {
		t.Fatalf("DELETE person OV = %d %s", st, body)
	}
	if _, found, _ := c.ReadFile(context.Background(), uri); found {
		t.Fatal("OV people file still exists after DELETE")
	}
	if _, err := os.Stat(mirrorPath); !os.IsNotExist(err) {
		t.Fatal("local people mirror still exists after confirmed OV delete")
	}
}

func doPeopleHTTP(t *testing.T, srv *httptest.Server, method, path string, body any) (int, []byte) {
	t.Helper()
	code, raw := doPeopleHTTPCode(srv, method, path, body)
	return code, raw
}

func doPeopleHTTPCode(srv *httptest.Server, method, path string, body any) (int, []byte) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, srv.URL+path, rdr)
	if err != nil {
		return 0, nil
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestOVPeopleWriteFailureLeavesMirrorByteUnchanged(t *testing.T) {
	c, rawURL, key, paths := peopleOVTestClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "alma-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)

	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var failWrite atomic.Bool
	up := &http.Client{Timeout: 30 * time.Second}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if failWrite.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/api/v1/content/write") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"status":"error","error":{"code":"PEOPLE_OV_500"}}`))
			return
		}
		u := strings.TrimRight(rawURL, "/") + r.URL.RequestURI()
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, u, bytes.NewReader(raw))
		for k, vs := range r.Header {
			if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Connection") {
				continue
			}
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		resp, err := up.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
	}))
	t.Cleanup(proxy.Close)

	proxyURL := strings.TrimRight(proxy.URL, "/")
	settingsJSON := fmt.Sprintf(`{"memory":{"source":"openviking","enabled":true,"openviking":{"baseUrl":%q,"apiKey":%q}}}`, proxyURL, key)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, settingsJSON); err != nil {
		t.Fatal(err)
	}
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })

	reg := router.New("")
	dir := filepath.Join(home, ".config", "alma", "people")
	(&Service{Dir: func() (string, error) { return dir, nil }}).Register(reg)
	srv := httptest.NewServer(peopleTestHandler(reg))
	t.Cleanup(srv.Close)

	name := "bob-u4-" + strconv.Itoa(int(time.Now().UnixNano()%1000000))
	uri, _ := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "people/"+name+".md")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, true) })

	orig := "ORIGINAL_BOB_BYTES"
	st, body := doPeopleHTTP(t, srv, http.MethodPut, "/api/people/"+name, map[string]any{"raw": orig})
	if st != 200 {
		t.Fatalf("seed PUT person failed: %d %s", st, body)
	}
	mirrorPath := filepath.Join(dir, name+".md")
	failWrite.Store(true)
	st, body = doPeopleHTTP(t, srv, http.MethodPut, "/api/people/"+name, map[string]any{"raw": "NEW_BYTES_SHOULD_FAIL"})
	if st < 500 {
		t.Fatalf("OV 500 on people PUT must return 5xx, got %d %s", st, body)
	}
	if b, err := os.ReadFile(mirrorPath); err != nil || string(b) != orig {
		t.Fatalf("people mirror changed on OV 500: %q err=%v", b, err)
	}
}

func TestPeoplePutRawBuiltinWritesExactRawAndKeepsShape(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "people")
	reg := router.New("")
	(&Service{Dir: func() (string, error) { return dir, nil }}).Register(reg)
	st, body := func() (int, []byte) {
		req := httptest.NewRequest(http.MethodPut, "/api/people/rawbob", strings.NewReader(`{"raw":"custom raw body\n"}`))
		req.Header.Set("Content-Type", "application/json")
		rt := reg.Lookup(req)
		if rt == nil {
			return 404, nil
		}
		b, over, _ := httpx.ReadBody(req, httpx.BodyLimit)
		w := httptest.NewRecorder()
		_ = rt.Handler(w, req, b, over)
		return w.Code, w.Body.Bytes()
	}()
	if st != 200 {
		t.Fatalf("builtin PUT raw status = %d %s", st, body)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "rawbob.md")); err != nil || string(b) != "custom raw body\n" {
		t.Fatalf("builtin PUT raw file = %q err=%v", b, err)
	}
	if !strings.Contains(string(body), `"raw":"custom raw body\n"`) {
		t.Fatalf("builtin PUT response must include exact raw key for raw writes: %s", body)
	}
}
