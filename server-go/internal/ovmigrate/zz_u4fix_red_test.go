package ovmigrate_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
)

func u4fixMigrateClient(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	c, rawURL, key, paths := ovmTestClient(t)
	return c, rawURL, key, paths
}

func TestU4FixOVMigrateCorruptProgressAborts(t *testing.T) {
	c, rawURL, key, paths := u4fixMigrateClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	localDir := filepath.Join(home, ".config", "alma", "bots", "corruptprog")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	if err := os.WriteFile(filepath.Join(localDir, "MEMORY.md"), []byte("must not upload on corrupt progress\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: "corruptprog"}
	opts := ovmigrate.Options{
		Store: c, Paths: paths, Scope: scope, LocalDir: localDir, DataDir: dataDir,
		BaseURL: rawURL, APIKey: key,
	}
	scopeRoot := strings.TrimSuffix(mustArchiveURI(t, paths, scope, "MEMORY.md"), "/MEMORY.md")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), scopeRoot, true) })

	progPath := ovmigrate.ProgressPath(opts)
	if err := os.MkdirAll(filepath.Dir(progPath), 0o755); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte("{corrupt-progress-json")
	if err := os.WriteFile(progPath, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ovmigrate.Migrate(context.Background(), opts)
	if err == nil {
		t.Errorf("Migrate with corrupt .progress.json must return error, got success res=%+v", res)
	}
	if res.Done {
		t.Error("Migrate with corrupt .progress.json reported Done=true")
	}
	back, rerr := os.ReadFile(progPath)
	if rerr != nil || !bytes.Equal(back, corrupt) {
		t.Errorf("corrupt .progress.json must not be overwritten: got=%q err=%v", back, rerr)
	}
	if _, serr := os.Stat(ovmigrate.DonePath(opts)); !os.IsNotExist(serr) {
		t.Errorf(".done must not exist after corrupt progress abort: %v", serr)
	}
	_ = ovmigrate.Status(opts)
}

func TestU4FixOVMigrateProgressDeletedDestinationReconcile(t *testing.T) {
	realC, rawURL, key, paths := u4fixMigrateClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	botID := "u4recon" + time.Now().Format("150405")
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	localDir := filepath.Join(home, ".config", "alma", "bots", botID)
	if err := os.MkdirAll(filepath.Join(localDir, "people"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)

	memContent := "reconcile MEMORY content " + botID + "\n"
	if err := os.WriteFile(filepath.Join(localDir, "MEMORY.md"), []byte(memContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "people", "zfail.md"), []byte("fail last person\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	scopeRoot := strings.TrimSuffix(mustArchiveURI(t, paths, scope, "MEMORY.md"), "/MEMORY.md")
	t.Cleanup(func() { _ = realC.DeleteFile(context.Background(), scopeRoot, true) })

	var failLast atomic.Bool
	failLast.Store(true)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if failLast.Load() && r.Method == http.MethodPost &&
			(strings.HasSuffix(r.URL.Path, "/api/v1/content/write") || strings.HasSuffix(r.URL.Path, "/api/v1/content/batch-write")) &&
			bytes.Contains(raw, []byte("people/zfail.md")) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"status":"error","error":{"code":"INJECTED_LAST_FILE_FAIL"}}`)
			return
		}
		up := &http.Client{Timeout: 30 * time.Second}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(rawURL, "/")+r.URL.RequestURI(), bytes.NewReader(raw))
		for k, vs := range r.Header {
			if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
				continue
			}
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		resp, err := up.Do(req)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
	}))
	t.Cleanup(proxy.Close)

	pc, err := openviking.New(openviking.Config{BaseURL: proxy.URL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	opts := ovmigrate.Options{
		Store: pc, Paths: paths, Scope: scope, LocalDir: localDir, DataDir: dataDir,
		ScopeKey: "u4recon-" + botID, BaseURL: proxy.URL, APIKey: key,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	res1, err1 := ovmigrate.Migrate(ctx, opts)
	if err1 == nil || res1.Done {
		t.Fatalf("run 1 with last-file failure must fail without Done: err=%v res=%+v", err1, res1)
	}
	memURI := mustArchiveURI(t, paths, scope, "MEMORY.md")
	fc1, found1, rerr := realC.ReadFile(ctx, memURI)
	if rerr != nil || !found1 || fc1.Content != memContent {
		t.Fatalf("MEMORY.md should have been uploaded before last-file failure: found=%v content=%q err=%v", found1, fc1.Content, rerr)
	}
	if err := realC.DeleteFile(ctx, memURI, false); err != nil {
		t.Fatal(err)
	}

	failLast.Store(false)
	opts2 := opts
	opts2.Store = realC
	res2, err2 := ovmigrate.Migrate(ctx, opts2)
	if err2 != nil || !res2.Done {
		t.Fatalf("run 2 after clearing fault must succeed: err=%v res=%+v", err2, res2)
	}
	fc2, found2, rerr2 := realC.ReadFile(ctx, memURI)
	if rerr2 != nil || !found2 || fc2.Content != memContent {
		t.Fatalf("progress resume skipped item deleted from OV destination: MEMORY.md missing after run 2 (found=%v content=%q err=%v)", found2, fc2.Content, rerr2)
	}
}

func TestU4FixOVMigrateBackupMoveFailureRollsBack(t *testing.T) {
	c, rawURL, key, paths := u4fixMigrateClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	botID := "u4rbmig" + time.Now().Format("150405")
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	localDir := filepath.Join(home, ".config", "alma", "bots", botID)
	memDir := filepath.Join(localDir, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)

	files := map[string]string{
		"MEMORY.md":            "ROLLBACK_ORIGINAL_MEMORY_MD\n",
		"memory/2027-06-01.md": "ROLLBACK_ORIGINAL_DAILY_NOTE\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(localDir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scopeRoot := strings.TrimSuffix(mustArchiveURI(t, paths, scope, "MEMORY.md"), "/MEMORY.md")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), scopeRoot, true) })
	t.Cleanup(func() { _ = os.Chmod(memDir, 0o755) })

	if err := os.Chmod(memDir, 0o555); err != nil {
		t.Fatal(err)
	}
	opts := ovmigrate.Options{
		Store: c, Paths: paths, Scope: scope, LocalDir: localDir, DataDir: dataDir,
		ScopeKey: "u4rb-" + botID, BaseURL: rawURL, APIKey: key,
		Now: func() time.Time { return time.Date(2027, 6, 2, 3, 4, 5, 0, time.UTC) },
	}
	res, err := ovmigrate.Migrate(context.Background(), opts)
	if err == nil {
		t.Fatalf("migration with second backup move failing must return error, got success res=%+v", res)
	}
	if res.Done {
		t.Fatal("failed migration must not report Done=true")
	}
	for rel, want := range files {
		b, rerr := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(rel)))
		if rerr != nil || string(b) != want {
			t.Errorf("rolled-back local original %s missing or bytes differ after move failure: got=%q err=%v want=%q", rel, string(b), rerr, want)
		}
	}
	if _, serr := os.Stat(ovmigrate.DonePath(opts)); !os.IsNotExist(serr) {
		t.Errorf(".done must be absent after move failure and rollback: %v", serr)
	}
	st := ovmigrate.Status(opts)
	if st.Done {
		t.Error("Status(opts).Done must be false after move failure")
	}

	if err := os.Chmod(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	optsRerun := opts
	optsRerun.Now = func() time.Time { return time.Date(2027, 6, 2, 3, 5, 0, 0, time.UTC) }
	res2, err2 := ovmigrate.Migrate(context.Background(), optsRerun)
	if err2 != nil || !res2.Done {
		t.Errorf("rerun without fault must complete cleanly: err=%v res=%+v", err2, res2)
	}
	for rel, want := range files {
		if _, err := os.Stat(filepath.Join(localDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("after clean rerun %s should be moved to backup: err=%v", rel, err)
		}
		if b, err := os.ReadFile(filepath.Join(res2.BackupDir, filepath.FromSlash(rel))); err != nil || string(b) != want {
			t.Errorf("rerun backup bytes mismatch %s: %q err=%v", rel, b, err)
		}
	}
	if _, err := os.Stat(ovmigrate.DonePath(opts)); err != nil {
		t.Errorf(".done missing after clean rerun: %v", err)
	}
}

func TestU4FixOVExportSymlinkParentRefusedAndTargetSymlinkSafe(t *testing.T) {
	c, rawURL, _, paths := u4fixMigrateClient(t)
	ctx := context.Background()
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: "u4expsym" + time.Now().Format("150405")}
	uris := map[string]string{}
	for rel, content := range map[string]string{
		"MEMORY.md":       "export symlink memory content\n",
		"people/carol.md": "export symlink carol content\n",
	} {
		u := mustArchiveURI(t, paths, scope, rel)
		uris[rel] = u
		if _, err := c.WriteFile(ctx, u, content, "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	rootURI := strings.TrimSuffix(uris["MEMORY.md"], "/MEMORY.md")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), rootURI, true) })

	t.Run("symlink people parent outside export dir refuses and writes nothing outside", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "export-root")
		outside := t.TempDir()
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(outDir, "people")); err != nil {
			t.Fatal(err)
		}
		_, err := ovmigrate.Export(ctx, ovmigrate.ExportOptions{
			Store: c, Paths: paths, Scope: scope, Dir: outDir, BaseURL: rawURL,
		})
		if err == nil {
			t.Fatal("Export with symlink people parent must return error")
		}
		if _, serr := os.Stat(filepath.Join(outside, "carol.md")); !os.IsNotExist(serr) {
			t.Fatalf("Export wrote through symlinked parent outside export dir: %v", serr)
		}
	})

	t.Run("pre-existing symlink target file never written through", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "export-target-symlink")
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		victim := filepath.Join(t.TempDir(), "victim.txt")
		if err := os.WriteFile(victim, []byte("DO_NOT_TOUCH_VICTIM"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(outDir, "MEMORY.md")); err != nil {
			t.Fatal(err)
		}
		_, err := ovmigrate.Export(ctx, ovmigrate.ExportOptions{
			Store: c, Paths: paths, Scope: scope, Dir: outDir, BaseURL: rawURL,
		})
		vb, _ := os.ReadFile(victim)
		if string(vb) != "DO_NOT_TOUCH_VICTIM" {
			t.Fatalf("Export wrote through pre-existing symlink target and corrupted outside file: %q", vb)
		}
		if err != nil {
			return
		}
		st, lerr := os.Lstat(filepath.Join(outDir, "MEMORY.md"))
		if lerr != nil || st.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("after replacing symlink target path must be a regular file not symlink: lerr=%v", lerr)
		}
		got, _ := os.ReadFile(filepath.Join(outDir, "MEMORY.md"))
		if string(got) != "export symlink memory content\n" {
			t.Fatalf("exported MEMORY.md content mismatch: %q", got)
		}
	})
}

func mustArchiveURI(t *testing.T, p memscope.Paths, s memscope.Scope, rel string) string {
	t.Helper()
	u, err := p.ArchiveFileURI(s, rel)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
