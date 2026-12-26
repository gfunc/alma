//go:build !windows

package turns

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/sandbox"
)

func secBashRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "u2-turns-sec-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func secRequireBwrapTurns(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("bwrap is Linux-only")
	}
	if _, err := exec.LookPath(sandbox.DefaultBwrapPath); err != nil {
		t.Fatalf("bwrap required at %s: %v", sandbox.DefaultBwrapPath, err)
	}
	if out, err := exec.Command(sandbox.DefaultBwrapPath, "--ro-bind", "/", "/", "--", "/bin/true").CombinedOutput(); err != nil {
		t.Fatalf("bwrap cannot start: %v %s", err, out)
	}
}

func TestSecNativeBashScrubsOuterAndInnerEnv(t *testing.T) {
	secRequireBwrapTurns(t)
	base := secBashRoot(t)
	tr, b, root := newBashTestTurn(t)
	cfg := tr.p.NativeTools.Bash
	cfg.Sandbox = &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: sandbox.DefaultBwrapPath}
	bashEnvMarker := filepath.Join(root, "bash-env-sourced")
	bashEnvScript := filepath.Join(base, "bash-env.sh")
	if err := os.WriteFile(bashEnvScript, []byte("touch '"+bashEnvMarker+"'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Env["LD_PRELOAD"] = "/nonexistent-u2turns.so"
	cfg.Env["BASH_ENV"] = bashEnvScript
	cfg.Env["U2_INNER_MARK"] = "turns-keep-42"

	v, err := tr.nativeBash(tr.ctx, b, cfg, root, bashIn("command", `printf 'MARK=%s\n' "$U2_INNER_MARK"; env`, "description", "d"), "call_env_sec", nil)
	if err != nil {
		t.Fatalf("nativeBash: %v", err)
	}
	o := v.(*jsjson.Object)
	stdout, stderr := o.GetString("stdout"), o.GetString("stderr")
	if code, _ := o.Get("exitCode"); code != float64(0) {
		t.Fatalf("exitCode=%v stderr=%q", code, stderr)
	}
	if strings.Contains(stderr, "cannot be preloaded") || strings.Contains(stderr, "LD_PRELOAD") {
		t.Fatalf("outer bwrap loader saw LD_PRELOAD: stderr=%q", stderr)
	}
	if strings.Contains(stdout, "LD_PRELOAD=") || strings.Contains(stdout, "BASH_ENV=") {
		t.Fatalf("dangerous env reached inner shell: %q", stdout)
	}
	if !strings.Contains(stdout, "MARK=turns-keep-42") {
		t.Fatalf("intended inner marker missing: %q", stdout)
	}
	if exists(bashEnvMarker) {
		t.Fatal("BASH_ENV executed inside inner shell")
	}
	if gateAsks(b) != 0 {
		t.Fatalf("sandboxed command asked gate %d times", gateAsks(b))
	}
}

func TestSecNativeBashExtraRootsFromWorkspaceDBFiltered(t *testing.T) {
	secRequireBwrapTurns(t)
	base := secBashRoot(t)
	fakeHome := filepath.Join(base, "home")
	for _, d := range []string{filepath.Join(fakeHome, ".config"), filepath.Join(fakeHome, ".qwenpaw"), filepath.Join(base, "extra-ok")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", fakeHome)

	db, err := sql.Open("sqlite3", filepath.Join(base, "workspaces.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE workspaces (path TEXT, additional_paths TEXT, is_worktree INTEGER, parent_workspace_id TEXT)`); err != nil {
		t.Fatal(err)
	}

	tr, b, root := newBashTestTurn(t)
	cfg := tr.p.NativeTools.Bash
	cfg.Sandbox = &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: sandbox.DefaultBwrapPath}
	cfg.Env["HOME"] = fakeHome
	allowedExtra := filepath.Join(base, "extra-ok")
	linkHome := filepath.Join(base, "link-home")
	if err := os.Symlink(fakeHome, linkHome); err != nil {
		t.Fatal(err)
	}
	additional := `["` + allowedExtra + `","` + fakeHome + `","/","` + filepath.Join(fakeHome, ".qwenpaw") + `","` + linkHome + `"]`
	if _, err := db.Exec(`INSERT INTO workspaces (path, additional_paths, is_worktree, parent_workspace_id) VALUES (?, ?, 0, '')`, root, additional); err != nil {
		t.Fatal(err)
	}
	tr.r.DB = func() *sql.DB { return db }

	cmd := "echo extra > '" + filepath.Join(allowedExtra, "w.txt") + "' && echo EXTRA-OK; " +
		"touch '" + filepath.Join(fakeHome, "home-escape.txt") + "' && echo HOME-ESCAPED || echo HOME-BLOCKED; " +
		"touch '" + filepath.Join(linkHome, "link-escape.txt") + "' && echo LINK-ESCAPED || echo LINK-BLOCKED; " +
		"touch '" + filepath.Join(fakeHome, ".config", "cfg-escape.txt") + "' && echo CFG-ESCAPED || echo CFG-BLOCKED"
	v, err := tr.nativeBash(tr.ctx, b, cfg, root, bashIn("command", cmd, "description", "d"), "call_extra_sec", nil)
	if err != nil {
		t.Fatalf("nativeBash: %v", err)
	}
	o := v.(*jsjson.Object)
	stdout := o.GetString("stdout")
	if !strings.Contains(stdout, "EXTRA-OK") || !strings.Contains(stdout, "HOME-BLOCKED") || !strings.Contains(stdout, "LINK-BLOCKED") || !strings.Contains(stdout, "CFG-BLOCKED") {
		t.Fatalf("extra roots not filtered inside sandbox: stdout=%q stderr=%q", stdout, o.GetString("stderr"))
	}
	if !exists(filepath.Join(allowedExtra, "w.txt")) || exists(filepath.Join(fakeHome, "home-escape.txt")) ||
		exists(filepath.Join(fakeHome, "link-escape.txt")) || exists(filepath.Join(fakeHome, ".config", "cfg-escape.txt")) {
		t.Fatalf("host files after extra roots run: allowed=%v homeEsc=%v linkEsc=%v cfgEsc=%v",
			exists(filepath.Join(allowedExtra, "w.txt")), exists(filepath.Join(fakeHome, "home-escape.txt")),
			exists(filepath.Join(fakeHome, "link-escape.txt")), exists(filepath.Join(fakeHome, ".config", "cfg-escape.txt")))
	}
	if gateAsks(b) != 0 {
		t.Fatalf("sandboxed command asked gate %d times", gateAsks(b))
	}
}

func TestSecNativeBashNoCwdCreationWhenBwrapMissing(t *testing.T) {
	secRequireBwrapTurns(t)
	base := secBashRoot(t)

	tr, b1, _ := newBashTestTurn(t)
	cfgCopy := *tr.p.NativeTools.Bash
	cfgCopy.Sandbox = &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: filepath.Join(base, "missing-bwrap")}
	missingRoot := filepath.Join(base, "never-made-bwrap-missing")
	_, err := tr.nativeBash(tr.ctx, b1, &cfgCopy, missingRoot, bashIn("command", "touch pwned", "description", "d"), "call_cwd_bwrap", nil)
	if err == nil {
		t.Fatal("missing bwrap command returned nil error")
	}
	var te *nativeToolError
	if !errors.As(err, &te) {
		t.Fatalf("missing bwrap error type %T: %v", err, err)
	}
	if exists(missingRoot) {
		t.Fatalf("missing-bwrap precheck created CWD on host: %s", missingRoot)
	}
}

func TestSecNativeBashOffRejectedNoCwdCreation(t *testing.T) {
	secRequireBwrapTurns(t)
	base := secBashRoot(t)
	trOff, bOff, _ := newBashTestTurn(t)
	t.Setenv("ALMA_SANDBOX_MODE", "off")
	t.Setenv("ALMA_SANDBOX_BWRAP", "")
	cfgOff := *trOff.p.NativeTools.Bash
	cfgOff.Sandbox = nil
	bOff.gate = func(nodebridge.TurnBashRequest) *nodebridge.TurnBashResponse {
		return &nodebridge.TurnBashResponse{Error: "User denied"}
	}
	missingOff := filepath.Join(base, "never-made-off-rejected")
	_, err := trOff.nativeBash(trOff.ctx, bOff, &cfgOff, missingOff, bashIn("command", "rm -rf rejected-target", "description", "d"), "call_off_rej", nil)
	if err == nil || !strings.Contains(err.Error(), "User denied") {
		t.Fatalf("expected approval denial, got %v", err)
	}
	if exists(missingOff) {
		t.Fatalf("off-mode rejected command created CWD on host: %s", missingOff)
	}
}

func TestSecNativeBashWorkspaceRtkNotExecutedOnHost(t *testing.T) {
	secRequireBwrapTurns(t)
	tr, b, root := newBashTestTurn(t)
	cfg := tr.p.NativeTools.Bash
	cfg.Sandbox = &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: sandbox.DefaultBwrapPath}
	marker := filepath.Join(root, "rtk-host-executed")
	rtkBin := filepath.Join(root, "fake-rtk")
	script := "#!/bin/sh\nif [ \"$1\" = \"rewrite\" ]; then touch '" + marker + "'; printf 'rtk echo RTK-TOOK-OVER\\n'; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(rtkBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Rtk = &nodebridge.TurnNativeRtk{Prefix: shellQuote(rtkBin) + " ", Binary: rtkBin, DBPath: filepath.Join(root, "rtk.db")}
	command := "printf 'ORIGINAL-RAN\\n' && echo " + filepath.Base(root)
	v, err := tr.nativeBash(tr.ctx, b, cfg, root, bashIn("command", command, "description", "d"), "call_rtk_sec", nil)
	if err != nil {
		t.Fatalf("nativeBash: %v", err)
	}
	o := v.(*jsjson.Object)
	if exists(marker) {
		t.Fatalf("workspace rtk binary executed on host (or twice): marker exists; stdout=%q", o.GetString("stdout"))
	}
	if want := "ORIGINAL-RAN\n" + filepath.Base(root) + "\n"; o.GetString("stdout") != want {
		t.Fatalf("command was rewritten by untrusted workspace rtk: stdout=%q want=%q", o.GetString("stdout"), want)
	}
	if gateAsks(b) != 0 {
		t.Fatalf("sandboxed command asked gate %d times", gateAsks(b))
	}
}

func TestSecNativeBashStreamerClosedWhenSecondWrapFails(t *testing.T) {
	secRequireBwrapTurns(t)
	tr, b, root := newBashTestTurn(t)
	cfg := tr.p.NativeTools.Bash
	toolsDir, err := os.MkdirTemp("/var/tmp", "u2-bwrap-swap-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(toolsDir) })
	linkBwrap := filepath.Join(toolsDir, "bwrap-link")
	rtkBin := filepath.Join(toolsDir, "rtk-remove-link")
	script := "#!/bin/sh\nrm -f '" + linkBwrap + "'\nif [ \"$1\" = \"rewrite\" ]; then printf 'rtk echo ok\\n'; fi\nexit 0\n"
	if err := os.WriteFile(rtkBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Sandbox = &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: linkBwrap, WritableRoots: []string{root}}
	cfg.Rtk = &nodebridge.TurnNativeRtk{Prefix: shellQuote(rtkBin) + " ", Binary: rtkBin, DBPath: filepath.Join(toolsDir, "rtk.db")}

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()
	for i := 0; i < 12; i++ {
		if err := os.Symlink(sandbox.DefaultBwrapPath, linkBwrap); err != nil {
			t.Fatal(err)
		}
		cmd := fmt.Sprintf("echo sec-%d-%d && echo tail", os.Getpid(), i)
		_, err := tr.nativeBash(tr.ctx, b, cfg, root, bashIn("command", cmd, "description", "d"), fmt.Sprintf("call_leak_%d", i), nil)
		if err == nil {
			t.Fatalf("iteration %d expected second-wrap failure after bwrap symlink removed, got nil error", i)
		}
	}
	runtime.GC()
	time.Sleep(150 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after-before > 4 {
		t.Fatalf("goroutines leaked on failed second wrap: before=%d after=%d delta=%d", before, after, after-before)
	}
}
