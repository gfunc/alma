package personal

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

var u5PkgOVOnce_u5ps sync.Once
var u5PkgOVURL_u5ps, u5PkgOVKey_u5ps string
var u5PkgOVErr_u5ps error

func u5PkgOVInst_u5ps() string {
	return "u5ps" + fmt.Sprintf("%05d", os.Getpid()%100000)
}

func u5ValidOVInstName_u5ps(name string) bool {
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

func u5PkgOVScript_u5ps() string {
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

func u5CleanPkgOV_u5ps() {
	inst := u5PkgOVInst_u5ps()
	script := u5PkgOVScript_u5ps()
	if !u5ValidOVInstName_u5ps(inst) || script == "" {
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
	u5CleanPkgOV_u5ps()
	os.Exit(code)
}

func u5PersonalOVEnv(t *testing.T) (string, string) {
	t.Helper()
	u5PkgOVOnce_u5ps.Do(func() {
		script := u5PkgOVScript_u5ps()
		inst := u5PkgOVInst_u5ps()
		if !u5ValidOVInstName_u5ps(inst) {
			u5PkgOVErr_u5ps = fmt.Errorf("invalid OV instance name %q", inst)
			return
		}
		if _, err := os.Stat(script); err != nil {
			u5PkgOVErr_u5ps = fmt.Errorf("ov test script missing %s: %w", script, err)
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
			u5PkgOVErr_u5ps = fmt.Errorf("start %s: %v (%s)", inst, err, strings.TrimSpace(out))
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
			u5PkgOVErr_u5ps = fmt.Errorf("invalid or refused OV endpoint %q", rawURL)
			return
		}
		u5PkgOVURL_u5ps, u5PkgOVKey_u5ps = rawURL, key
	})
	if u5PkgOVErr_u5ps != nil {
		t.Fatalf("isolated OV container setup failed: %v", u5PkgOVErr_u5ps)
	}
	return u5PkgOVURL_u5ps, u5PkgOVKey_u5ps
}

func TestU5PersonalUserProfileOVOwnerGateAndSignature(t *testing.T) {
	var profileFn func() string = UserProfile
	if profileFn == nil {
		t.Fatal("UserProfile must remain a non-nil func() string")
	}
	ovURL, ovKey := u5PersonalOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userMD := "---\nname: George\n---\nU5 owner profile body\n"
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
	setMem := func(src string) {
		b, _ := json.Marshal(map[string]any{"memory": map[string]any{
			"source": src, "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey},
		}})
		if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	setMem("openviking")
	if got := profileFn(); got != userMD {
		t.Errorf("personal UserProfile prompt context = %q, want local mirror text %q regardless of owner sidecar", got, userMD)
	}
	if persona.OwnerMirrorAllowed(db, filepath.Join(cfgDir, "USER.md"), dataDir) {
		t.Error("OwnerMirrorAllowed permission gate trusted unsynced mirror in OV mode, want false")
	}
	ctx := context.Background()
	st, err := persona.NewArchiveStoreForDB(ctx, db, dataDir, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", userMD, nil); err != nil {
		t.Fatal(err)
	}
	if got := profileFn(); !strings.Contains(got, "U5 owner profile body") {
		t.Errorf("personal UserProfile after OV sync = %q, want synced USER.md content", got)
	}
	if !persona.OwnerMirrorAllowed(db, filepath.Join(cfgDir, "USER.md"), dataDir) {
		t.Error("OwnerMirrorAllowed permission gate rejected OV-confirmed mirror, want true")
	}
	setMem("builtin")
	if got := profileFn(); !strings.Contains(got, "U5 owner profile body") {
		t.Errorf("builtin UserProfile = %q, want unchanged local USER.md", got)
	}
}
