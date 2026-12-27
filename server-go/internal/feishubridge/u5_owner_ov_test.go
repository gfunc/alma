package feishubridge

import (
	"context"
	"encoding/json"
	"fmt"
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

var u5PkgOVOnce_u5fs sync.Once
var u5PkgOVURL_u5fs, u5PkgOVKey_u5fs string
var u5PkgOVErr_u5fs error

func u5FeishuOVEnv(t *testing.T) (string, string) {
	t.Helper()
	u5PkgOVOnce_u5fs.Do(func() {
		script := os.Getenv("ALMA_OV_TEST_SCRIPT")
		if script == "" {
			abs, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "ov-test-docker.sh"))
			if err != nil {
				u5PkgOVErr_u5fs = err
				return
			}
			script = abs
		}
		startOne := func() (string, error) {
			cmd := exec.Command("/bin/bash", script, "start", "u5fs")
			cmd.Env = append(os.Environ(), "OV_PORT=19453")
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		out, err := startOne()
		if err != nil {
			cleanCmd := exec.Command("/bin/bash", script, "clean", "u5fs")
			_ = cleanCmd.Run()
			out, err = startOne()
		}
		if err != nil {
			u5PkgOVErr_u5fs = fmt.Errorf("start u5fs: %v (%s)", err, strings.TrimSpace(out))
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
			u5PkgOVErr_u5fs = fmt.Errorf("invalid or refused OV endpoint %q", rawURL)
			return
		}
		u5PkgOVURL_u5fs, u5PkgOVKey_u5fs = rawURL, key
	})
	if u5PkgOVErr_u5fs != nil {
		t.Fatalf("isolated OV container setup failed: %v", u5PkgOVErr_u5fs)
	}
	return u5PkgOVURL_u5fs, u5PkgOVKey_u5fs
}

func TestU5FeishuOwnerInfoRequiresSyncedMirrorInOV(t *testing.T) {
	ovURL, ovKey := u5FeishuOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userMD := "---\nname: George\nfeishu_id: \"ou_u5owner\"\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "USER.md"), []byte(userMD), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, store.DBFile)
	if _, err := schema.Migrate(context.Background(), dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setMem := func(src, base string) {
		b, _ := json.Marshal(map[string]any{"memory": map[string]any{
			"source": src, "openviking": map[string]any{"baseUrl": base, "apiKey": ovKey},
		}})
		if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	setMem("openviking", ovURL)

	if id := readOwnerInfo(home).feishuID; id != "" {
		t.Errorf("feishu ownerInfo read feishu_id %q from unsynced USER.md mirror in OV mode, want empty", id)
	}

	ctx := context.Background()
	st, err := persona.NewArchiveStoreForDB(ctx, db, dataDir, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", userMD, nil); err != nil {
		t.Fatal(err)
	}
	if id := readOwnerInfo(home).feishuID; id != "ou_u5owner" {
		t.Errorf("after OV USER.md sync feishu_id = %q, want ou_u5owner", id)
	}
	setMem("openviking", ovURL+"/changed")
	if id := readOwnerInfo(home).feishuID; id != "" {
		t.Errorf("after OV baseUrl change feishu_id = %q, want fail-closed empty", id)
	}
	setMem("builtin", ovURL)
	if id := readOwnerInfo(home).feishuID; id != "ou_u5owner" {
		t.Errorf("builtin feishu_id = %q, want unchanged ou_u5owner", id)
	}
}
