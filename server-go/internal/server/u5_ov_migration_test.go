package server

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
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
)

var u5PkgOVOnce_u5mig sync.Once
var u5PkgOVURL_u5mig, u5PkgOVKey_u5mig string
var u5PkgOVErr_u5mig error

func u5MigrationOVEnv(t *testing.T) (string, string) {
	t.Helper()
	u5PkgOVOnce_u5mig.Do(func() {
		script := os.Getenv("ALMA_OV_TEST_SCRIPT")
		if script == "" {
			abs, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "ov-test-docker.sh"))
			if err != nil {
				u5PkgOVErr_u5mig = err
				return
			}
			script = abs
		}
		startOne := func() (string, error) {
			cmd := exec.Command("/bin/bash", script, "start", "u5mig")
			cmd.Env = append(os.Environ(), "OV_PORT=19455")
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		out, err := startOne()
		if err != nil {
			cleanCmd := exec.Command("/bin/bash", script, "clean", "u5mig")
			_ = cleanCmd.Run()
			out, err = startOne()
		}
		if err != nil {
			u5PkgOVErr_u5mig = fmt.Errorf("start u5mig: %v (%s)", err, strings.TrimSpace(out))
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
	// Seed home ~/.config/alma files BEFORE server starts. Build server manually via helper by
	// pre-seeding settings, then place files in the home dir u5NewTCPWecomServer uses:
	// u5NewTCPWecomServer creates its own home via t.Setenv, so we seed files after it returns but before PUT.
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

	// Case A: switching to openviking with apiKey missing must NOT start migration.
	noKeyMem := map[string]any{
		"enabled": true, "autoRetrieve": true, "autoSummarize": false,
		"source":     "openviking",
		"openviking": map[string]any{"baseUrl": ovURL, "apiKey": ""},
	}
	bodyNoKey, _ := json.Marshal(map[string]any{"memory": noKeyMem})
	code, body, _ := u5HTTP(client, "PUT", base+"/api/settings", string(bodyNoKey))
	if code != 200 {
		t.Fatalf("PUT missing-key memory settings = %d %s", code, body)
	}
	time.Sleep(500 * time.Millisecond)
	_, stBody, _ := u5HTTP(client, "GET", base+"/api/memories/ov-migrate/status", "")
	if strings.Contains(stBody, `"done":true`) || strings.Contains(stBody, `"running":true`) {
		t.Fatalf("missing apiKey must not run migration, got status %s", stBody)
	}

	// Case B: real switch/late-key fill into openviking with baseUrl+apiKey -> async migration, PUT fast.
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

	// Independent OV verification via openviking.Client ReadFile.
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

	// Switch back to builtin then again to openviking; also repeat PUT while already openviking.
	builtinMem := map[string]any{"enabled": true, "source": "builtin", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}}
	bb, _ := json.Marshal(map[string]any{"memory": builtinMem})
	if c, b, _ := u5HTTP(client, "PUT", base+"/api/settings", string(bb)); c != 200 {
		t.Fatalf("PUT switch back builtin = %d %s", c, b)
	}
	if c, b, d := u5HTTP(client, "PUT", base+"/api/settings", string(okBody)); c != 200 || d >= 2*time.Second {
		t.Fatalf("second switch PUT = %d dur=%v body=%s", c, d, b)
	}
	// Repeated save while already openviking (idempotent no-op).
	_, _, _ = u5HTTP(client, "PUT", base+"/api/settings", string(okBody))
	time.Sleep(1200 * time.Millisecond)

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
