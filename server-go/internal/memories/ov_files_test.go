package memories

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/settings"
	"github.com/yetone/alma/server-go/internal/store"
)

type memNarrowProxy struct {
	srv *httptest.Server
}

func newMemNarrowProxy(t *testing.T, targetURL string, hook func(r *http.Request, body []byte) (int, string)) *memNarrowProxy {
	t.Helper()
	up := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if st, rb := hook(r, raw); st != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = io.WriteString(w, rb)
			return
		}
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(targetURL, "/")+r.URL.RequestURI(), bytes.NewReader(raw))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k, vs := range r.Header {
			lk := strings.ToLower(k)
			if lk == "host" || lk == "connection" || lk == "content-length" {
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
		b, _ := io.ReadAll(resp.Body)
		for k, vs := range resp.Header {
			lk := strings.ToLower(k)
			if lk == "content-length" || lk == "connection" || lk == "transfer-encoding" {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return &memNarrowProxy{srv: srv}
}

func (p *memNarrowProxy) URL() string { return p.srv.URL }

type ovFilesFixture struct {
	t       *testing.T
	home    string
	dataDir string
	db      *sql.DB
	s       *Service
	srv     *httptest.Server
	c       *openviking.Client
	rawURL  string
	key     string
	paths   memscope.Paths
}

func newOVFilesFixture(t *testing.T, proxyHook func(r *http.Request, body []byte) (int, string)) *ovFilesFixture {
	t.Helper()
	c, rawURL, key, paths := liveOVTestEnv(t)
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
	if _, err := db.Exec(ovTestSchema); err != nil {
		t.Fatal(err)
	}

	baseURL := rawURL
	if proxyHook != nil {
		proxy := newMemNarrowProxy(t, rawURL, proxyHook)
		baseURL = proxy.URL()
	}
	s, err := buildOVService(db, baseURL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	reg := router.New("")
	s.Register(reg)
	srv := httptest.NewServer(ovHTTPHandler(reg))
	t.Cleanup(srv.Close)
	return &ovFilesFixture{t: t, home: home, dataDir: dataDir, db: db, s: s, srv: srv, c: c, rawURL: rawURL, key: key, paths: paths}
}

func (f *ovFilesFixture) setBaseURL(baseURL string) {
	f.t.Helper()
	cfg := ovBaseSettings(baseURL, f.key)
	if err := ovWriteSettings(f.db, cfg); err != nil {
		f.t.Fatal(err)
	}
}

func TestOVUserAndArchiveHTTPWriteThroughRealOV(t *testing.T) {
	f := newOVFilesFixture(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	userURI, _ := f.paths.ArchiveFileURI(scopeDef, "USER.md")
	memURI, _ := f.paths.ArchiveFileURI(scopeDef, "MEMORY.md")
	dailyRel := "memory/2027-01-15.md"
	dailyURI, _ := f.paths.ArchiveFileURI(scopeDef, dailyRel)
	botID := "botu4http" + ovRandHex(3)
	botScope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	botUserURI, _ := f.paths.ArchiveFileURI(botScope, "USER.md")
	botRoot := strings.TrimSuffix(botUserURI, "/USER.md")
	uris := []string{userURI, memURI, dailyURI}
	prev := map[string]string{}
	prevFound := map[string]bool{}
	for _, u := range uris {
		fc, found, _ := f.c.ReadFile(ctx, u)
		prev[u], prevFound[u] = fc.Content, found
	}
	t.Cleanup(func() {
		for _, u := range uris {
			if prevFound[u] {
				_, _ = f.c.WriteFile(context.Background(), u, prev[u], "replace", nil, true, nil)
			} else {
				_ = f.c.DeleteFile(context.Background(), u, true)
			}
		}
		_ = f.c.DeleteFile(context.Background(), botRoot, true)
	})

	wantUser := "---\nname: GeoU4\ntelegram_id: \"424242\"\n---\nByte preserved profile body\n"
	st, raw, o := ovDoHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": wantUser})
	if st != 200 {
		t.Fatalf("PUT /api/memories/ov-user status = %d body=%s, want 200", st, raw)
	}
	if o == nil || o.Val("synced") != true || o.Val("content") != wantUser {
		t.Fatalf("PUT ov-user response contract: %s", raw)
	}
	fc, found, err := f.c.ReadFile(ctx, userURI)
	if err != nil || !found || fc.Content != wantUser {
		t.Fatalf("OV USER.md bytes mismatch: found=%v err=%v content=%q", found, err, fc.Content)
	}
	mirror := filepath.Join(f.home, ".config", "alma", "USER.md")
	if b, err := os.ReadFile(mirror); err != nil || string(b) != wantUser {
		t.Fatalf("local USER.md mirror bytes mismatch: %q err=%v", b, err)
	}
	if !persona.OwnerMirrorValid(mirror, dataDirOf(f)) {
		t.Fatal("USER.md mirror synced by HTTP PUT must pass OwnerMirrorValid")
	}

	st, raw, o = ovDoHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user", nil)
	if st != 200 || o == nil || o.Val("content") != wantUser {
		t.Fatalf("GET /api/memories/ov-user = %d %s", st, raw)
	}

	botContent := "---\nname: PartnerPerson\n---\nBot own user text\n"
	st, raw, _ = ovDoHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": botContent, "botId": botID})
	if st != 200 {
		t.Fatalf("bot PUT ov-user = %d %s", st, raw)
	}
	bfc, bfound, err := f.c.ReadFile(ctx, botUserURI)
	if err != nil || !bfound || bfc.Content != botContent {
		t.Fatalf("bot OV USER.md mismatch: found=%v err=%v", bfound, err)
	}
	botMirror := filepath.Join(f.home, ".config", "alma", "bots", botID, "USER.md")
	if b, err := os.ReadFile(botMirror); err != nil || string(b) != botContent {
		t.Fatalf("bot local mirror mismatch: %q %v", b, err)
	}
	if b, _ := os.ReadFile(mirror); string(b) != wantUser {
		t.Fatalf("bot USER.md write clobbered global mirror: %q", b)
	}
	st, _, o = ovDoHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-user?botId="+url.QueryEscape(botID), nil)
	if st != 200 || o == nil || o.Val("content") != botContent {
		t.Fatalf("GET bot ov-user did not honor botId: status=%d", st)
	}

	st, raw, _ = ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-user/append", map[string]any{"text": "appended global fact"})
	if st != 200 {
		t.Fatalf("POST ov-user/append = %d %s", st, raw)
	}
	ufc, _, _ := f.c.ReadFile(ctx, userURI)
	if !strings.Contains(ufc.Content, wantUser) || !strings.Contains(ufc.Content, "appended global fact") {
		t.Fatalf("user append lost original or new bytes: %q", ufc.Content)
	}

	st, raw, _ = ovDoHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-file", map[string]any{"rel": "MEMORY.md", "content": "MEMORY long-term exact body\n"})
	if st != 200 {
		t.Fatalf("PUT /api/memories/ov-file = %d %s", st, raw)
	}
	mfc, mfound, _ := f.c.ReadFile(ctx, memURI)
	if !mfound || mfc.Content != "MEMORY long-term exact body\n" {
		t.Fatalf("OV MEMORY.md mismatch: found=%v %q", mfound, mfc.Content)
	}
	legacyLocalMem := filepath.Join(f.home, ".config", "alma", "MEMORY.md")
	if _, err := os.Stat(legacyLocalMem); !os.IsNotExist(err) {
		t.Fatalf("MEMORY.md snapshot write must not clobber or create legacy ~/.config/alma/MEMORY.md: %v", err)
	}
	snapMem := persona.SnapshotFilePath(persona.ConfigCacheDirForDB(f.dataDir, f.db), memURI, "MEMORY.md")
	if b, err := os.ReadFile(snapMem); err != nil || string(b) != mfc.Content {
		t.Fatalf("MEMORY.md snapshot in ov-cache missing or bytes differ: %q err=%v", b, err)
	}

	st, raw, _ = ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-file-append", map[string]any{"text": "daily note entry one", "date": "2027-01-15"})
	if st != 200 {
		t.Fatalf("POST /api/memories/ov-file-append = %d %s", st, raw)
	}
	dfc, dfound, _ := f.c.ReadFile(ctx, dailyURI)
	if !dfound || !strings.Contains(dfc.Content, "daily note entry one") {
		t.Fatalf("daily note missing in OV: found=%v %q", dfound, dfc.Content)
	}
	st, raw, o = ovDoHTTP(t, f.srv, http.MethodGet, "/api/memories/ov-file?rel="+url.QueryEscape(dailyRel), nil)
	if st != 200 || o == nil || !strings.Contains(jsonx.MarshalString(o), "daily note entry one") {
		t.Fatalf("GET ov-file daily = %d %s", st, raw)
	}
	st, _, _ = ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-file-append", map[string]any{"text": "evil", "file": "../escape.md"})
	if st != 400 {
		t.Fatalf("non-whitelist archive file must return 400, got %d", st)
	}
}

func dataDirOf(f *ovFilesFixture) string { return f.dataDir }

func TestOVArchiveHTTPFailureMirrorUnchangedAnd503Readback(t *testing.T) {
	const (
		modeHealthy  int32 = 0
		modeWrite500 int32 = 1
		modeAcked    int32 = 2
	)
	var mode atomic.Int32
	var postWrites atomic.Int32
	var readsToFail atomic.Int32

	f := newOVFilesFixture(t, func(r *http.Request, body []byte) (int, string) {
		switch mode.Load() {
		case modeWrite500:
			if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/api/v1/content/write") || strings.HasSuffix(r.URL.Path, "/api/v1/content/batch-write")) {
				return http.StatusInternalServerError, `{"status":"error","error":{"code":"INJECTED_OV_500"}}`
			}
		case modeAcked:
			if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/api/v1/content/write") || strings.HasSuffix(r.URL.Path, "/api/v1/content/batch-write")) {
				postWrites.Add(1)
				readsToFail.Store(2)
				return 0, ""
			}
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/content/read") {
				if readsToFail.Load() > 0 {
					readsToFail.Add(-1)
					return http.StatusBadGateway, `{"status":"error","error":{"code":"READBACK_FAIL"}}`
				}
			}
		}
		return 0, ""
	})

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	userURI, _ := f.paths.ArchiveFileURI(scopeDef, "USER.md")
	dailyRel := "memory/2027-01-16.md"
	dailyURI, _ := f.paths.ArchiveFileURI(scopeDef, dailyRel)
	prev, prevFound, _ := f.c.ReadFile(ctx, userURI)
	prevDaily, prevDailyFound, _ := f.c.ReadFile(ctx, dailyURI)
	t.Cleanup(func() {
		if prevFound {
			_, _ = f.c.WriteFile(context.Background(), userURI, prev.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), userURI, true)
		}
		if prevDailyFound {
			_, _ = f.c.WriteFile(context.Background(), dailyURI, prevDaily.Content, "replace", nil, true, nil)
		} else {
			_ = f.c.DeleteFile(context.Background(), dailyURI, true)
		}
	})

	origUser := "MIRROR_BEFORE_FAILURE"
	st, raw, _ := ovDoHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": origUser})
	if st != 200 {
		t.Fatalf("initial PUT ov-user via proxy = %d %s, want 200", st, raw)
	}
	mirror := filepath.Join(f.home, ".config", "alma", "USER.md")

	mode.Store(modeWrite500)
	st, raw, _ = ovDoHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": "MUST_NOT_REPLACE_MIRROR"})
	if st != 500 && st != 502 && st != 503 {
		t.Fatalf("OV 500 on USER.md write must surface 5xx HTTP status, got %d body=%s", st, raw)
	}
	if b, err := os.ReadFile(mirror); err != nil || string(b) != origUser {
		t.Fatalf("OV 500 changed local mirror bytes: %q err=%v", b, err)
	}
	fc, _, _ := f.c.ReadFile(ctx, userURI)
	if fc.Content != origUser {
		t.Fatalf("OV USER.md changed on failed write: %q", fc.Content)
	}

	st, _, _ = ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-file-append", map[string]any{"text": "snap-note-before", "date": "2027-01-16"})
	if st < 500 {
		t.Fatalf("daily append during OV write 500 should return 5xx, got %d", st)
	}
	mode.Store(modeHealthy)
	st, raw, _ = ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-file-append", map[string]any{"text": "snap-note-before", "date": "2027-01-16"})
	if st != 200 {
		t.Fatalf("daily append healthy seed = %d %s, want 200", st, raw)
	}
	snapDaily := persona.SnapshotFilePath(persona.ConfigCacheDirForDB(f.dataDir, f.db), dailyURI, dailyRel)
	beforeSnap, err := os.ReadFile(snapDaily)
	if err != nil {
		t.Fatalf("daily snapshot must exist after confirmed append: %v", err)
	}
	mode.Store(modeWrite500)
	st, _, _ = ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/ov-file-append", map[string]any{"text": "snap-note-must-not-land", "date": "2027-01-16"})
	if st < 500 {
		t.Fatalf("failed daily append must return 5xx, got %d", st)
	}
	afterSnap, _ := os.ReadFile(snapDaily)
	if !bytes.Equal(beforeSnap, afterSnap) {
		t.Fatalf("failed OV append changed local daily snapshot: before=%q after=%q", beforeSnap, afterSnap)
	}
	mode.Store(modeHealthy)

	postWrites.Store(0)
	mode.Store(modeAcked)
	st, raw, o := ovDoHTTP(t, f.srv, http.MethodPut, "/api/memories/ov-user", map[string]any{"content": "ACKED_503_USER_CONTENT"})
	mode.Store(modeHealthy)
	if st != http.StatusServiceUnavailable {
		t.Fatalf("acknowledged write with failed readback+reconcile must return HTTP 503, got %d body=%s", st, raw)
	}
	if o == nil || o.Val("error") == nil {
		t.Fatalf("503 readback response must carry error JSON: %s", raw)
	}
	if got := postWrites.Load(); got != 1 {
		t.Fatalf("content/write POST count after acknowledged readback failure = %d, want exactly 1", got)
	}
	if b, err := os.ReadFile(mirror); err != nil || string(b) != origUser {
		t.Fatalf("503 unconfirmed readback must leave local mirror untouched: %q err=%v", b, err)
	}
	direct, dfound, derr := f.c.ReadFile(ctx, userURI)
	if derr != nil || !dfound || direct.Content != "ACKED_503_USER_CONTENT" {
		t.Fatalf("503 acknowledged-write semantics: OV should hold acknowledged write: found=%v content=%q err=%v", dfound, direct.Content, derr)
	}
}

func TestOVSettingsPutRoundTripsOpenVikingSettingsFromDB(t *testing.T) {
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
	if _, err := db.Exec(ovTestSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE app_settings; CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL, created_at TEXT, updated_at TEXT)`); err != nil {
		t.Fatal(err)
	}

	ss := &settings.Service{
		DB:     func() *sql.DB { return db },
		Bridge: &nodebridge.Client{Idle: func() bool { return true }},
	}
	reg := router.New("")
	reg.Handle(http.MethodPut, "/api/settings", settings.Group, true, ss.Put)
	srv := httptest.NewServer(ovHTTPHandler(reg))
	t.Cleanup(srv.Close)

	body := map[string]any{
		"memory": map[string]any{
			"source":  "openviking",
			"enabled": true,
			"openviking": map[string]any{
				"baseUrl":           "http://127.0.0.1:19331",
				"apiKey":            "ov-test-key-123",
				"account":           "",
				"user":              "",
				"personaTimeoutMs":  float64(650),
				"recallTimeoutMs":   float64(2500),
				"recallTokenBudget": float64(1800),
			},
		},
	}
	st, raw, _ := ovDoHTTP(t, srv, http.MethodPut, "/api/settings", body)
	if st != 200 {
		t.Fatalf("PUT /api/settings via real settings.Service.Put = %d %s, want 200", st, raw)
	}
	got := OpenVikingSettingsFromDB(db)
	if got.BaseURL != "http://127.0.0.1:19331" || got.APIKey != "ov-test-key-123" || got.PersonaTimeoutMs != 650 || got.RecallTimeoutMs != 2500 || got.RecallTokenBudget != 1800 {
		t.Fatalf("OpenVikingSettingsFromDB did not read nested memory.openviking keys: %+v", got)
	}
	svc := &Service{DB: func() *sql.DB { return db }}
	if !svc.ovActive() {
		t.Fatal("ovActive() must be true after settings PUT set memory.source=openviking")
	}
}
