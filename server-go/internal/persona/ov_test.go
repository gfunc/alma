package persona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

type mapBatchReader struct {
	files map[string]string
	errs  map[string]error
	calls int
	mu    sync.Mutex
}

func (r *mapBatchReader) ReadBatch(ctx context.Context, uris []string) map[string]FileResult {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	out := make(map[string]FileResult, len(uris))
	for _, u := range uris {
		if err, ok := r.errs[u]; ok {
			out[u] = FileResult{Err: err}
			continue
		}
		if c, ok := r.files[u]; ok {
			out[u] = FileResult{Content: c}
		} else {
			out[u] = FileResult{Err: ErrNotFound}
		}
	}
	return out
}

type countingBatchReader struct {
	inner BatchReader
	calls int
	mu    sync.Mutex
}

func (r *countingBatchReader) ReadBatch(ctx context.Context, uris []string) map[string]FileResult {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return r.inner.ReadBatch(ctx, uris)
}

func (r *countingBatchReader) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type testOVClientReader struct{ c *openviking.Client }

func (r testOVClientReader) ReadBatch(ctx context.Context, uris []string) map[string]FileResult {
	var wg sync.WaitGroup
	var mu sync.Mutex
	out := make(map[string]FileResult, len(uris))
	for _, u := range uris {
		wg.Add(1)
		go func(uri string) {
			defer wg.Done()
			fc, found, err := r.c.ReadFile(ctx, uri)
			var fr FileResult
			switch {
			case err != nil:
				fr = FileResult{Err: err}
			case !found:
				fr = FileResult{Err: ErrNotFound}
			default:
				fr = FileResult{Content: fc.Content}
			}
			mu.Lock()
			out[uri] = fr
			mu.Unlock()
		}(u)
	}
	wg.Wait()
	return out
}

func setupOVIsolatedHome(t *testing.T) (home, dataDir string) {
	t.Helper()
	home = t.TempDir()
	dataDir = filepath.Join(home, "alma-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	oldH := homeDir
	homeDir = func() (string, error) { return os.UserHomeDir() }
	t.Cleanup(func() { homeDir = oldH })
	return home, dataDir
}

func personaTestOV(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	rawURL := os.Getenv("ALMA_TEST_OV_B_URL")
	key := os.Getenv("ALMA_TEST_OV_B_API_KEY")
	if rawURL == "" {
		rawURL = os.Getenv("ALMA_TEST_OV_URL")
	}
	if key == "" {
		key = os.Getenv("ALMA_TEST_OV_API_KEY")
	}
	if envFile := os.Getenv("ALMA_TEST_OV_ENV_FILE"); envFile != "" && (rawURL == "" || key == "") {
		if b, err := os.ReadFile(envFile); err == nil {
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
	if rawURL == "" || key == "" {
		t.Skip("set ALMA_TEST_OV_URL/ALMA_TEST_OV_API_KEY or ALMA_TEST_OV_B_URL/ALMA_TEST_OV_B_API_KEY for real OpenViking tests")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Port() == "" {
		t.Fatalf("test OV URL must carry an explicit port: %q", rawURL)
	}
	pn, err := strconv.Atoi(u.Port())
	if err != nil || pn < 1024 || pn == 1933 {
		t.Fatalf("refusing unsafe test OV port %q", u.Port())
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
	if err != nil {
		t.Fatalf("openviking.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("OV Identity: %v", err)
	}
	return c, strings.TrimRight(rawURL, "/"), key, memscope.Paths{UserID: id.UserID}
}

func writeOVArchiveTestFile(t *testing.T, c *openviking.Client, uri, content string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.WriteFile(ctx, uri, content, "replace", nil, true, nil); err != nil {
		t.Fatalf("seed OV WriteFile %s: %v", uri, err)
	}
}

func deleteOVTestURIs(t *testing.T, c *openviking.Client, uris ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, u := range uris {
		if err := c.DeleteFile(ctx, u, true); err != nil {
			t.Errorf("cleanup DeleteFile %s: %v", u, err)
		}
	}
}

type personaNarrowProxy struct {
	srv *httptest.Server
}

func newPersonaNarrowProxy(t *testing.T, targetURL string, hook func(r *http.Request, body []byte) (status int, respBody string)) *personaNarrowProxy {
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
	return &personaNarrowProxy{srv: srv}
}

func (p *personaNarrowProxy) URL() string { return p.srv.URL }

func TestLoadOVThreeTierUserTable(t *testing.T) {
	paths := memscope.Paths{UserID: "u4tableuser"}
	scopeBot := memscope.Scope{Kind: memscope.ScopeBot, BotID: "bot1"}
	scopeWS := memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: "/tmp/ws1"}
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	botURI, _ := paths.ArchiveFileURI(scopeBot, "USER.md")
	wsURI, _ := paths.ArchiveFileURI(scopeWS, "USER.md")
	defURI, _ := paths.ArchiveFileURI(scopeDef, "USER.md")
	memURI, _ := paths.ArchiveFileURI(scopeBot, "MEMORY.md")

	cases := []struct {
		name        string
		files       map[string]string
		errs        map[string]error
		wantSub     string
		notSub      string
		botHeader   bool
		wantOwner   string
		wantMiss    bool
		wantDegrade bool
	}{
		{
			name: "bot non-empty wins over workspace and global",
			files: map[string]string{
				botURI: "---\nname: BotPartner\n---\nBOT_LAYER_TEXT\n",
				wsURI:  "WS_LAYER_TEXT\n",
				defURI: "GLOBAL_LAYER_TEXT\n",
				memURI: "long term memory body that is not placeholder\n",
			},
			wantSub:   "BOT_LAYER_TEXT",
			notSub:    "WS_LAYER_TEXT",
			botHeader: true,
			wantOwner: "BotPartner",
		},
		{
			name: "empty bot falls through to workspace",
			files: map[string]string{
				botURI: "  \n\t\n",
				wsURI:  "---\nname: WsName\n---\nWS_LAYER_TEXT\n",
				defURI: "GLOBAL_LAYER_TEXT\n",
			},
			wantSub:   "WS_LAYER_TEXT",
			notSub:    "GLOBAL_LAYER_TEXT",
			botHeader: false,
			wantOwner: "WsName",
		},
		{
			name: "whitespace bot and 404 workspace fall through to global",
			files: map[string]string{
				botURI: "\n",
				defURI: "---\nname: George\n---\nGLOBAL_LAYER_TEXT\n",
			},
			wantSub:   "GLOBAL_LAYER_TEXT",
			wantOwner: "George",
		},
		{
			name: "all three 404 means no override and not degraded",
			files: map[string]string{
				memURI: "some long-term content here that exceeds four lines or no prefix\n",
			},
			wantMiss:  true,
			wantOwner: "the owner",
			notSub:    "USER PROFILE",
		},
		{
			name:        "real read error on a candidate is degraded",
			files:       map[string]string{defURI: "GLOBAL_LAYER_TEXT\n"},
			errs:        map[string]error{wsURI: errors.New("openviking: HTTP 500 upstream failure")},
			wantDegrade: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, dataDir := setupOVIsolatedHome(t)
			cfg := filepath.Join(home, ".config", "alma")
			if err := os.MkdirAll(cfg, 0o755); err != nil {
				t.Fatal(err)
			}
			reader := &mapBatchReader{files: tc.files, errs: tc.errs}
			req := Request{
				WorkspacePath: "/tmp/ws1",
				BotID:         "bot1",
				Today:         "2026-12-27",
				Yesterday:     "2026-12-26",
			}
			deps := OVDeps{
				Reader:   reader,
				Paths:    paths,
				Timeout:  800 * time.Millisecond,
				CacheDir: filepath.Join(dataDir, "ov-cache", "default"),
			}
			res, err := LoadOV(context.Background(), req, deps)
			if err != nil {
				t.Fatalf("LoadOV err: %v", err)
			}
			if res.Degraded != tc.wantDegrade {
				t.Fatalf("Degraded = %v, want %v", res.Degraded, tc.wantDegrade)
			}
			if res.Context == nil {
				t.Fatal("LoadOV returned nil Context")
			}
			if res.Degraded {
				return
			}
			uc := res.Context.UserContext
			if tc.wantSub != "" && !strings.Contains(uc, tc.wantSub) {
				t.Fatalf("UserContext missing %q: %q", tc.wantSub, uc)
			}
			if tc.notSub != "" && strings.Contains(uc, tc.notSub) {
				t.Fatalf("UserContext unexpectedly contains %q: %q", tc.notSub, uc)
			}
			if tc.wantSub != "" {
				botMark := strings.TrimSpace(strings.Split(botUserText, "${userContent}")[0])
				ownerMark := strings.TrimSpace(strings.Split(userText, "${userContent}")[0])
				if tc.botHeader && !strings.Contains(uc, botMark) {
					t.Fatalf("expected bot header %q in %q", botMark, uc)
				}
				if !tc.botHeader && !strings.Contains(uc, ownerMark) {
					t.Fatalf("expected owner header %q in %q", ownerMark, uc)
				}
				if !tc.botHeader && strings.Contains(uc, botMark) {
					t.Fatalf("bot header mixed into non-bot layer: %q", uc)
				}
			}
			if res.Context.OwnerName != tc.wantOwner {
				t.Fatalf("OwnerName = %q, want %q", res.Context.OwnerName, tc.wantOwner)
			}
			if res.Context.UserMdMissing != tc.wantMiss {
				t.Fatalf("UserMdMissing = %v, want %v", res.Context.UserMdMissing, tc.wantMiss)
			}
			if tc.files[memURI] != "" {
				memCandURI, _ := paths.ArchiveFileURI(memoryScopeForReq(req), "MEMORY.md")
				if _, err := os.Stat(SnapshotFilePath(deps.CacheDir, memCandURI, "MEMORY.md")); err != nil {
					t.Fatalf("healthy LoadOV did not write snapshot MEMORY.md under CacheDir: %v", err)
				}
			}
		})
	}
}

func TestLoadOVThreeTierRealOVDocker(t *testing.T) {
	c, _, _, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)
	botID := "botreal" + strconv.Itoa(int(time.Now().UnixNano()%10000000))
	scopeBot := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	scopeWS := memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: filepath.Join(home, "ws-real")}
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	botURI, _ := paths.ArchiveFileURI(scopeBot, "USER.md")
	wsURI, _ := paths.ArchiveFileURI(scopeWS, "USER.md")
	defURI, _ := paths.ArchiveFileURI(scopeDef, "USER.md")
	memBotURI, _ := paths.ArchiveFileURI(scopeBot, "MEMORY.md")
	t.Cleanup(func() { deleteOVTestURIs(t, c, botURI, wsURI, memBotURI) })

	prevDef, prevDefFound, _ := c.ReadFile(context.Background(), defURI)
	t.Cleanup(func() {
		if prevDefFound {
			writeOVArchiveTestFile(t, c, defURI, prevDef.Content)
		} else {
			deleteOVTestURIs(t, c, defURI)
		}
	})

	writeOVArchiveTestFile(t, c, botURI, "   \n")
	writeOVArchiveTestFile(t, c, wsURI, "---\nname: WsPerson\n---\nREAL_WS_USER_MARKER\n")
	writeOVArchiveTestFile(t, c, defURI, "---\nname: GlobalGeorge\n---\nREAL_GLOBAL_USER_MARKER\n")
	writeOVArchiveTestFile(t, c, memBotURI, "bot long-term memory marker that is long enough to render\n")

	cacheDir := ArchiveScopeCacheDir(dataDir, scopeBot)
	deps := OVDeps{Reader: testOVClientReader{c}, Paths: paths, Timeout: 800 * time.Millisecond, CacheDir: cacheDir}
	req := Request{BotID: botID, WorkspacePath: scopeWS.WorkspacePath, Today: "2026-12-27", Yesterday: "2026-12-26"}

	res, err := LoadOV(context.Background(), req, deps)
	if err != nil || res.Degraded {
		t.Fatalf("healthy LoadOV: err=%v degraded=%v", err, res.Degraded)
	}
	if !strings.Contains(res.Context.UserContext, "REAL_WS_USER_MARKER") || !strings.Contains(res.Context.UserContext, "owner/primary user") {
		t.Fatalf("expected workspace layer with owner header on whitespace bot: %q", res.Context.UserContext)
	}
	if res.Context.OwnerName != "WsPerson" {
		t.Fatalf("workspace OwnerName = %q", res.Context.OwnerName)
	}

	store := &ArchiveStore{Client: c, Paths: paths, Namespace: "u4t2", DataDir: dataDir, Home: home}
	wres, err := store.Write(context.Background(), scopeBot, "USER.md", "---\nname: BotPerson\n---\nREAL_BOT_USER_MARKER\n", nil)
	if err != nil || !wres.Synced {
		t.Fatalf("ArchiveStore.Write bot USER.md: err=%v res=%+v", err, wres)
	}
	botMirror := filepath.Join(home, ".config", "alma", "bots", botID, "USER.md")
	if b, err := os.ReadFile(botMirror); err != nil || string(b) != "---\nname: BotPerson\n---\nREAL_BOT_USER_MARKER\n" {
		t.Fatalf("bot local mirror mismatch: %q err=%v", b, err)
	}
	globalMirror := filepath.Join(home, ".config", "alma", "USER.md")
	if b, err := os.ReadFile(globalMirror); err == nil && strings.Contains(string(b), "BotPerson") {
		t.Fatalf("bot USER.md write leaked into global mirror: %q", b)
	}

	res2, err := LoadOV(context.Background(), req, deps)
	if err != nil || res2.Degraded {
		t.Fatalf("LoadOV after bot write: err=%v degraded=%v", err, res2.Degraded)
	}
	if !strings.Contains(res2.Context.UserContext, "REAL_BOT_USER_MARKER") || !strings.Contains(res2.Context.UserContext, "person you talk with") {
		t.Fatalf("bot layer header/content mismatch: %q", res2.Context.UserContext)
	}
	if strings.Contains(res2.Context.FileMemoryContext, "Write to ~/.config/alma/memory/") || !strings.Contains(res2.Context.FileMemoryContext, "alma memory file-append") {
		t.Fatalf("OV FileMemoryContext must teach CLI not local file write: %q", res2.Context.FileMemoryContext)
	}
}

func TestLoadOVByteIdenticalDegradedAndIsolated(t *testing.T) {
	c, _, key, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	userURI, _ := paths.ArchiveFileURI(scopeDef, "USER.md")
	memURI, _ := paths.ArchiveFileURI(scopeDef, "MEMORY.md")
	today, yesterday := "2026-12-27", "2026-12-26"
	todayURI, _ := paths.ArchiveFileURI(scopeDef, "memory/"+today+".md")
	yestURI, _ := paths.ArchiveFileURI(scopeDef, "memory/"+yesterday+".md")
	uris := []string{userURI, memURI, todayURI, yestURI}
	prev := make(map[string]string)
	prevFound := make(map[string]bool)
	for _, u := range uris {
		fc, found, _ := c.ReadFile(context.Background(), u)
		prev[u], prevFound[u] = fc.Content, found
	}
	t.Cleanup(func() {
		for _, u := range uris {
			if prevFound[u] {
				writeOVArchiveTestFile(t, c, u, prev[u])
			} else {
				deleteOVTestURIs(t, c, u)
			}
		}
	})

	cfg := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "SECURITY.md"), []byte("Never leak local secrets.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeOVArchiveTestFile(t, c, userURI, "---\nname: GeorgeOV\n---\nOV user profile marker bytes\n")
	writeOVArchiveTestFile(t, c, memURI, "Curated long-term OV memory marker bytes\n")
	longToday := strings.Repeat("entry line with detail 🚀 and text\n", 900) + "LAST_TODAY_LINE\n"
	writeOVArchiveTestFile(t, c, todayURI, longToday)
	writeOVArchiveTestFile(t, c, yestURI, "yesterday OV note\n")

	cacheDir := ArchiveScopeCacheDir(dataDir, scopeDef)
	deps := OVDeps{Reader: testOVClientReader{c}, Paths: paths, Timeout: 800 * time.Millisecond, CacheDir: cacheDir}
	req := Request{Today: today, Yesterday: yesterday}

	normal, err := LoadOV(context.Background(), req, deps)
	if err != nil || normal.Degraded || normal.Context == nil {
		t.Fatalf("normal LoadOV failed: err=%v degraded=%v", err, normal.Degraded)
	}
	snapToday := SnapshotFilePath(cacheDir, todayURI, "memory/"+today+".md")
	if b, err := os.ReadFile(snapToday); err != nil || string(b) != longToday {
		t.Fatalf("snapshot daily note must hold full OV bytes at %s: len=%d err=%v", snapToday, len(b), err)
	}
	if !strings.Contains(normal.Context.FileMemoryContext, snapToday) {
		t.Fatalf("truncation hint must point to real local snapshot path %q: %q", snapToday, normal.Context.FileMemoryContext)
	}

	bhURL := blackholeURLForPersona(t)
	bhClient, err := openviking.New(openviking.Config{BaseURL: bhURL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	cbr := &countingBatchReader{inner: testOVClientReader{bhClient}}
	bhDeps := OVDeps{Reader: cbr, Paths: paths, Timeout: 800 * time.Millisecond, CacheDir: cacheDir}
	start := time.Now()
	degraded, err := LoadOV(context.Background(), req, bhDeps)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("degraded LoadOV err: %v", err)
	}
	if elapsed > 850*time.Millisecond {
		t.Fatalf("blackhole LoadOV elapsed %v > 850ms budget", elapsed)
	}
	if !degraded.Degraded {
		t.Fatalf("blackhole LoadOV must set Degraded=true, got %+v", degraded)
	}
	if degraded.Context == nil || normal.Context == nil || *degraded.Context != *normal.Context {
		t.Fatalf("degraded Context is not byte-identical to normal:\n normal=%+v\n degr  =%+v", normal.Context, degraded.Context)
	}
	if strings.Contains(degraded.Context.UserContext+degraded.Context.FileMemoryContext, "缓存") || strings.Contains(degraded.Context.FileMemoryContext, "from cache") {
		t.Fatal("degraded prompt contains cache banner text")
	}

	isoReader := &countingBatchReader{inner: testOVClientReader{bhClient}}
	isoDeps := OVDeps{Reader: isoReader, Paths: paths, Timeout: 800 * time.Millisecond, CacheDir: cacheDir}
	isoReq := req
	isoReq.Isolated = true
	isoStart := time.Now()
	iso, err := LoadOV(context.Background(), isoReq, isoDeps)
	isoElapsed := time.Since(isoStart)
	if err != nil {
		t.Fatalf("isolated LoadOV err: %v", err)
	}
	if got := isoReader.count(); got != 0 {
		t.Fatalf("Isolated LoadOV called BatchReader.ReadBatch %d times, want 0", got)
	}
	if isoElapsed > 200*time.Millisecond {
		t.Fatalf("Isolated LoadOV should short-circuit locally, took %v", isoElapsed)
	}
	if iso.Context == nil {
		t.Fatal("isolated LoadOV returned nil Context")
	}
	if iso.Context.UserContext != "" || iso.Context.FileMemoryContext != "" || iso.Context.SoulContext != "" {
		t.Fatalf("Isolated leaked personal/memory context: %+v", iso.Context)
	}
	if !strings.Contains(iso.Context.SecurityContext, "Never leak local secrets.") {
		t.Fatalf("Isolated should keep local SECURITY.md rules: %q", iso.Context.SecurityContext)
	}
}

func blackholeURLForPersona(t *testing.T) string {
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

func TestArchiveStoreConcurrentDailyAppendAndMemory409Retry(t *testing.T) {
	c, rawURL, key, paths := personaTestOV(t)
	_, dataDir := setupOVIsolatedHome(t)
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botconc" + strconv.Itoa(int(time.Now().UnixNano()%1000000))}
	dailyRel := "memory/2026-12-27.md"
	dailyURI, _ := paths.ArchiveFileURI(scope, dailyRel)
	memURI, _ := paths.ArchiveFileURI(scope, "MEMORY.md")
	t.Cleanup(func() { deleteOVTestURIs(t, c, dailyURI, memURI) })

	store := &ArchiveStore{Client: c, Paths: paths, Namespace: rawURL, DataDir: dataDir}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			marker := fmt.Sprintf("DAILY_MARK_%d_u4uniq\n", idx)
			_, errs[idx] = store.Append(ctx, scope, dailyRel, marker, nil)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("daily append %d failed: %v", i, err)
		}
	}
	fc, found, err := c.ReadFile(ctx, dailyURI)
	if err != nil || !found {
		t.Fatalf("read daily OV: found=%v err=%v", found, err)
	}
	for i := 0; i < n; i++ {
		m := fmt.Sprintf("DAILY_MARK_%d_u4uniq", i)
		if got := strings.Count(fc.Content, m); got != 1 {
			t.Fatalf("OV daily marker %q count = %d, want 1", m, got)
		}
	}
	snapPath := SnapshotFilePath(ArchiveScopeCacheDir(dataDir, scope), dailyURI, dailyRel)
	snapBytes, err := os.ReadFile(snapPath)
	if err != nil || string(snapBytes) != fc.Content {
		t.Fatalf("daily local snapshot bytes != OV bytes at %s: err=%v", snapPath, err)
	}

	var writeCalls atomic.Int32
	var inj409 atomic.Int32
	inj409.Store(0)
	proxy := newPersonaNarrowProxy(t, rawURL, func(r *http.Request, body []byte) (int, string) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/api/v1/content/write") {
			var b map[string]any
			_ = json.Unmarshal(body, &b)
			if b["uri"] == memURI {
				writeCalls.Add(1)
				if inj409.Load() > 0 {
					inj409.Add(-1)
					return http.StatusConflict, `{"status":"error","error":{"code":"VERSION_CONFLICT","details":{"expected_timestamp_version":1,"actual_timestamp_version":2},"message":"injected 409 for retry test"}}`
				}
			}
		}
		return 0, ""
	})

	proxyClient, err := openviking.New(openviking.Config{BaseURL: proxy.URL(), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	pStore := &ArchiveStore{Client: proxyClient, Paths: paths, Namespace: proxy.URL(), DataDir: dataDir}
	writeOVArchiveTestFile(t, c, memURI, "seed\n")

	inj409.Store(3)
	beforeW := writeCalls.Load()
	if _, err := pStore.Update(ctx, scope, "MEMORY.md", nil, func(cur string, _ bool) (string, error) {
		return cur + "SINGLE_RETRY_LINE\n", nil
	}); err != nil {
		t.Fatalf("single writer with 3x409 conflicts should still succeed via max 3 retries: %v", err)
	}
	if got := writeCalls.Load() - beforeW; got != 4 {
		t.Fatalf("3x409 single writer attempts = %d, want 4 (1 initial + 3 retries)", got)
	}

	inj409.Store(2)
	beforeW = writeCalls.Load()

	var mwg sync.WaitGroup
	merrs := make([]error, 8)
	for i := 0; i < 8; i++ {
		mwg.Add(1)
		go func(idx int) {
			defer mwg.Done()
			line := fmt.Sprintf("MEM_RMW_LINE_%d", idx)
			_, merrs[idx] = pStore.Update(ctx, scope, "MEMORY.md", nil, func(cur string, _ bool) (string, error) {
				return cur + line + "\n", nil
			})
		}(i)
	}
	mwg.Wait()
	for i, err := range merrs {
		if err != nil {
			t.Fatalf("MEMORY.md concurrent Update %d failed despite 409 retry: %v", i, err)
		}
	}
	memFC, _, err := c.ReadFile(ctx, memURI)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		line := fmt.Sprintf("MEM_RMW_LINE_%d", i)
		if strings.Count(memFC.Content, line) != 1 {
			t.Fatalf("MEMORY.md line %q count != 1 after 409 retries: %q", line, memFC.Content)
		}
	}
	if b, err := os.ReadFile(SnapshotFilePath(ArchiveScopeCacheDir(dataDir, scope), memURI, "MEMORY.md")); err != nil || string(b) != memFC.Content {
		t.Fatalf("MEMORY.md snapshot != OV after concurrent updates: %q err=%v", b, err)
	}
	if inj409.Load() != 0 {
		t.Fatalf("not all injected concurrent 409 conflicts were consumed: left=%d", inj409.Load())
	}
	if got := writeCalls.Load() - beforeW; got < 10 {
		t.Fatalf("expected 8 base writes plus 2 conflict retries = 10 write attempts, got %d", got)
	}
}

func TestArchiveStoreWriteReadbackErrorNeverBlindRetries(t *testing.T) {
	c, rawURL, key, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botrb" + strconv.Itoa(int(time.Now().UnixNano()%1000000))}
	userURI, _ := paths.ArchiveFileURI(scope, "USER.md")
	t.Cleanup(func() { deleteOVTestURIs(t, c, userURI) })

	seed := &ArchiveStore{Client: c, Paths: paths, Namespace: rawURL, DataDir: dataDir, Home: home}
	if _, err := seed.Write(context.Background(), scope, "USER.md", "ORIGINAL_USER_BYTES", nil); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	mirrorPath := filepath.Join(home, ".config", "alma", "bots", scope.BotID, "USER.md")
	if b, err := os.ReadFile(mirrorPath); err != nil || string(b) != "ORIGINAL_USER_BYTES" {
		t.Fatalf("initial mirror: %q %v", b, err)
	}
	createOwnerTestDB(t, dataDir)
	if !OwnerMirrorValid(mirrorPath, dataDir) {
		t.Fatal("mirror should be valid after confirmed OV write")
	}

	var writeN, readN atomic.Int32
	proxy := newPersonaNarrowProxy(t, rawURL, func(r *http.Request, body []byte) (int, string) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/api/v1/content/write") {
			writeN.Add(1)
			return 0, ""
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/content/read") {
			if writeN.Load() >= 1 && readN.Add(1) <= 2 {
				return http.StatusBadGateway, `{"status":"error","error":{"code":"READBACK_INJECTED_502"}}`
			}
		}
		return 0, ""
	})

	proxyClient, err := openviking.New(openviking.Config{BaseURL: proxy.URL(), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	pStore := &ArchiveStore{Client: proxyClient, Paths: paths, Namespace: proxy.URL(), DataDir: dataDir, Home: home}
	_, err = pStore.Update(context.Background(), scope, "USER.md", nil, func(string, bool) (string, error) {
		return "ACKED_NEW_USER_BYTES", nil
	})
	var rbErr *ArchiveReadbackError
	if !errors.As(err, &rbErr) {
		t.Fatalf("expected *ArchiveReadbackError when write acked but readback+reconcile fail, got %T %v (writeN=%d readN=%d)", err, err, writeN.Load(), readN.Load())
	}
	if gotWrites := writeN.Load(); gotWrites != 1 {
		t.Fatalf("WriteFile content/write calls after acknowledged write = %d, want exactly 1 (never blind re-PUT)", gotWrites)
	}
	if b, rerr := os.ReadFile(mirrorPath); rerr != nil || string(b) != "ORIGINAL_USER_BYTES" {
		t.Fatalf("local mirror changed on unconfirmed readback: %q err=%v", b, rerr)
	}
	direct, found, derr := c.ReadFile(context.Background(), userURI)
	if derr != nil || !found || direct.Content != "ACKED_NEW_USER_BYTES" {
		t.Fatalf("expected OV acknowledged write to have landed: found=%v err=%v content=%q", found, derr, direct.Content)
	}
}

func TestArchiveStoreDailyAppendReadbackReconcilesWithoutDuplicate(t *testing.T) {
	c, rawURL, key, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botapprb" + strconv.Itoa(int(time.Now().UnixNano()%1000000))}
	rel := "memory/2026-12-27.md"
	uri, _ := paths.ArchiveFileURI(scope, rel)
	t.Cleanup(func() { deleteOVTestURIs(t, c, uri) })

	var writeN, readN atomic.Int32
	proxy := newPersonaNarrowProxy(t, rawURL, func(r *http.Request, body []byte) (int, string) {
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/api/v1/content/write") || strings.HasSuffix(r.URL.Path, "/api/v1/content/batch-write")) {
			writeN.Add(1)
			return 0, ""
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/content/read") {
			if writeN.Load() >= 1 && readN.Add(1) == 1 {
				return http.StatusBadGateway, `{"status":"error","error":{"code":"READBACK_FIRST_FAIL"}}`
			}
		}
		return 0, ""
	})
	proxyClient, err := openviking.New(openviking.Config{BaseURL: proxy.URL(), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	st := &ArchiveStore{Client: proxyClient, Paths: paths, Namespace: proxy.URL(), DataDir: dataDir, Home: home}
	res, err := st.Append(context.Background(), scope, rel, "APPEND_ONCE_MARKER\n", nil)
	if err != nil || !res.Synced {
		t.Fatalf("Append should reconcile successful acknowledged append via one ReadFile: err=%v res=%+v", err, res)
	}
	if got := writeN.Load(); got != 1 {
		t.Fatalf("append wrote %d times after readback error, want 1 (never blind re-append)", got)
	}
	fc, found, err := c.ReadFile(context.Background(), uri)
	if err != nil || !found || strings.Count(fc.Content, "APPEND_ONCE_MARKER") != 1 {
		t.Fatalf("OV append marker count != 1: found=%v content=%q err=%v", found, fc.Content, err)
	}
	snap := SnapshotFilePath(ArchiveScopeCacheDir(dataDir, scope), uri, rel)
	if b, rerr := os.ReadFile(snap); rerr != nil || string(b) != fc.Content {
		t.Fatalf("snapshot after append reconcile != OV: %q err=%v", b, rerr)
	}
}

func TestOwnerMirrorValidFailClosed(t *testing.T) {
	home, dataDir := setupOVIsolatedHome(t)
	_ = home
	mirror := filepath.Join(home, ".config", "alma", "USER.md")
	if OwnerMirrorValid(mirror, dataDir) {
		t.Fatal("owner mirror missing must fail closed (false)")
	}
	if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mirror, []byte("---\nname: Local\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if OwnerMirrorValid(mirror, dataDir) {
		t.Fatal("local mirror without OV sync marker must fail closed")
	}
	if err := os.WriteFile(mirror, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if OwnerMirrorValid(mirror, dataDir) {
		t.Fatal("empty owner mirror must fail closed")
	}

	c, rawURL, _, paths := personaTestOV(t)
	scope := memscope.Scope{Kind: memscope.ScopeDefault}
	uri, _ := paths.ArchiveFileURI(scope, "USER.md")
	prev, prevFound, _ := c.ReadFile(context.Background(), uri)
	t.Cleanup(func() {
		if prevFound {
			writeOVArchiveTestFile(t, c, uri, prev.Content)
		} else {
			deleteOVTestURIs(t, c, uri)
		}
	})
	st := &ArchiveStore{Client: c, Paths: paths, Namespace: rawURL, DataDir: dataDir, Home: home}
	want := "---\nname: SyncedOwner\ntelegram_id: \"555000\"\n---\nSynced owner body\n"
	if _, err := st.Write(context.Background(), scope, "USER.md", want, nil); err != nil {
		t.Fatalf("synced mirror write: %v", err)
	}
	createOwnerTestDB(t, dataDir)
	start := time.Now()
	if !OwnerMirrorValid(mirror, dataDir) {
		t.Fatal("synced mirror with matching sidecar hash must be valid")
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatalf("owner mirror check too slow (must be local-only): %v", time.Since(start))
	}
	if err := os.WriteFile(mirror, []byte(want+"tampered local edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if OwnerMirrorValid(mirror, dataDir) {
		t.Fatal("locally tampered mirror hash mismatch must fail closed")
	}
}
