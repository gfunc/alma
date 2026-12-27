package discordbridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

var u5PkgOVOnce_u5dc sync.Once
var u5PkgOVURL_u5dc, u5PkgOVKey_u5dc string
var u5PkgOVErr_u5dc error

func u5DcOVEnv(t *testing.T) (string, string) {
	t.Helper()
	u5PkgOVOnce_u5dc.Do(func() {
		script := os.Getenv("ALMA_OV_TEST_SCRIPT")
		if script == "" {
			abs, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "ov-test-docker.sh"))
			if err != nil {
				u5PkgOVErr_u5dc = err
				return
			}
			script = abs
		}
		startOne := func() (string, error) {
			cmd := exec.Command("/bin/bash", script, "start", "u5dc")
			cmd.Env = append(os.Environ(), "OV_PORT=19452")
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		out, err := startOne()
		if err != nil {
			cleanCmd := exec.Command("/bin/bash", script, "clean", "u5dc")
			_ = cleanCmd.Run()
			out, err = startOne()
		}
		if err != nil {
			u5PkgOVErr_u5dc = fmt.Errorf("start u5dc: %v (%s)", err, strings.TrimSpace(out))
			return
		}
		kv := map[string]string{}
		for _, ln := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok {
				kv[k] = v
			}
		}
		rawURL := strings.TrimRight(strings.TrimSpace(kv["URL"]), "/")
		clientEnv := kv["CLIENT_ENV"]
		key := ""
		if b, rerr := os.ReadFile(clientEnv); rerr == nil {
			for _, ln := range strings.Split(string(b), "\n") {
				if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok && k == "ALMA_TEST_OV_API_KEY" {
					key = v
				}
			}
		}
		key = strings.TrimSpace(key)
		if rawURL == "" || key == "" || strings.HasSuffix(rawURL, ":1933") {
			u5PkgOVErr_u5dc = fmt.Errorf("invalid or refused OV endpoint %q", rawURL)
			return
		}
		u5PkgOVURL_u5dc, u5PkgOVKey_u5dc = rawURL, key
	})
	if u5PkgOVErr_u5dc != nil {
		t.Fatalf("isolated OV container setup failed: %v", u5PkgOVErr_u5dc)
	}
	return u5PkgOVURL_u5dc, u5PkgOVKey_u5dc
}

func u5DcDB(t *testing.T, dataDir string) *sql.DB {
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

func u5SetDcSettings(t *testing.T, db *sql.DB, mem map[string]any) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"memory": mem})
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b)); err != nil {
		t.Fatal(err)
	}
}

func TestU5DiscordIsOwnerRequiresSyncedMirrorInOV(t *testing.T) {
	ovURL, ovKey := u5DcOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userMD := "---\ndiscord_id: \"901\"\nname: Owner\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "USER.md"), []byte(userMD), 0o644); err != nil {
		t.Fatal(err)
	}
	db := u5DcDB(t, dataDir)
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})

	if isOwner("901") {
		t.Error("discord isOwner(901) trusted unsynced USER.md in OV mode, want false (selfie gate would allow non-owner)")
	}
	if info := readOwnerInfo(home); info.discordID != "" {
		t.Errorf("discord readOwnerInfo returned discordID %q from unsynced mirror, want empty", info.discordID)
	}

	ctx := context.Background()
	st, err := persona.NewArchiveStoreForDB(ctx, db, dataDir, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", userMD, nil); err != nil {
		t.Fatal(err)
	}
	if !isOwner("901") || isOwner("902") || isOwner("") {
		t.Errorf("after OV USER.md sync isOwner results: 901=%v 902=%v empty=%v", isOwner("901"), isOwner("902"), isOwner(""))
	}
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL + "/alt", "apiKey": ovKey}})
	if isOwner("901") {
		t.Error("isOwner still true after OV baseUrl changed (cfgHash mismatch must fail closed)")
	}
	u5SetDcSettings(t, db, map[string]any{"source": "builtin"})
	if !isOwner("901") {
		t.Error("builtin isOwner must remain unchanged")
	}
}

func TestU5DiscordEnsureProfileWritesOVArchiveNotLocalBypass(t *testing.T) {
	ovURL, ovKey := u5DcOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	db := u5DcDB(t, dataDir)
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})
	ctx := context.Background()

	b := &Bot{s: &Service{cfg: Config{DB: func() *sql.DB { return db }, DataDir: dataDir, Logf: func(string, ...any) {}}}, ctx: ctx}
	b.ensureProfile(home, "55001", "dcu5user", "dcu5safe", "")

	client, paths, _, err := persona.ResolveOVClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "people/dcu5safe.md")
	if err != nil {
		t.Fatal(err)
	}
	fc, found, err := client.ReadFile(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	if !found || !strings.Contains(fc.Content, `discord_id: "55001"`) {
		t.Fatalf("discord ensureProfile did not write profile to OV archive: found=%v content=%q uri=%s", found, fc.Content, uri)
	}

	// OV 500: local .md must not be written as fallback.
	ov500Calls := 0
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ov500Calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": srv500.URL, "apiKey": ovKey}})
	b.ensureProfile(home, "55002", "dcfail", "dcfailu5", "")
	if _, err := os.Stat(filepath.Join(home, ".config", "alma", "people", "dcfailu5.md")); !os.IsNotExist(err) {
		t.Errorf("OV 500 left local fallback .md file created (err=%v), must never fall back to local write in OV mode", err)
	}
	if ov500Calls == 0 {
		t.Error("OV 500 branch never attempted OV write")
	}
}
