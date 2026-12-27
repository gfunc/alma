package server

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

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
	"github.com/yetone/alma/server-go/internal/persona"
)

var u5PkgOVOnce_u5mig sync.Once
var u5PkgOVURL_u5mig, u5PkgOVKey_u5mig string
var u5PkgOVErr_u5mig error

func u5PkgOVInst_u5mig() string {
	return "u5mig" + fmt.Sprintf("%05d", os.Getpid()%100000)
}

func u5ValidOVInstName_u5mig(name string) bool {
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

func u5PkgOVScript_u5mig() string {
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

func u5CleanPkgOV_u5mig() {
	inst := u5PkgOVInst_u5mig()
	script := u5PkgOVScript_u5mig()
	if !u5ValidOVInstName_u5mig(inst) || script == "" {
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
	u5CleanPkgOV_u5mig()
	os.Exit(code)
}

func u5MigrationOVEnv(t *testing.T) (string, string) {
	t.Helper()
	u5PkgOVOnce_u5mig.Do(func() {
		script := u5PkgOVScript_u5mig()
		inst := u5PkgOVInst_u5mig()
		if !u5ValidOVInstName_u5mig(inst) {
			u5PkgOVErr_u5mig = fmt.Errorf("invalid OV instance name %q", inst)
			return
		}
		if _, err := os.Stat(script); err != nil {
			u5PkgOVErr_u5mig = fmt.Errorf("ov test script missing %s: %w", script, err)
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
			u5PkgOVErr_u5mig = fmt.Errorf("start %s: %v (%s)", inst, err, strings.TrimSpace(out))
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
			u5PkgOVErr_u5mig = fmt.Errorf("invalid or refused OV endpoint %q", rawURL)
			return
		}
		u5PkgOVURL_u5mig, u5PkgOVKey_u5mig = rawURL, key
	})
	if u5PkgOVErr_u5mig != nil {
		t.Fatalf("isolated OV container setup failed: %v", u5PkgOVErr_u5mig)
	}
	return u5PkgOVURL_u5mig, u5PkgOVKey_u5mig
}

func TestU5FirstSwitchToOpenVikingAutoMigratesAsyncAndIdempotently(t *testing.T) {
	ovURL, ovKey := u5MigrationOVEnv(t)
	initialMem := map[string]any{
		"enabled": true, "autoRetrieve": true, "autoSummarize": false,
		"source": "builtin",
		"openviking": map[string]any{
			"baseUrl": ovURL, "apiKey": ovKey,
		},
	}
	root := map[string]any{
		"memory": initialMem,
	}
	rootBytes, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}

	s, base, client := u5NewTCPWecomServer(t, "", string(rootBytes), "")
	cfgDir := filepath.Join(os.Getenv("HOME"), ".config", "alma")
	if err := os.MkdirAll(filepath.Join(cfgDir, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	memoryMD := "# U5 Migrated Memory\n\nalpha-u5-migrate-unique-fact\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "MEMORY.md"), []byte(memoryMD), 0o644); err != nil {
		t.Fatal(err)
	}
	dailyMD := "daily note u5 migrate line\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "memory", "2026-12-26.md"), []byte(dailyMD), 0o644); err != nil {
		t.Fatal(err)
	}
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := s.DB().Exec(`INSERT INTO memories (id, content, metadata, created_at, updated_at) VALUES ('u5-mig-sqlite-1', 'U5 sqlite migrated fact quokka', '{"source":"chat"}', ?, ?)`, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	noKeyMem := map[string]any{
		"enabled": true, "autoRetrieve": true, "autoSummarize": false,
		"source":     "openviking",
		"openviking": map[string]any{"baseUrl": ovURL, "apiKey": ""},
	}
	bodyNoKey, _ := json.Marshal(map[string]any{"memory": noKeyMem})
	beforeSpawns := s.firstSwitchSpawned.Load()
	code, body, _ := u5HTTP(client, "PUT", base+"/api/settings", string(bodyNoKey))
	if code != 200 {
		t.Fatalf("PUT missing-key memory settings = %d %s", code, body)
	}
	curNoKey, _ := jsonx.Parse(bodyNoKey)
	s.maybeTriggerFirstSwitchOVMigration(curNoKey.(*jsonx.Object))
	_, stBody, _ := u5HTTP(client, "GET", base+"/api/memories/ov-migrate/status", "")
	if strings.Contains(stBody, `"done":true`) || strings.Contains(stBody, `"running":true`) {
		t.Fatalf("missing apiKey must not run migration, got status %s", stBody)
	}
	if got := s.firstSwitchSpawned.Load(); got != beforeSpawns {
		t.Fatalf("missing apiKey spawned %d migration workers, want 0", got-beforeSpawns)
	}

	okMem := map[string]any{
		"enabled": true, "autoRetrieve": true, "autoSummarize": false,
		"source":     "openviking",
		"openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey},
	}
	okBody, _ := json.Marshal(map[string]any{"memory": okMem})
	code, body, dur := u5HTTP(client, "PUT", base+"/api/settings", string(okBody))
	if code != 200 {
		t.Fatalf("PUT openviking switch = %d %s", code, body)
	}
	if dur >= 2*time.Second {
		t.Fatalf("settings PUT blocked %v on migration, want async (<2s)", dur)
	}

	pollStart := time.Now()
	var lastStatus string
	done := false
	for time.Since(pollStart) < 30*time.Second {
		c, b, _ := u5HTTP(client, "GET", base+"/api/memories/ov-migrate/status", "")
		lastStatus = b
		var m map[string]any
		if json.Unmarshal([]byte(b), &m) == nil && c == 200 && m["done"] == true {
			done = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !done {
		t.Fatalf("GET /api/memories/ov-migrate/status did not reach done:true within 30s; last status=%s", lastStatus)
	}
	migDur := time.Since(pollStart).Round(time.Millisecond)
	t.Logf("PUT settings returned in %v; migration reached done:true in %v (status %s)", dur.Round(time.Millisecond), migDur, lastStatus)

	ctx := context.Background()
	ovClient, paths, _, err := persona.ResolveOVClient(ctx, s.DB())
	if err != nil {
		t.Fatal(err)
	}
	uri, err := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "MEMORY.md")
	if err != nil {
		t.Fatal(err)
	}
	fc, found, err := ovClient.ReadFile(ctx, uri)
	if err != nil || !found {
		t.Fatalf("migrated MEMORY.md not found in OV container: found=%v err=%v uri=%s", found, err, uri)
	}
	if !strings.Contains(fc.Content, "alpha-u5-migrate-unique-fact") {
		t.Errorf("OV MEMORY.md content mismatch: %q", fc.Content)
	}
	v1, content1 := fc.TimestampVersion, fc.Content

	builtinMem := map[string]any{"enabled": true, "source": "builtin", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}}
	bb, _ := json.Marshal(map[string]any{"memory": builtinMem})
	if c, b, _ := u5HTTP(client, "PUT", base+"/api/settings", string(bb)); c != 200 {
		t.Fatalf("PUT switch back builtin = %d %s", c, b)
	}
	if c, b, d := u5HTTP(client, "PUT", base+"/api/settings", string(okBody)); c != 200 || d >= 2*time.Second {
		t.Fatalf("second switch PUT = %d dur=%v body=%s", c, d, b)
	}
	_, _, _ = u5HTTP(client, "PUT", base+"/api/settings", string(okBody))
	secondRes, secondErr := ovmigrate.Migrate(ctx, ovmigrate.Options{
		Store: ovClient, Paths: paths, Scope: memscope.Scope{Kind: memscope.ScopeDefault},
		LocalDir: filepath.Join(os.Getenv("HOME"), ".config", "alma"),
		DataDir:  persona.ResolveDataDir(), DestinationKey: persona.ConfigHashForDB(s.DB()),
		BaseURL: ovURL, APIKey: ovKey, DB: s.DB(),
	})
	if secondErr != nil || !secondRes.Skipped || secondRes.UploadedFiles != 0 {
		t.Fatalf("direct repeat Migrate = skipped=%v uploaded=%d err=%v, want skipped idempotent 0 uploads", secondRes.Skipped, secondRes.UploadedFiles, secondErr)
	}

	fc2, found2, err := ovClient.ReadFile(ctx, uri)
	if err != nil || !found2 {
		t.Fatalf("second switch lost OV MEMORY.md: %v", err)
	}
	if fc2.TimestampVersion != v1 || fc2.Content != content1 {
		t.Errorf("second switch overwrote/duplicated OV file: version %d -> %d contentEqual=%v, want unchanged", v1, fc2.TimestampVersion, fc2.Content == content1)
	}
	_, stBody2, _ := u5HTTP(client, "GET", base+"/api/memories/ov-migrate/status", "")
	if !strings.Contains(stBody2, `"done":true`) || strings.Contains(stBody2, `"running":true`) {
		t.Errorf("final migration status = %s, want done:true running:false", stBody2)
	}
}
