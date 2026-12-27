package ovmigrate_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/store"
)

func ovmTestClient(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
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
		t.Skip("set real OpenViking test env for ovmigrate tests")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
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

type countingFileStore struct {
	ovmigrate.FileStore
	writes *atomic.Int32
}

func (s *countingFileStore) WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error) {
	s.writes.Add(1)
	return s.FileStore.WriteFile(ctx, uri, content, mode, tags, vectorsOnly, expectedVersion)
}

func ovmReadTags(t *testing.T, baseURL, key, uri string) []string {
	t.Helper()
	q := url.Values{"uri": {uri}}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/fs/attrs?"+q.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", key)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Result struct {
			Attrs struct {
				Tags []string `json:"tags"`
			} `json:"attrs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode attrs %s: %v", raw, err)
	}
	return out.Result.Attrs.Tags
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}

func TestOVMigrateIdempotentPartialFailureAndExport(t *testing.T) {
	realC, rawURL, key, paths := ovmTestClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "alma-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	botID := "u4mig" + strconv.Itoa(int(time.Now().UnixNano()%100000000))
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	localDir := filepath.Join(home, ".config", "alma", "bots", botID)
	localFiles := map[string]string{
		"MEMORY.md":             "legacy MEMORY bytes 🚀\n",
		"memory/2027-01-10.md":  "daily one bytes\n",
		"memory/2027-01-11.md":  "daily two bytes\n",
		"USER.md":               "---\nname: MigBotUser\ntelegram_id: \"5150\"\n---\nbot user body\n",
		"people/amy.md":         "---\ntelegram_id: \"99\"\n---\namy body\n",
		"memory/not-a-date.md":  "must stay local because date is invalid\n",
		"SOUL.md":               "soul stays local untouched\n",
		"people/amy.avatar.jpg": "\xff\xd8\xff\x00binaryavatar",
	}
	for rel, content := range localFiles {
		p := filepath.Join(localDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dbPath := filepath.Join(dataDir, store.DBFile)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE memories (id TEXT PRIMARY KEY, content TEXT NOT NULL, metadata TEXT NOT NULL, thread_id TEXT, message_id TEXT, user_id TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	ovSettingsJSON, err := json.Marshal(map[string]any{"memory": map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": rawURL, "apiKey": key}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(ovSettingsJSON)); err != nil {
		t.Fatal(err)
	}
	runTok := "migrun" + strconv.Itoa(int(time.Now().UnixNano()%100000000))
	factAlpha := "fact-alpha " + runTok
	factBeta := "fact-beta " + runTok
	insertRow := func(id, content, meta string) {
		if _, err := db.Exec(`INSERT INTO memories (id, content, metadata, created_at, updated_at) VALUES (?, ?, ?, 'c', 'u')`, id, content, meta); err != nil {
			t.Fatal(err)
		}
	}
	insertRow("r1", factAlpha, `{"source":"manual","botId":"`+botID+`"}`)
	insertRow("r2", factAlpha, `{"source":"manual","botId":"`+botID+`"}`)
	insertRow("r3", factBeta, `{"source":"auto","botId":"`+botID+`"}`)
	insertRow("r4", "other-bot "+runTok, `{"botId":"otherbot"}`)
	insertRow("r5", "activity-only "+runTok, `{"activitySource":"activity_session"}`)

	memURI0, _ := paths.ArchiveFileURI(scope, "MEMORY.md")
	scopeRootURI := strings.TrimSuffix(memURI0, "/MEMORY.md")
	_ = realC.DeleteFile(context.Background(), scopeRootURI, true)
	var createdExplicit []string
	t.Cleanup(func() {
		_ = realC.DeleteFile(context.Background(), scopeRootURI, true)
		for _, u := range createdExplicit {
			_ = realC.DeleteFile(context.Background(), u, true)
		}
	})

	var postWrites atomic.Int32
	var faultOn atomic.Bool
	faultOn.Store(true)
	up := &http.Client{Timeout: 30 * time.Second}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if faultOn.Load() && r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/api/v1/content/write") || strings.HasSuffix(r.URL.Path, "/api/v1/content/batch-write")) {
			if postWrites.Add(1) == 3 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"status":"error","error":{"code":"MIGRATE_MID_RUN_500"}}`))
				return
			}
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(rawURL, "/")+r.URL.RequestURI(), bytes.NewReader(raw))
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

	proxyClient, err := openviking.New(openviking.Config{BaseURL: proxy.URL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}

	baseOpts := ovmigrate.Options{
		Paths:    paths,
		Scope:    scope,
		LocalDir: localDir,
		DataDir:  dataDir,
		ScopeKey: "u4mig-" + botID,
		BaseURL:  rawURL,
		APIKey:   key,
		DB:       db,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	opts1 := baseOpts
	opts1.Store = proxyClient
	opts1.BaseURL = proxy.URL
	res1, err1 := ovmigrate.Migrate(ctx, opts1)
	if err1 == nil {
		t.Fatalf("Run 1 with mid-run OV 500 must fail, got success: %+v", res1)
	}
	donePath := ovmigrate.DonePath(baseOpts)
	if _, err := os.Stat(donePath); !os.IsNotExist(err) {
		t.Fatalf(".done marker must NOT exist after partial failure: err=%v", err)
	}
	for _, rel := range []string{"MEMORY.md", "memory/2027-01-10.md", "memory/2027-01-11.md", "USER.md", "people/amy.md"} {
		b, err := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(rel)))
		if err != nil || string(b) != localFiles[rel] {
			t.Fatalf("local original %s must stay intact on failed migration: %q err=%v", rel, b, err)
		}
	}
	stInfo := ovmigrate.Status(baseOpts)
	if stInfo.Done {
		t.Fatal("Status(opts).Done must be false after partial failure")
	}
	t.Logf("run 1 partial failure expected: err=%v filesCompleted=%d", err1, stInfo.FilesCompleted)

	faultOn.Store(false)
	opts2 := baseOpts
	opts2.Store = realC
	res2, err2 := ovmigrate.Migrate(ctx, opts2)
	if err2 != nil {
		t.Fatalf("Run 2 after fault cleared must succeed: %v", err2)
	}
	if !res2.Done {
		t.Fatalf("Run 2 Result.Done = false: %+v", res2)
	}
	if _, err := os.Stat(donePath); err != nil {
		t.Fatalf(".done marker missing after full success: %v", err)
	}

	migrateRels := []string{"MEMORY.md", "memory/2027-01-10.md", "memory/2027-01-11.md", "USER.md", "people/amy.md"}
	archiveURIs := map[string]string{}
	for _, rel := range migrateRels {
		uri, err := paths.ArchiveFileURI(scope, rel)
		if err != nil {
			t.Fatal(err)
		}
		archiveURIs[rel] = uri
		fc, found, err := realC.ReadFile(ctx, uri)
		if err != nil || !found {
			t.Fatalf("migrated OV file missing %s: found=%v err=%v", rel, found, err)
		}
		if fc.Content != localFiles[rel] {
			t.Fatalf("migrated OV bytes differ for %s: got %q want %q", rel, fc.Content, localFiles[rel])
		}
		tags := ovmReadTags(t, rawURL, key, uri)
		if !hasTag(tags, "source=alma-migrated") {
			t.Fatalf("archive file %s missing tag source=alma-migrated: tags=%v", rel, tags)
		}
	}
	if _, found, err := realC.StatFile(ctx, scopeRootURI+"/memory/not-a-date.md"); err == nil && found {
		t.Fatal("non-whitelist memory/not-a-date.md must not be migrated to OV")
	}
	if !hasTag(ovmReadTags(t, rawURL, key, archiveURIs["USER.md"]), "source=alma-migrated") {
		t.Fatal("USER.md migrated tag check failed")
	}

	if len(res2.MemoryURIs) != 2 {
		t.Fatalf("explicit memory import count = %d (%v), want 2 unique non-activity facts for this bot", len(res2.MemoryURIs), res2.MemoryURIs)
	}
	seenContents := map[string]bool{}
	for _, u := range res2.MemoryURIs {
		createdExplicit = append(createdExplicit, u)
		fc, found, err := realC.ReadFile(ctx, u)
		if err != nil || !found {
			t.Fatalf("imported explicit memory missing %s: %v", u, err)
		}
		seenContents[fc.Content] = true
		tags := ovmReadTags(t, rawURL, key, u)
		if !hasTag(tags, "source=alma") || !hasTag(tags, "alma-migrated=true") {
			t.Fatalf("explicit migrated memory tags = %v, want source=alma and alma-migrated=true", tags)
		}
	}
	if !seenContents[factAlpha] || !seenContents[factBeta] {
		t.Fatalf("imported explicit contents missing expected facts: %v", seenContents)
	}

	if res2.BackupDir == "" {
		t.Fatal("BackupDir empty after successful migration")
	}
	for _, rel := range []string{"MEMORY.md", "memory/2027-01-10.md", "memory/2027-01-11.md"} {
		if _, err := os.Stat(filepath.Join(localDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("legacy local file %s should have been moved out of localDir after success: err=%v", rel, err)
		}
		b, err := os.ReadFile(filepath.Join(res2.BackupDir, filepath.FromSlash(rel)))
		if err != nil || string(b) != localFiles[rel] {
			t.Fatalf("backup copy of %s mismatch: %q err=%v", rel, b, err)
		}
	}
	for _, rel := range []string{"USER.md", "people/amy.md", "SOUL.md", "people/amy.avatar.jpg", "memory/not-a-date.md"} {
		b, err := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(rel)))
		if err != nil || string(b) != localFiles[rel] {
			t.Fatalf("mirror/local file %s must remain at original path byte-identical: %q err=%v", rel, b, err)
		}
	}
	if !persona.OwnerMirrorValid(filepath.Join(localDir, "USER.md"), dataDir) {
		t.Fatal("migrated USER.md mirror must have valid sync sidecar marker")
	}

	type statSnap struct {
		version, size int64
	}
	versionsBefore := map[string]statSnap{}
	for _, u := range append(append([]string{}, archiveURIsValues(archiveURIs)...), res2.MemoryURIs...) {
		st, found, err := realC.StatFile(ctx, u)
		if err != nil || !found {
			t.Fatalf("StatFile before run 3 %s: found=%v err=%v", u, found, err)
		}
		versionsBefore[u] = statSnap{st.TimestampVersion, st.Size}
	}
	var run3Writes atomic.Int32
	opts3 := baseOpts
	opts3.Store = &countingFileStore{FileStore: realC, writes: &run3Writes}
	res3, err3 := ovmigrate.Migrate(ctx, opts3)
	if err3 != nil {
		t.Fatalf("Run 3 (idempotent rerun) err: %v", err3)
	}
	if !res3.Skipped {
		t.Fatalf("Run 3 after .done must report Skipped=true, got %+v", res3)
	}
	if run3Writes.Load() != 0 {
		t.Fatalf("Run 3 performed %d OV WriteFile calls after .done, want 0", run3Writes.Load())
	}
	for u, want := range versionsBefore {
		st, found, err := realC.StatFile(ctx, u)
		if err != nil || !found || st.TimestampVersion != want.version || st.Size != want.size {
			t.Fatalf("OV file changed on no-op rerun %s: before=%+v after=%+v found=%v err=%v", u, want, st, found, err)
		}
	}

	exportDir := filepath.Join(home, "ov-export-out")
	exRes, exErr := ovmigrate.Export(ctx, ovmigrate.ExportOptions{
		Store:   realC,
		Paths:   paths,
		Scope:   scope,
		Dir:     exportDir,
		BaseURL: rawURL,
		APIKey:  key,
	})
	if exErr != nil {
		t.Fatalf("Export failed: %v", exErr)
	}
	if len(exRes.Files) < 5 {
		t.Fatalf("Export files count = %d (%v), want >= 5 archive files", len(exRes.Files), exRes.Files)
	}
	for _, rel := range migrateRels {
		exportedBytes, err := os.ReadFile(filepath.Join(exportDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("exported file missing on disk %s: %v", rel, err)
		}
		ovfc, found, err := realC.ReadFile(ctx, archiveURIs[rel])
		if err != nil || !found {
			t.Fatalf("OV read for export comparison failed %s: %v", rel, err)
		}
		if string(exportedBytes) != ovfc.Content {
			t.Fatalf("export not byte-identical to OV content/read for %s", rel)
		}
	}
}

func archiveURIsValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func TestOVExportStandaloneByteIdentical(t *testing.T) {
	c, rawURL, key, paths := ovmTestClient(t)
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: "u4exp" + strconv.Itoa(int(time.Now().UnixNano()%100000000))}
	rels := map[string]string{
		"MEMORY.md":            "export memory exact 🚀 bytes\n",
		"memory/2027-03-01.md": "export daily exact bytes\n",
		"people/carol.md":      "---\ntelegram_id: \"123\"\n---\ncarol body\n",
	}
	uris := make([]string, 0, len(rels))
	for rel, content := range rels {
		u, err := paths.ArchiveFileURI(scope, rel)
		if err != nil {
			t.Fatal(err)
		}
		uris = append(uris, u)
		if _, err := c.WriteFile(context.Background(), u, content, "replace", []string{"source=alma-migrated"}, true, nil); err != nil {
			t.Fatalf("seed OV %s: %v", rel, err)
		}
	}
	rootURI := strings.TrimSuffix(uris[0], "/MEMORY.md")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), rootURI, true) })

	outDir := filepath.Join(t.TempDir(), "exported")
	res, err := ovmigrate.Export(context.Background(), ovmigrate.ExportOptions{
		Store:   c,
		Paths:   paths,
		Scope:   scope,
		Dir:     outDir,
		BaseURL: rawURL,
		APIKey:  key,
	})
	if err != nil {
		t.Fatalf("Export returned error: %v", err)
	}
	if len(res.Files) != len(rels) {
		t.Fatalf("exported file count = %d (%v), want %d (%v)", len(res.Files), res.Files, len(rels), rels)
	}
	for rel, want := range rels {
		b, err := os.ReadFile(filepath.Join(outDir, filepath.FromSlash(rel)))
		if err != nil || string(b) != want {
			t.Fatalf("exported %s bytes = %q (err=%v), want exact %q", rel, b, err, want)
		}
	}
}
