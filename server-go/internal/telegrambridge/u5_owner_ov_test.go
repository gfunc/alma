package telegrambridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func u5TgOVEnv(t *testing.T) (string, string) {
	t.Helper()
	rawURL, key := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_URL")), strings.TrimSpace(os.Getenv("ALMA_TEST_OV_API_KEY"))
	if envFile := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_ENV_FILE")); envFile != "" && (rawURL == "" || key == "") {
		if b, err := os.ReadFile(envFile); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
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
		t.Skip("set ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY for real OV bridge tests")
	}
	if strings.HasSuffix(strings.TrimRight(rawURL, "/"), ":1933") {
		t.Fatalf("refusing production OV address %s", rawURL)
	}
	return strings.TrimRight(rawURL, "/"), key
}

func u5TgTestDB(t *testing.T, dataDir string) *sql.DB {
	t.Helper()
	p := filepath.Join(dataDir, store.DBFile)
	if _, err := schema.Migrate(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func u5SetTGSettings(t *testing.T, db *sql.DB, mem map[string]any) {
	t.Helper()
	root := map[string]any{"memory": mem}
	b, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b))
	if err != nil {
		t.Fatal(err)
	}
}

func TestU5TelegramOwnerGatesRequireSyncedMirrorInOV(t *testing.T) {
	ovURL, ovKey := u5TgOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userMD := "---\nname: \"George\"\ntelegram_id: \"12345\"\n---\n# George\n"
	// Unsynced local edit written directly, bypassing OV.
	if err := os.WriteFile(filepath.Join(cfgDir, "USER.md"), []byte(userMD), 0o644); err != nil {
		t.Fatal(err)
	}
	db := u5TgTestDB(t, dataDir)
	u5SetTGSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})

	if isOwnerChat(12345) {
		t.Error("isOwnerChat(12345) granted owner from unsynced USER.md in OV mode, want false (fail closed)")
	}
	if info := readOwnerInfo(home); info.telegramID != "" {
		t.Errorf("readOwnerInfo in OV with unsynced mirror returned telegramID %q, want empty", info.telegramID)
	}

	ctx := context.Background()
	st, err := persona.NewArchiveStoreForDB(ctx, db, dataDir, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", userMD, nil); err != nil {
		t.Fatalf("ArchiveStore.Write USER.md: %v", err)
	}
	if !isOwnerChat(12345) || isOwnerChat(99999) {
		t.Errorf("after OV ArchiveStore.Write isOwnerChat: owner=%v stranger=%v, want true/false", isOwnerChat(12345), isOwnerChat(99999))
	}
	if info := readOwnerInfo(home); info.telegramID != "12345" {
		t.Errorf("after sync readOwnerInfo telegramID = %q, want 12345", info.telegramID)
	}

	// Changing OV config identity fails closed because sidecar cfgHash no longer matches.
	u5SetTGSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey + "-changed"}})
	if isOwnerChat(12345) || readOwnerInfo(home).telegramID != "" {
		t.Error("owner gate still trusted mirror after OV config identity changed")
	}

	// Switching back to builtin restores legacy local mirror trust.
	u5SetTGSettings(t, db, map[string]any{"source": "builtin", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})
	if !isOwnerChat(12345) || readOwnerInfo(home).telegramID != "12345" {
		t.Error("builtin mode owner check regressed")
	}
}

func TestU5TelegramEnsureUserProfileWritesOVArchiveNotLocalBypass(t *testing.T) {
	ovURL, ovKey := u5TgOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	db := u5TgTestDB(t, dataDir)
	u5SetTGSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})

	ctx := context.Background()
	b := &Bot{s: &Service{cfg: Config{
		DB: func() *sql.DB { return db }, DataDir: dataDir, Logf: func(string, ...any) {},
	}}, ctx: ctx}
	b.ensureUserProfile(424242, "OV Tester U5", "ovu5tester")

	client, paths, _, err := persona.ResolveOVClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "people/ovu5tester.md")
	if err != nil {
		t.Fatal(err)
	}
	fc, found, err := client.ReadFile(ctx, uri)
	if err != nil {
		t.Fatalf("OV read profile %s: %v", uri, err)
	}
	if !found || !strings.Contains(fc.Content, "telegram_id: 424242") {
		t.Fatalf("bridge auto-profile did not write through OV ArchiveStore: found=%v content=%q uri=%s (local-only .md write bypasses OV)", found, fc.Content, uri)
	}
	mirrorPath := filepath.Join(home, ".config", "alma", "people", "ovu5tester.md")
	local, rerr := os.ReadFile(mirrorPath)
	if rerr != nil || !strings.Contains(string(local), "telegram_id: 424242") {
		t.Errorf("local confirmed mirror missing or mismatched after OV profile write: err=%v", rerr)
	}

	// OV failure must never overwrite or create local .md bypass and must return cleanly.
	ov500Calls := 0
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ov500Calls++
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom apiKey-should-not-leak"))
	}))
	defer srv500.Close()
	u5SetTGSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": srv500.URL, "apiKey": ovKey}})
	peopleDir := filepath.Join(home, ".config", "alma", "people")
	if err := os.MkdirAll(peopleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinelPath := filepath.Join(peopleDir, "ovfailer.md")
	sentinel := "plain local note without telegram id"
	if err := os.WriteFile(sentinelPath, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	b.ensureUserProfile(424243, "OV Fail U5", "ovfailer")
	after, _ := os.ReadFile(sentinelPath)
	if string(after) != sentinel {
		t.Errorf("OV 500 overwrote local .md mirror: got %q, want unchanged %q", string(after), sentinel)
	}
	if ov500Calls == 0 {
		t.Error("OV mode auto-profile never attempted server-side OV write before touching local files")
	}
}
