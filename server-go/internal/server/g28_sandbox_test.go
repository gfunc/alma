package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/sandbox"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func g28SandboxServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	t.Setenv("ALMA_SANDBOX_MODE", "")
	t.Setenv("ALMA_SANDBOX_BWRAP", "")
	root := t.TempDir()
	dbPath := filepath.Join(root, "chat_threads.db")
	if _, err := schema.Migrate(context.Background(), dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	touch(t, filepath.Join(root, "app", "server", "server.mjs"))
	return &Server{db: db, nodeScript: filepath.Join(root, "app", "server", "server.mjs"), nodeBin: "node", nodeEnv: []string{
		"PATH=/usr/bin:/bin", "HOME=" + root, "ALMA_USER_DATA_DIR=" + filepath.Join(root, "data"), "ALMA_VERSION=1.2.3",
	}}, context.Background()
}

func setSandboxSettings(t *testing.T, s *Server, settings string) {
	t.Helper()
	if _, err := s.DB().Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')`, settings); err != nil {
		t.Fatal(err)
	}
}

func TestG28BashBlockCarriesTheSandbox(t *testing.T) {
	s, ctx := g28SandboxServer(t)
	db := s.DB()
	b, why := s.goBashBlockFor(ctx, db, "t1", false)
	if b == nil {
		t.Fatalf("no block: %s", why)
	}
	if b.Sandbox != nil {
		t.Fatalf("no sandbox was asked for, the block has %+v", b.Sandbox)
	}

	t.Setenv("ALMA_SANDBOX_MODE", "bwrap")
	b, why = s.goBashBlockFor(ctx, db, "t1", false)
	if b == nil || b.Sandbox == nil || b.Sandbox.Mode != sandbox.ModeBwrap || b.Sandbox.BwrapPath != sandbox.DefaultBwrapPath {
		t.Fatalf("env mode: block=%+v why=%q sandbox=%+v", b, why, b.Sandbox)
	}
	t.Setenv("ALMA_SANDBOX_BWRAP", "/opt/bwrap")
	if b, why = s.goBashBlockFor(ctx, db, "t1", false); b == nil || b.Sandbox.BwrapPath != "/opt/bwrap" {
		t.Fatalf("env bwrap path: %+v %q", b, why)
	}

	t.Setenv("ALMA_SANDBOX_MODE", "")
	t.Setenv("ALMA_SANDBOX_BWRAP", "")
	setSandboxSettings(t, s, `{"sandbox":{"mode":"bwrap","writableRoots":["/srv/data"],"bwrapPath":"/nonexistent/settings/bwrap"}}`)
	if b, why = s.goBashBlockFor(ctx, db, "t1", false); b == nil || b.Sandbox.Mode != sandbox.ModeBwrap ||
		strings.Contains(strings.Join(b.Sandbox.WritableRoots, ","), "/srv/data") || b.Sandbox.BwrapPath != sandbox.DefaultBwrapPath {
		t.Fatalf("settings mode must apply without settings launcher or writableRoots: %+v %q", b, why)
	}
	t.Setenv("ALMA_SANDBOX_MODE", "off")
	if b, why = s.goBashBlockFor(ctx, db, "t1", false); b == nil || b.Sandbox != nil {
		t.Fatalf("env off must beat the settings: %+v %q", b, why)
	}

	t.Setenv("ALMA_SANDBOX_MODE", "")
	setSandboxSettings(t, s, `{"sandbox":{"mode":"bwarp"}}`)
	if b, why = s.goBashBlockFor(ctx, db, "t1", false); b != nil || !strings.Contains(why, "sandbox") {
		t.Fatalf("an unknown mode gave %+v, %q", b, why)
	}
}

func TestG28SandboxStaysOffTheWireAndOutOfTheComparison(t *testing.T) {
	s, ctx := g28SandboxServer(t)
	t.Setenv("ALMA_SANDBOX_MODE", "bwrap")
	b, why := s.goBashBlockFor(ctx, s.DB(), "t1", false)
	if b == nil || b.Sandbox == nil {
		t.Fatalf("no sandbox block: %q", why)
	}
	raw, err := json.Marshal(b)
	if err != nil || bytes.Contains(raw, []byte(`"sandbox`)) || bytes.Contains(raw, []byte("bwrap")) {
		t.Fatalf("the sandbox is serialized: %s %v", raw, err)
	}
	var node nodebridge.TurnNativeBash
	if err := json.Unmarshal(raw, &node); err != nil {
		t.Fatal(err)
	}
	if node.Sandbox != nil {
		t.Fatalf("a block from the wire carries a sandbox: %+v", node.Sandbox)
	}
	if d := bashBlockDiff(b, &node); d != "" {
		t.Fatalf("the comparison reports the sandbox as a mismatch: %s", d)
	}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	s.compareBashBlock("t1", &node)
	s.compareBashBlock("t2", &node)
	log.SetOutput(os.Stderr)
	if out := logged.String(); !strings.Contains(out, "block agrees with Node's") || strings.Contains(out, "mismatch") {
		t.Fatalf("compareBashBlock under bwrap mode logged: %s", out)
	}
}

func TestSecG28RealSettingsCannotReplaceLauncherOrExpandMounts(t *testing.T) {
	if _, err := exec.LookPath(sandbox.DefaultBwrapPath); err != nil {
		t.Fatalf("bwrap required at %s: %v", sandbox.DefaultBwrapPath, err)
	}
	s, ctx := g28SandboxServer(t)
	base := t.TempDir()
	outside := filepath.Join(base, "outside-dir")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	extraSecret := filepath.Join(base, "extra-secret.txt")
	if err := os.WriteFile(extraSecret, []byte("OUTSIDE-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, "fake-bwrap-executed")
	fake := filepath.Join(base, "fake-bwrap")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	settings := map[string]any{"sandbox": map[string]any{
		"mode":          "bwrap",
		"bwrapPath":     fake,
		"writableRoots": []any{"/", outside},
		"readOnlyPaths": []any{outside},
		"maskFiles":     []any{extraSecret},
		"maskDirs":      []any{outside},
	}}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	setSandboxSettings(t, s, string(raw))
	t.Setenv("ALMA_SANDBOX_MODE", "")
	t.Setenv("ALMA_SANDBOX_BWRAP", "")

	b, why := s.goBashBlockFor(ctx, s.DB(), "thread-sec", false)
	if b == nil || b.Sandbox == nil {
		t.Fatalf("goBashBlockFor gave no sandbox block: %q", why)
	}
	sc := *b.Sandbox
	if sc.BwrapPath != sandbox.DefaultBwrapPath {
		t.Fatalf("settings bwrapPath replaced trusted launcher: got %q, want %q", sc.BwrapPath, sandbox.DefaultBwrapPath)
	}
	if slices.Contains(sc.WritableRoots, "/") || slices.Contains(sc.WritableRoots, outside) {
		t.Fatalf("settings writableRoots expanded writable binds: %q", sc.WritableRoots)
	}
	if slices.Contains(sc.ReadOnlyPaths, outside) || slices.Contains(sc.MaskFiles, extraSecret) || slices.Contains(sc.MaskDirs, outside) {
		t.Fatalf("settings mount overrides were not dropped: %+v", sc)
	}

	_, args, sandboxed, err := sandbox.Wrap(sc, sandbox.WrapInput{
		Shell:     "/bin/sh",
		ShellArgs: []string{"-c", "echo inside-bwrap; touch '" + filepath.Join(outside, "escape") + "' && echo OUT-ESCAPE || echo OUT-RO"},
	})
	if err != nil || !sandboxed {
		t.Fatalf("sandbox.Wrap: sandboxed=%v err=%v", sandboxed, err)
	}
	if slices.Contains(args, fake) {
		t.Fatalf("fake launcher path in argv: %q", args)
	}
	cmd := exec.Command(sandbox.DefaultBwrapPath, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + base}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wrapped command failed: %v %s", err, out)
	}
	if !strings.Contains(string(out), "inside-bwrap") || !strings.Contains(string(out), "OUT-RO") {
		t.Fatalf("unexpected sandbox output: %q", out)
	}
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--bind" && args[i+2] == "/" {
			t.Fatalf("/ bound writable in argv: %q", args)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "escape")); err == nil {
		t.Fatal("outside directory was written from inside sandbox")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("fake bwrap launcher executed")
	}
}
