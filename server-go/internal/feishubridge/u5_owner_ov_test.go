package feishubridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

var u5PkgOVOnce_u5fs sync.Once
var u5PkgOVURL_u5fs, u5PkgOVKey_u5fs string
var u5PkgOVErr_u5fs error

func u5PkgOVInst_u5fs() string {
	return "u5fs" + fmt.Sprintf("%05d", os.Getpid()%100000)
}

func u5ValidOVInstName_u5fs(name string) bool {
	if len(name) < 1 || len(name) > 40 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func u5PkgOVScript_u5fs() string {
	if s := strings.TrimSpace(os.Getenv("ALMA_OV_TEST_SCRIPT")); s != "" && filepath.IsAbs(s) {
		return s
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		abs, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", "..", "..", "scripts", "ov-test-docker.sh"))
		if err == nil {
			return abs
		}
	}
	abs, _ := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "ov-test-docker.sh"))
	return abs
}

func u5CleanPkgOV_u5fs() {
	inst := u5PkgOVInst_u5fs()
	script := u5PkgOVScript_u5fs()
	if !u5ValidOVInstName_u5fs(inst) || script == "" {
		return
	}
	if _, err := os.Stat(script); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", script, "clean", inst)
	_ = cmd.Run()
}

func TestMain(m *testing.M) {
	code := m.Run()
	u5CleanPkgOV_u5fs()
	os.Exit(code)
}

func u5FeishuOVEnv(t *testing.T) (string, string) {
	t.Helper()
	u5PkgOVOnce_u5fs.Do(func() {
		script := u5PkgOVScript_u5fs()
		inst := u5PkgOVInst_u5fs()
		if !u5ValidOVInstName_u5fs(inst) {
			u5PkgOVErr_u5fs = fmt.Errorf("invalid OV instance name %q", inst)
			return
		}
		if _, err := os.Stat(script); err != nil {
			u5PkgOVErr_u5fs = fmt.Errorf("ov test script missing %s: %w", script, err)
			return
		}
		startOne := func() (string, error) {
			cmd := exec.Command("/bin/bash", script, "start", inst)
			cmd.Env = os.Environ()
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		out, err := startOne()
		if err != nil {
			_ = exec.Command("/bin/bash", script, "clean", inst).Run()
			out, err = startOne()
		}
		if err != nil {
			u5PkgOVErr_u5fs = fmt.Errorf("start %s: %v (%s)", inst, err, strings.TrimSpace(out))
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
