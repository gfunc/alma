package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/sandbox"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

// g28SandboxServer is a Server whose Bash block Go can build: a database,
// Node's environment and a data dir, all in a temp dir.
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

// The Bash block carries the effective sandbox: none when none is asked
// for, the resolved one when the environment or the settings turn it on, and
// no block at all when the mode cannot be read.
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
	setSandboxSettings(t, s, `{"sandbox":{"mode":"bwrap","writableRoots":["/srv/data"]}}`)
	if b, why = s.goBashBlockFor(ctx, db, "t1", false); b == nil || b.Sandbox.Mode != sandbox.ModeBwrap || !strings.Contains(strings.Join(b.Sandbox.WritableRoots, ","), "/srv/data") {
		t.Fatalf("settings mode: %+v %q", b, why)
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

// The sandbox config is the Go server's alone: it stays off the wire to and
// from Node, and the shadow comparison of Node's block with Go's does not
// report it.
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
