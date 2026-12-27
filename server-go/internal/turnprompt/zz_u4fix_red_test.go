package turnprompt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/store"
)

type u4fixTurnProxy struct {
	srv   *httptest.Server
	count atomic.Int64
	mu    sync.Mutex
	paths []string
}

func u4fixNewTurnProxy(t *testing.T, target string, wrap func(w http.ResponseWriter, r *http.Request, raw []byte, forward func())) *u4fixTurnProxy {
	t.Helper()
	up := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	p := &u4fixTurnProxy{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.count.Add(1)
		p.mu.Lock()
		p.paths = append(p.paths, r.Method+" "+r.URL.Path)
		p.mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		forward := func() {
			upReq, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(target, "/")+r.URL.RequestURI(), bytes.NewReader(raw))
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
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(b)
		}
		if wrap != nil {
			wrap(w, r, raw, forward)
			return
		}
		forward()
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *u4fixTurnProxy) pathsSnapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.paths...)
}

func u4fixTurnEnv(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	rawURL := os.Getenv("ALMA_TEST_OV_URL")
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if rawURL == "" || key == "" {
		t.Skip("ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Port() == "" || u.Port() == "1933" {
		t.Fatalf("unsafe OV URL %q", rawURL)
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return c, strings.TrimRight(rawURL, "/"), key, memscope.Paths{UserID: id.UserID}
}

func u4fixTurnDB(t *testing.T, baseURL, key string, timeoutMs int, apiKeyOverride *string) (*sql.DB, string, string) {
	t.Helper()
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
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
	if _, err := db.Exec(`
CREATE TABLE chat_threads (id TEXT PRIMARY KEY, title TEXT, parent_thread_id TEXT);
CREATE TABLE channel_mappings (thread_id TEXT, external_chat_id TEXT, is_active INTEGER);
CREATE TABLE remote_hosts (id TEXT PRIMARY KEY, name TEXT NOT NULL, ssh_target TEXT NOT NULL);
CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL);
`); err != nil {
		t.Fatal(err)
	}

	u4fixWriteTurnSettings(t, db, baseURL, key, timeoutMs, apiKeyOverride)
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })
	return db, home, dataDir
}

func u4fixWriteTurnSettings(t *testing.T, db *sql.DB, baseURL, key string, timeoutMs int, apiKeyOverride *string) bool {
	t.Helper()
	k := key
	if apiKeyOverride != nil {
		k = *apiKeyOverride
	}
	b, err := json.Marshal(map[string]any{
		"memory": map[string]any{
			"source":               "openviking",
			"enabled":              true,
			"autoRetrieve":         true,
			"maxRetrievedMemories": float64(5),
			"openviking": map[string]any{
				"baseUrl":          baseURL,
				"apiKey":           k,
				"personaTimeoutMs": float64(timeoutMs),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(b)); err != nil {
		t.Fatal(err)
	}
	return true
}

func TestU4FixIsolatedColdCacheZeroOVHTTPAndSecurityContext(t *testing.T) {
	_, rawURL, key, _ := u4fixTurnEnv(t)
	p := u4fixNewTurnProxy(t, rawURL, nil)
	db, home, _ := u4fixTurnDB(t, p.srv.URL, key, 800, nil)
	_ = db

	cfg := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(filepath.Join(cfg, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	secMarker := "U4FIX_ISO_SEC_RULE_MARKER"
	for name, content := range map[string]string{
		"SECURITY.md": secMarker + "\n",
		"USER.md":     "GLOBAL_LOCAL_USER_MUST_NOT_LEAK\n",
		"MEMORY.md":   "GLOBAL_LOCAL_MEM_MUST_NOT_LEAK\n",
		"SOUL.md":     "GLOBAL_LOCAL_SOUL_MUST_NOT_LEAK\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if p.count.Load() != 0 {
		t.Fatalf("counting proxy already saw requests before isolated test: %d", p.count.Load())
	}

	srv := httptest.NewServer(http.HandlerFunc(persona.ServeHTTP))
	t.Cleanup(srv.Close)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Post(srv.URL+persona.BridgePath, "application/json",
		bytes.NewBufferString(`{"workspacePath":"","today":"2026-12-27","yesterday":"2026-12-26","isolated":true}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var httpOut struct {
		Result *persona.Context `json:"result"`
	}
	if err := json.Unmarshal(raw, &httpOut); err != nil || httpOut.Result == nil || resp.StatusCode != 200 {
		t.Fatalf("isolated persona bridge failed: st=%d err=%v body=%s", resp.StatusCode, err, raw)
	}
	if !strings.Contains(httpOut.Result.SecurityContext, secMarker) || httpOut.Result.UserContext != "" || httpOut.Result.FileMemoryContext != "" || httpOut.Result.SoulContext != "" {
		t.Fatalf("isolated serveOVHTTP persona must contain only local security rules: %+v", httpOut.Result)
	}
	if got := p.count.Load(); got != 0 {
		t.Errorf("isolated cold-cache OV HTTP request count = %d after serveOVHTTP, want 0 (paths=%v)", got, p.pathsSnapshot())
	}

	b := &Bridge{DB: func() *sql.DB { return db }}
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.Local)
	f, err := b.GatherContext(context.Background(), Request{ThreadID: "t-iso-cold", NowMs: float64(now.UnixMilli()), Isolated: true})
	if err != nil || f == nil {
		t.Fatalf("isolated GatherContext error: %v", err)
	}
	if !strings.Contains(f.Persona.SecurityContext, secMarker) || f.Persona.UserContext != "" || f.Persona.FileMemoryContext != "" || f.Persona.SoulContext != "" {
		t.Fatalf("isolated GatherContext persona must only carry local security rules: %+v", f.Persona)
	}
	if got := p.count.Load(); got != 0 {
		t.Fatalf("isolated cold-cache OV HTTP request count = %d after both entries, want 0 (paths=%v)", got, p.pathsSnapshot())
	}
}

func TestU4FixOVDepsBudgetFloorRemovalAndConfigErrorDegrade(t *testing.T) {
	c, rawURL, key, paths := u4fixTurnEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	t.Run("cold identity remainder smaller than old floor never extended", func(t *testing.T) {
		p := u4fixNewTurnProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, raw []byte, forward func()) {
			if r.Method == http.MethodGet && r.URL.Path == "/health" {
				start := time.Now()
				upReq, _ := http.NewRequest(http.MethodGet, rawURL+"/health", nil)
				upReq.Header.Set("X-API-Key", key)
				resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(upReq)
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					target := 293 * time.Millisecond
					if rem := target - time.Since(start); rem > 0 {
						time.Sleep(rem)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(resp.StatusCode)
					_, _ = w.Write(b)
					return
				}
			}
			if strings.Contains(r.URL.Path, "/api/v1/content/read") {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
					w.WriteHeader(504)
					return
				}
			}
			forward()
		})
		db, _, _ := u4fixTurnDB(t, p.srv.URL, key, 300, nil)
		cacheDir := filepath.Join(t.TempDir(), "cache")
		deps, derr := persona.OVDepsForDB(ctx, db, cacheDir)
		if derr != nil {
			t.Fatalf("OVDepsForDB must not return error: %v", derr)
		}
		if deps.Timeout > 11*time.Millisecond {
			t.Fatalf("OVDepsForDB extended remaining budget below old 20ms floor: Timeout=%v want <=11ms (deadline ~7ms)", deps.Timeout)
		}
	})

	t.Run("spent identity budget uses tiny timeout not old 10ms floor", func(t *testing.T) {
		p := u4fixNewTurnProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, raw []byte, forward func()) {
			if r.Method == http.MethodGet && r.URL.Path == "/health" {
				time.Sleep(500 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = io.WriteString(w, `{"status":"ok","account_id":"late","user_id":"late"}`)
				return
			}
			forward()
		})
		db, _, _ := u4fixTurnDB(t, p.srv.URL, key, 300, nil)
		deps, derr := persona.OVDepsForDB(ctx, db, filepath.Join(t.TempDir(), "cache"))
		if derr != nil {
			t.Fatalf("OVDepsForDB on identity timeout must not return error: %v", derr)
		}
		if deps.Timeout > 3*time.Millisecond {
			t.Fatalf("OVDepsForDB on spent budget must not apply 10ms floor: Timeout=%v want <=3ms", deps.Timeout)
		}
		lres, lerr := persona.LoadOV(ctx, persona.Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, deps)
		if lerr != nil || !lres.Degraded || lres.Context == nil {
			t.Fatalf("LoadOV with spent-budget error reader should degrade cleanly: err=%v degraded=%v", lerr, lres.Degraded)
		}
	})

	t.Run("default 800ms blackhole GatherContext cold identity budget within 850ms", func(t *testing.T) {
		bh := u4fixNewTurnProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, raw []byte, forward func()) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Second):
				w.WriteHeader(504)
				return
			}
		})
		db, home, _ := u4fixTurnDB(t, bh.srv.URL, key, 800, nil)
		cfg := filepath.Join(home, ".config", "alma")
		if err := os.MkdirAll(cfg, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg, "SECURITY.md"), []byte("LOCAL_SEC_RULE_FOR_BH\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		b := &Bridge{DB: func() *sql.DB { return db }}
		t0 := time.Now()
		f, err := b.GatherContext(ctx, Request{ThreadID: "t-bh-cold", NowMs: float64(time.Now().UnixMilli())})
		dt := time.Since(t0)
		t.Logf("cold_identity_blackhole_gather_elapsed_ms=%.3f", float64(dt.Microseconds())/1000.0)
		if err != nil || f == nil {
			t.Fatalf("cold blackhole GatherContext must not return error: err=%v", err)
		}
		if dt > 850*time.Millisecond {
			t.Fatalf("cold blackhole GatherContext elapsed %v > 850ms budget", dt)
		}
		if f.Persona.SecurityContext == "" {
			t.Fatal("degraded GatherContext lost local SecurityContext")
		}
	})

	t.Run("ovClientFor config error degrades to snapshots with result on both entries", func(t *testing.T) {
		p := u4fixNewTurnProxy(t, rawURL, nil)
		db, home, dataDir := u4fixTurnDB(t, p.srv.URL, key, 800, nil)
		cfg := filepath.Join(home, ".config", "alma")
		if err := os.MkdirAll(cfg, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg, "SECURITY.md"), []byte("CFG_ERR_SEC_RULE\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
		userURI, _ := paths.ArchiveFileURI(scopeDef, "USER.md")
		memURI, _ := paths.ArchiveFileURI(scopeDef, "MEMORY.md")
		prevU, prevUF, _ := c.ReadFile(ctx, userURI)
		prevM, prevMF, _ := c.ReadFile(ctx, memURI)
		t.Cleanup(func() {
			if prevUF {
				_, _ = c.WriteFile(context.Background(), userURI, prevU.Content, "replace", nil, true, nil)
			} else {
				_ = c.DeleteFile(context.Background(), userURI, false)
			}
			if prevMF {
				_, _ = c.WriteFile(context.Background(), memURI, prevM.Content, "replace", nil, true, nil)
			} else {
				_ = c.DeleteFile(context.Background(), memURI, false)
			}
		})
		_, _ = c.WriteFile(ctx, userURI, "---\nname: CfgErrOwner\n---\nCFG_ERR_USER_MARKER\n", "replace", nil, true, nil)
		_, _ = c.WriteFile(ctx, memURI, "CFG_ERR_MEM_MARKER body line\n", "replace", nil, true, nil)

		baseTrim := strings.TrimRight(p.srv.URL, "/")
		sum := sha256.Sum256([]byte(baseTrim + "\n\n"))
		cfgDir := filepath.Join(dataDir, "ov-cache", hex.EncodeToString(sum[:])[:16])
		warm, werr := persona.LoadOV(ctx, persona.Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, persona.OVDeps{
			Reader: persona.NewOVBatchReader(c), Paths: paths, Timeout: 3 * time.Second, CacheDir: cfgDir,
		})
		if werr != nil || warm.Degraded || !strings.Contains(warm.Context.UserContext, "CFG_ERR_USER_MARKER") {
			t.Fatalf("warm reference LoadOV failed: err=%v degraded=%v ctx=%+v", werr, warm.Degraded, warm.Context)
		}

		emptyKey := ""
		u4fixWriteTurnSettings(t, db, p.srv.URL, key, 800, &emptyKey)

		b := &Bridge{DB: func() *sql.DB { return db }}
		now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.Local)
		f, gerr := b.GatherContext(ctx, Request{ThreadID: "t-cfg-err", NowMs: float64(now.UnixMilli())})
		if gerr != nil || f == nil {
			t.Fatalf("GatherContext on OV config error must degrade with err==nil, got err=%v", gerr)
		}
		if f.MemorySource != "openviking" || f.Persona.UserContext != warm.Context.UserContext || f.Persona.FileMemoryContext != warm.Context.FileMemoryContext {
			t.Fatalf("config-error degraded GatherContext did not use cached snapshots: %+v want user=%q", f.Persona, warm.Context.UserContext)
		}

		srv := httptest.NewServer(http.HandlerFunc(persona.ServeHTTP))
		defer srv.Close()
		resp, herr := (&http.Client{Timeout: 10 * time.Second}).Post(srv.URL+persona.BridgePath, "application/json",
			bytes.NewBufferString(`{"workspacePath":"","today":"2026-12-27","yesterday":"2026-12-26"}`))
		if herr != nil {
			t.Fatal(herr)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var out struct {
			Result *persona.Context `json:"result"`
		}
		_ = json.Unmarshal(raw, &out)
		if resp.StatusCode != 200 || out.Result == nil {
			t.Fatalf("serveOVHTTP on OV config error must return HTTP 200 with result, got st=%d body=%s", resp.StatusCode, raw)
		}
		if out.Result.UserContext != warm.Context.UserContext {
			t.Fatalf("serveOVHTTP config-error snapshot context mismatch: got %q want %q", out.Result.UserContext, warm.Context.UserContext)
		}
	})
}

func TestU4FixBotIdentityPromptSourceAwareAndChannelGlobalOwner(t *testing.T) {
	_, rawURL, key, _ := u4fixTurnEnv(t)
	db, home, _ := u4fixTurnDB(t, rawURL, key, 800, nil)
	memDir := filepath.Join(home, ".config", "alma", "bots", "botPromptFix")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localPrompt := "ACTIVE BOT IDENTITY — You are TestBot (@testbot).\n- YOUR OWN MEMORY lives in " + memDir + "/: MEMORY.md (long-term). Read and write your memory there."

	b := &Bridge{DB: func() *sql.DB { return db }}
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.Local)
	f, err := b.GatherContext(context.Background(), Request{
		ThreadID: "t-bp", NowMs: float64(now.UnixMilli()), MemoryDir: memDir, BotIdentityPrompt: localPrompt,
	})
	if err != nil || f == nil {
		t.Fatalf("GatherContext bot prompt failed: %v", err)
	}
	p := Assemble(f)
	idx := strings.Index(p.SystemPrompt, "ACTIVE BOT IDENTITY")
	if idx < 0 {
		t.Errorf("assembled system prompt missing BotIdentityPrompt section: %.400s", p.SystemPrompt)
	} else {
		section := p.SystemPrompt[idx:]
		if strings.Contains(section, "Read and write your memory there") {
			t.Errorf("OV bot prompt section still instructs direct local memory file writes: %q", section)
		}
		if !strings.Contains(section, "alma memory") {
			t.Errorf("OV bot prompt section must teach alma memory CLI commands: %q", section)
		}
	}

	if _, err := db.Exec(`UPDATE app_settings SET settings_data = '{"memory":{"source":"builtin"}}' WHERE id = 'default'`); err != nil {
		t.Fatal(err)
	}
	fb, err := b.GatherContext(context.Background(), Request{
		ThreadID: "t-bp-builtin", NowMs: float64(now.UnixMilli()), MemoryDir: memDir, BotIdentityPrompt: localPrompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	pb := Assemble(fb)
	if !strings.Contains(pb.SystemPrompt, "Read and write your memory there") {
		t.Error("builtin bot prompt must keep original local memory path guidance byte-identical")
	}

	gp, err := ChannelFor("telegram-group", "openviking")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gp.System, "alma user show --global") || !strings.Contains(strings.ToLower(gp.System), "partner") {
		t.Fatalf("OV telegram-group prompt must teach alma user show --global and explain partner profile: %s", gp.System)
	}
	gb, err := Channel("telegram-group")
	if err != nil || !strings.Contains(gb.System, "~/.config/alma/USER.md") || strings.Contains(gb.System, "--global") {
		t.Fatalf("builtin telegram-group channel text must stay unchanged: %s", gb.System)
	}
}
