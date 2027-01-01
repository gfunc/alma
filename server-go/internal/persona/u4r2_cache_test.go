package persona

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/store"
)

func createOwnerTestDB(t *testing.T, dataDir string) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestU4R2MirrorManagedDirSymlinkRefused(t *testing.T) {
	home, dataDir := setupOVIsolatedHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	outside := t.TempDir()
	peopleLink := filepath.Join(home, ".config", "alma", "people")
	if err := os.MkdirAll(filepath.Dir(peopleLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, peopleLink); err != nil {
		t.Fatal(err)
	}
	st := &ArchiveStore{
		Client:   newU4r2MemStore(),
		Paths:    memscope.Paths{UserID: "u4r2symuser"},
		DataDir:  dataDir,
		Home:     home,
		CacheDir: filepath.Join(dataDir, "ov-cache", "u4r2sym16"),
		CfgHash:  "cfgsym",
	}
	res, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "people/symperson.md", "MUST_NOT_LAND_IN_TARGET_DIR", nil)
	if err != nil && !res.Committed {
		t.Fatalf("unexpected pre-commit error before OV write: %v", err)
	}
	if res.Synced {
		t.Errorf("mirror write into symlinked people dir must report synced=false, got %+v", res)
	}
	ents, rerr := os.ReadDir(outside)
	if rerr != nil || len(ents) != 0 {
		t.Errorf("symlink target dir received bytes despite managed-dir symlink refusal: ents=%v err=%v", ents, rerr)
	}
}

type u4r2MemStore struct {
	mu    sync.Mutex
	files map[string]openviking.FileContent
	ver   int64
}

func newU4r2MemStore() *u4r2MemStore {
	return &u4r2MemStore{files: map[string]openviking.FileContent{}}
}

func (s *u4r2MemStore) ReadFile(_ context.Context, uri string) (openviking.FileContent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fc, ok := s.files[uri]
	return fc, ok, nil
}

func (s *u4r2MemStore) WriteFile(_ context.Context, uri, content, mode string, _ []string, _ bool, exp *int64) (openviking.FileContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, exists := s.files[uri]
	if exp != nil && (!exists || cur.TimestampVersion != *exp) {
		return openviking.FileContent{}, &openviking.VersionConflictError{Expected: *exp, Actual: cur.TimestampVersion}
	}
	s.ver++
	next := content
	if mode == "append" && exists {
		next = cur.Content + content
	}
	fc := openviking.FileContent{URI: uri, Content: next, TimestampVersion: s.ver}
	s.files[uri] = fc
	return fc, nil
}

func (s *u4r2MemStore) WriteIfAbsent(_ context.Context, _, uri, content string, _ []string, _ bool) (bool, openviking.FileContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.files[uri]; ok {
		return false, cur, nil
	}
	s.ver++
	fc := openviking.FileContent{URI: uri, Content: content, TimestampVersion: s.ver}
	s.files[uri] = fc
	return true, fc, nil
}

func (s *u4r2MemStore) StatFile(_ context.Context, uri string) (openviking.FileStat, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fc, ok := s.files[uri]
	return openviking.FileStat{URI: uri, Size: int64(len(fc.Content)), TimestampVersion: fc.TimestampVersion}, ok, nil
}

func (s *u4r2MemStore) DeleteFile(_ context.Context, uri string, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, uri)
	return nil
}

type u4r2BatchFn func(ctx context.Context, uris []string) map[string]FileResult

func (f u4r2BatchFn) ReadBatch(ctx context.Context, uris []string) map[string]FileResult {
	return f(ctx, uris)
}

var u4r2HintRE = regexp.MustCompile(`Long-term Memory \(([^)]+)\)`)

func u4r2ExtractHintPath(t *testing.T, fileMem string) string {
	t.Helper()
	m := u4r2HintRE.FindStringSubmatch(fileMem)
	if len(m) < 2 {
		t.Fatalf("no Long-term Memory path hint in %q", fileMem)
	}
	return m[1]
}

func TestU4R2SnapshotURIPathsAndGenerationGuard(t *testing.T) {
	_, dataDir := setupOVIsolatedHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	paths := memscope.Paths{UserID: "u4r2snapuser"}
	cacheDir := filepath.Join(dataDir, "ov-cache", "u4r2shared16")
	scopeA := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botAr2snap"}
	scopeB := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botBr2snap"}
	uriA, _ := paths.ArchiveFileURI(scopeA, "MEMORY.md")
	uriB, _ := paths.ArchiveFileURI(scopeB, "MEMORY.md")
	contentA := "BOT_A_FULL_LONG_TERM_MEMORY_R2_MARKER\nline2\nline3\n"
	contentB := "BOT_B_FULL_LONG_TERM_MEMORY_R2_MARKER\nline2\nline3\n"

	br := u4r2BatchFn(func(_ context.Context, uris []string) map[string]FileResult {
		out := map[string]FileResult{}
		for _, u := range uris {
			switch u {
			case uriA:
				out[u] = FileResult{Content: contentA}
			case uriB:
				out[u] = FileResult{Content: contentB}
			default:
				out[u] = FileResult{Err: ErrNotFound}
			}
		}
		return out
	})
	reqA := Request{BotID: "botAr2snap", Today: "2026-12-27", Yesterday: "2026-12-26"}
	reqB := Request{BotID: "botBr2snap", Today: "2026-12-27", Yesterday: "2026-12-26"}

	resA, err := LoadOV(ctx, reqA, OVDeps{Reader: br, Paths: paths, Timeout: time.Second, CacheDir: cacheDir})
	if err != nil || resA.Degraded {
		t.Fatalf("healthy LoadOV A failed: err=%v degraded=%v", err, resA.Degraded)
	}
	resB, err := LoadOV(ctx, reqB, OVDeps{Reader: br, Paths: paths, Timeout: time.Second, CacheDir: cacheDir})
	if err != nil || resB.Degraded {
		t.Fatalf("healthy LoadOV B failed: err=%v degraded=%v", err, resB.Degraded)
	}

	pathA := u4r2ExtractHintPath(t, resA.Context.FileMemoryContext)
	pathB := u4r2ExtractHintPath(t, resB.Context.FileMemoryContext)
	if pathA == pathB {
		t.Errorf("bot A and bot B on same config cache dir cite identical snapshot file path %s", pathA)
	}
	bA, eA := os.ReadFile(pathA)
	if eA != nil || string(bA) != contentA {
		t.Errorf("path cited by A must contain A full snapshot bytes, got %q err=%v", string(bA), eA)
	}
	bB, eB := os.ReadFile(pathB)
	if eB != nil || string(bB) != contentB {
		t.Errorf("path cited by B must contain B full snapshot bytes, got %q err=%v", string(bB), eB)
	}

	// After B publishes later, degraded A must still cite and hold A's snapshot content, byte-identical context to A healthy.
	errReader := u4r2BatchFn(func(_ context.Context, uris []string) map[string]FileResult {
		out := map[string]FileResult{}
		for _, u := range uris {
			out[u] = FileResult{Err: errors.New("injected OV outage")}
		}
		return out
	})
	resADeg, err := LoadOV(ctx, reqA, OVDeps{Reader: errReader, Paths: paths, Timeout: 200 * time.Millisecond, CacheDir: cacheDir})
	if err != nil || !resADeg.Degraded {
		t.Fatalf("expected degraded LoadOV A, err=%v degraded=%v", err, resADeg.Degraded)
	}
	if resADeg.Context.FileMemoryContext != resA.Context.FileMemoryContext {
		t.Errorf("normal and degraded FileMemoryContext differ:\nhealthy=%q\ndegraded=%q", resA.Context.FileMemoryContext, resADeg.Context.FileMemoryContext)
	}
	degPathA := u4r2ExtractHintPath(t, resADeg.Context.FileMemoryContext)
	if dbA, rerr := os.ReadFile(degPathA); rerr != nil || string(dbA) != contentA {
		t.Errorf("degraded A hint path does not hold A's snapshot content: %q err=%v", string(dbA), rerr)
	}

	t.Run("slow LoadOV V1 read cannot roll back concurrent ArchiveStore V2 write or delete", func(t *testing.T) {
		scopeC := memscope.Scope{Kind: memscope.ScopeBot, BotID: "botCr2gen"}
		uriC, err := paths.ArchiveFileURI(scopeC, "MEMORY.md")
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"write", "delete"} {
			cacheDir2 := filepath.Join(dataDir, "ov-cache", "u4r2gen"+mode)
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			gated := u4r2BatchFn(func(_ context.Context, uris []string) map[string]FileResult {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-time.After(4 * time.Second):
				}
				out := map[string]FileResult{}
				for _, u := range uris {
					if u == uriC {
						out[u] = FileResult{Content: "V1_STALE_SNAPSHOT_CONTENT"}
					} else {
						out[u] = FileResult{Err: ErrNotFound}
					}
				}
				return out
			})
			type loadOut struct {
				res OVLoadResult
				err error
			}
			doneCh := make(chan loadOut, 1)
			go func() {
				r, lerr := LoadOV(ctx, Request{BotID: scopeC.BotID, Today: "2026-12-27"}, OVDeps{Reader: gated, Paths: paths, Timeout: 5 * time.Second, CacheDir: cacheDir2})
				doneCh <- loadOut{r, lerr}
			}()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("LoadOV did not reach blocked ReadBatch")
			}

			ms := newU4r2MemStore()
			if mode == "write" {
				_, _ = ms.WriteFile(ctx, uriC, "V2_CONFIRMED_ARCHIVE_CONTENT", "replace", nil, true, nil)
			}
			st := &ArchiveStore{Client: ms, Paths: paths, DataDir: dataDir, CacheDir: cacheDir2, CfgHash: "cfgu4r2"}
			if mode == "write" {
				if _, werr := st.Write(ctx, scopeC, "MEMORY.md", "V2_CONFIRMED_ARCHIVE_CONTENT", nil); werr != nil {
					t.Fatal(werr)
				}
			} else {
				if derr := st.Delete(ctx, scopeC, "MEMORY.md"); derr != nil {
					t.Fatal(derr)
				}
			}
			close(release)
			select {
			case <-doneCh:
			case <-time.After(4 * time.Second):
				t.Fatal("LoadOV did not finish after release")
			}

			manifestMu.Lock()
			entries, rerr := readOVSnapManifestUnlocked(cacheDir2)
			manifestMu.Unlock()
			if rerr != nil {
				t.Fatal(rerr)
			}
			e, ok := entries[uriC]
			if mode == "write" {
				if !ok || e.Content != "V2_CONFIRMED_ARCHIVE_CONTENT" {
					t.Errorf("stale LoadOV rolled back confirmed V2 manifest entry: %+v ok=%v", e, ok)
				}
			} else {
				if ok && e.Found {
					t.Errorf("stale LoadOV resurrected deleted manifest entry: %+v", e)
				}
			}
		}
	})
}

func TestU4R2PersistMirrorBackupAndOwnerFailClosed(t *testing.T) {
	home, dataDir := setupOVIsolatedHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	paths := memscope.Paths{UserID: "u4r2bakuser"}
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}

	newStore := func(dataDirN string) *ArchiveStore {
		return &ArchiveStore{
			Client:   newU4r2MemStore(),
			Paths:    paths,
			DataDir:  dataDirN,
			Home:     home,
			CacheDir: filepath.Join(dataDirN, "ov-cache", "u4r2bak16"),
			CfgHash:  "cfgu4r2bak",
		}
	}

	mp := filepath.Join(home, ".config", "alma", "people", "annbakr2.md")
	orig := []byte("ORIGINAL_UNSYNCED_PERSON_NOTES_U4R2\n")
	if err := os.MkdirAll(filepath.Dir(mp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mp, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	st := newStore(dataDir)
	res, err := st.Write(ctx, scopeDef, "people/annbakr2.md", "NEW_CONFIRMED_OV_PERSON_R2", nil)
	if err != nil || !res.Committed || !res.Synced {
		t.Fatalf("confirmed write failed: res=%+v err=%v", res, err)
	}
	foundBackup := false
	_ = filepath.WalkDir(filepath.Join(dataDir, "ov-backup"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, rerr := os.ReadFile(p); rerr == nil && bytes.Equal(b, orig) {
			foundBackup = true
		}
		return nil
	})
	if !foundBackup {
		t.Errorf("persistConfirmed overwrote unsynced local person mirror without byte-identical backup")
	}

	// Backup failure after OV commit must leave mirror untouched and report Committed:true, Synced:false.
	dataDir2 := filepath.Join(home, "data2")
	if err := os.MkdirAll(dataDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir2, "ov-backup"), []byte("blocker regular file"), 0o644); err != nil {
		t.Fatal(err)
	}
	mp2 := filepath.Join(home, ".config", "alma", "people", "bobbakr2.md")
	orig2 := []byte("BOB_UNSYNCED_BYTES_MUST_SURVIVE\n")
	if err := os.WriteFile(mp2, orig2, 0o644); err != nil {
		t.Fatal(err)
	}
	st2 := newStore(dataDir2)
	res2, err2 := st2.Write(ctx, scopeDef, "people/bobbakr2.md", "OV_COMMITTED_BUT_BACKUP_FAILS", nil)
	if err2 != nil {
		t.Fatalf("ArchiveStore.Write returns result rather than error on post-commit mirror sync failure, got err=%v", err2)
	}
	if !res2.Committed || res2.Synced {
		t.Errorf("backup failure after OV commit must report Committed:true Synced:false, got %+v", res2)
	}
	if b, rerr := os.ReadFile(mp2); rerr != nil || !bytes.Equal(b, orig2) {
		t.Errorf("local mirror overwritten when pre-preserve backup failed: %q err=%v", string(b), rerr)
	}

	// OwnerMirrorValid must fail closed when dataDir has no openable SQLite DB.
	// mp above is a freshly synced mirror with valid sidecar in dataDir, which has no alma.db.
	if _, statErr := os.Stat(filepath.Join(dataDir, store.DBFile)); !os.IsNotExist(statErr) {
		t.Fatalf("test precondition expects no sqlite DB in %s: %v", dataDir, statErr)
	}
	if OwnerMirrorValid(mp, dataDir) {
		t.Errorf("OwnerMirrorValid must return false when dataDir DB is missing/unopenable")
	}
}

func TestU4R2ServeOVHTTPIsolatedBeforeSource(t *testing.T) {
	home, dataDir := setupOVIsolatedHome(t)
	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "USER.md"), []byte("GLOBAL_USER_SECRET_ISOLATED_U4R2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "MEMORY.md"), []byte("GLOBAL_MEMORY_SECRET_ISOLATED_U4R2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "SECURITY.md"), []byte("LOCAL_SECURITY_RULE_U4R2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	openSettingsDB := func(source string) *sql.DB {
		p := filepath.Join(t.TempDir(), store.DBFile)
		db, err := store.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(map[string]any{
			"memory": map[string]any{
				"source":     source,
				"openviking": map[string]any{"baseUrl": "http://127.0.0.1:1", "apiKey": "unused"},
			},
		})
		if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(b)); err != nil {
			t.Fatal(err)
		}
		return db
	}

	cases := []struct {
		name string
		db   func() *sql.DB
	}{
		{"builtin source with DB", func() *sql.DB { return openSettingsDB("builtin") }},
		{"openviking source with DB", func() *sql.DB { return openSettingsDB("openviking") }},
		{"missing DB", func() *sql.DB { return nil }},
	}
	emptyDir := filepath.Join(dataDir, "no-such-db-dir")
	_ = os.MkdirAll(emptyDir, 0o755)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := tc.db()
			SetDBFunc(func() *sql.DB { return db })
			t.Cleanup(func() { SetDBFunc(nil) })
			if db == nil {
				t.Setenv("ALMA_DATA_DIR", emptyDir)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/__alma_go/turn/persona", strings.NewReader(`{"isolated":true}`))
			serveOVHTTP(rec, req, Request{Isolated: true})
			if rec.Code != http.StatusOK {
				t.Fatalf("serveOVHTTP status = %d body=%s", rec.Code, rec.Body.String())
			}
			var out struct {
				Result   *Context `json:"result"`
				Fallback string   `json:"fallback"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Result == nil {
				t.Fatalf("serveOVHTTP result missing: err=%v body=%s", err, rec.Body.String())
			}
			if out.Result.UserContext != "" || out.Result.FileMemoryContext != "" {
				t.Errorf("isolated serveOVHTTP leaked profile/memory context in %s: user=%q file=%q", tc.name, out.Result.UserContext, out.Result.FileMemoryContext)
			}
			if strings.Contains(rec.Body.String(), "GLOBAL_USER_SECRET_ISOLATED_U4R2") || strings.Contains(rec.Body.String(), "GLOBAL_MEMORY_SECRET_ISOLATED_U4R2") {
				t.Errorf("isolated serveOVHTTP response contains global secret markers: %s", rec.Body.String())
			}
			if !strings.Contains(out.Result.SecurityContext, "LOCAL_SECURITY_RULE_U4R2") {
				t.Errorf("isolated serveOVHTTP should keep local SECURITY.md rules, got %q", out.Result.SecurityContext)
			}
		})
	}
}

func TestU4R2OVDepsBudgetRecomputedAfterIdentityPersist(t *testing.T) {
	_, dataDir := setupOVIsolatedHome(t)
	pathsDir := filepath.Join(dataDir, "db")
	if err := os.MkdirAll(pathsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(pathsDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	lockedCh := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			lastPathsMu.Lock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","account_id":"acc_u4r2","user_id":"u4r2budgetuser"}`))
			lockedCh <- struct{}{}
		case "/api/v1/content/read":
			<-r.Context().Done()
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)

	settings := map[string]any{
		"memory": map[string]any{
			"source": "openviking",
			"openviking": map[string]any{
				"baseUrl":          srv.URL,
				"apiKey":           "key-budget-u4r2",
				"personaTimeoutMs": 400,
			},
		},
	}
	sb, _ := json.Marshal(settings)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(sb)); err != nil {
		t.Fatal(err)
	}

	ovClientMu.Lock()
	for k := range ovClientCache {
		delete(ovClientCache, k)
	}
	ovClientMu.Unlock()

	lockedHeld := false
	defer func() {
		if lockedHeld {
			lastPathsMu.Unlock()
		}
	}()

	budget := 400 * time.Millisecond
	start := time.Now()
	type depOut struct {
		deps OVDeps
		err  error
	}
	ch := make(chan depOut, 1)
	go func() {
		deps, derr := OVDepsForDB(context.Background(), db, "")
		ch <- depOut{deps, derr}
	}()

	select {
	case <-lockedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Identity /health was not hit")
	}
	lockedHeld = true
	time.Sleep(220 * time.Millisecond)
	lastPathsMu.Unlock()
	lockedHeld = false

	var deps OVDeps
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatal(got.err)
		}
		deps = got.deps
	case <-time.After(3 * time.Second):
		t.Fatal("OVDepsForDB hung")
	}
	deadline := start.Add(budget)
	remNow := time.Until(deadline)
	if deps.Timeout > remNow+25*time.Millisecond {
		t.Errorf("OVDepsForDB.Timeout measured before recordIdentityOnEntry disk write: deps.Timeout=%v actual remaining=%v", deps.Timeout, remNow)
	}

	lStart := time.Now()
	res, lerr := LoadOV(context.Background(), Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, deps)
	lElapsed := time.Since(lStart)
	if lerr != nil || !res.Degraded {
		t.Errorf("blackhole ReadBatch after budget should degrade cleanly: err=%v degraded=%v", lerr, res.Degraded)
	}
	if lElapsed > time.Until(deadline)+80*time.Millisecond && deps.Timeout <= 0 {
		t.Errorf("LoadOV exceeded budget with non-positive Timeout")
	}
}
