//go:build !windows

package turns

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/sandbox"
)

// The sandbox (spec 4.10). A local command that sandbox.Wrap wrapped in this
// process runs without the approval gate. Anything else still asks. A
// sandbox that cannot wrap runs nothing.

func requireBwrap(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath(sandbox.DefaultBwrapPath); err != nil {
		t.Skipf("bwrap is not installed at %s", sandbox.DefaultBwrapPath)
	}
}

func bwrapConfig() *sandbox.Config {
	return &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: sandbox.DefaultBwrapPath}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func gateAsks(b *fakeBash) int { return len(b.opsOf("gate")) }

// outsideTmp is a path on the root filesystem, which the sandbox mounts
// read-only outside its writable binds.
func outsideTmp(name string) string {
	return filepath.Join("/var/tmp", fmt.Sprintf("%s-%d", name, os.Getpid()))
}

func noProcessRunning(t *testing.T, command string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		out, _ := exec.Command("pgrep", "-fx", command).Output()
		if len(out) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is still running: %s", command, out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestNativeBashSandboxedLocalCommandSkipsTheGate(t *testing.T) {
	requireBwrap(t)
	blocked := outsideTmp("u2-turns-write")
	t.Cleanup(func() { os.Remove(blocked) })
	command := `touch "$HOME/inside.txt" && echo written; (echo x > '` + blocked + `') 2>/dev/null && echo LEAK || echo blocked`

	tr, b, root := newBashTestTurn(t)
	tr.p.NativeTools.Bash.Sandbox = bwrapConfig()
	v, err := runNative(t, tr, "Bash", bashIn("command", command, "description", "d"))
	if err != nil {
		t.Fatal(err)
	}
	o := v.(*jsjson.Object)
	if code, _ := o.Get("exitCode"); o.GetString("stdout") != "written\nblocked\n" || code != float64(0) {
		t.Fatalf("%s", jsjson.MarshalString(o))
	}
	if !exists(filepath.Join(root, "inside.txt")) || exists(blocked) {
		t.Fatalf("files: inside=%v blocked=%v", exists(filepath.Join(root, "inside.txt")), exists(blocked))
	}
	if n := gateAsks(b); n != 0 {
		t.Fatalf("the gate was asked %d time(s) for a command the sandbox wrapped", n)
	}

	// The same command without the sandbox asks.
	tr, b, _ = newBashTestTurn(t)
	if _, err := runNative(t, tr, "Bash", bashIn("command", command, "description", "d")); err != nil {
		t.Fatal(err)
	}
	if n := gateAsks(b); n != 1 {
		t.Fatalf("an unsandboxed command asked the gate %d time(s), want 1", n)
	}
}

func TestNativeBashSpoofedSandboxSignalsDoNotSkipTheGate(t *testing.T) {
	requireBwrap(t)
	for _, mode := range []string{"", "off"} {
		tr, b, _ := newBashTestTurn(t)
		t.Setenv("ALMA_SANDBOX_MODE", mode)
		t.Setenv("ALMA_SANDBOXED", "1")
		tr.p.NativeTools.Bash.Env["ALMA_SANDBOXED"] = "1"
		v, err := runNative(t, tr, "Bash", bashIn("command", `ALMA_SANDBOXED=1 touch "$HOME/x.txt"`, "description", "d", "sandboxed", true))
		if err != nil {
			t.Fatal(err)
		}
		o := v.(*jsjson.Object)
		if code, _ := o.Get("exitCode"); code != float64(0) {
			t.Fatalf("%s", jsjson.MarshalString(o))
		}
		if n := gateAsks(b); n != 1 {
			t.Fatalf("mode %q: ALMA_SANDBOXED=1 in the environment, the command and the tool input skipped the gate (asks=%d)", mode, n)
		}
	}
}

func TestNativeBashSandboxWithoutBwrapRunsNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no", "bwrap")
	for _, c := range []struct {
		name   string
		config func(t *testing.T, tr *turn)
	}{
		{"the block's config", func(t *testing.T, tr *turn) {
			tr.p.NativeTools.Bash.Sandbox = &sandbox.Config{Mode: sandbox.ModeBwrap, BwrapPath: missing}
		}},
		{"the environment", func(t *testing.T, tr *turn) {
			t.Setenv("ALMA_SANDBOX_MODE", "bwrap")
			t.Setenv("ALMA_SANDBOX_BWRAP", missing)
		}},
	} {
		tr, b, root := newBashTestTurn(t)
		c.config(t, tr)
		t.Setenv("ALMA_SANDBOXED", "1")
		tr.p.NativeTools.Bash.Env["ALMA_SANDBOXED"] = "1"
		leak := filepath.Join(root, "leak.txt")
		// nativeBash itself: execNative hands a tool's own error to the model
		// as its text, and any other error to Node to run there.
		v, err := tr.nativeBash(tr.ctx, b, tr.p.NativeTools.Bash, root, bashIn("command", `touch "`+leak+`"`, "description", "d"), "call_nobox", nil)
		if err == nil {
			t.Fatalf("%s: the command ran (%s)", c.name, jsjson.MarshalString(v))
		}
		var te *nativeToolError
		if !errors.As(err, &te) || !strings.Contains(err.Error(), "bwrap") {
			t.Fatalf("%s: %v", c.name, err)
		}
		if exists(leak) {
			t.Fatalf("%s: the command touched the filesystem", c.name)
		}
		if len(b.ops) != 0 {
			t.Fatalf("%s: the bridge was asked %+v", c.name, b.ops)
		}
	}
}

func TestNativeBashSandboxResolvedForABlockNodeSent(t *testing.T) {
	requireBwrap(t)
	raw, err := json.Marshal(&nodebridge.TurnNativeBash{Shell: "/bin/bash", Sandbox: bwrapConfig()})
	if err != nil || strings.Contains(strings.ToLower(string(raw)), "sandbox") {
		t.Fatalf("the sandbox config reached the wire: %s %v", raw, err)
	}

	tr, b, root := newBashTestTurn(t) // no Sandbox: a block decoded from Node's JSON
	t.Setenv("ALMA_SANDBOX_MODE", "bwrap")
	v, err := runNative(t, tr, "Bash", bashIn("command", `touch "$HOME/inside.txt"`, "description", "d"))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(root, "inside.txt")) {
		t.Fatalf("the command did not run: %s", jsjson.MarshalString(v))
	}
	if n := gateAsks(b); n != 0 {
		t.Fatalf("the gate was asked %d time(s)", n)
	}

	tr, b, _ = newBashTestTurn(t)
	t.Setenv("ALMA_SANDBOX_MODE", "bwarp")
	_, err = runNative(t, tr, "Bash", bashIn("command", `touch "$HOME/inside.txt"`, "description", "d"))
	if err == nil || !strings.Contains(err.Error(), "ALMA_SANDBOX_MODE") || len(b.ops) != 0 {
		t.Fatalf("an unknown mode: err=%v ops=%+v", err, b.ops)
	}
}

func TestNativeBashRemoteCommandIsNotSandboxed(t *testing.T) {
	requireBwrap(t)
	tr, b, root := newBashTestTurn(t)
	t.Setenv("ALMA_SANDBOX_MODE", "bwrap")
	var remoteGot string
	remote := func(command string) bashSpawn {
		remoteGot = command
		return bashSpawn{file: "/bin/sh", args: []string{"-c", "echo remote-ran"}, cwd: root, env: []string{"PATH=/usr/bin:/bin"}}
	}
	v, err := tr.nativeBash(tr.ctx, b, nil, root, bashIn("command", `touch "$HOME/x.txt"`, "description", "d"), "call_r", remote)
	if err != nil {
		t.Fatal(err)
	}
	if o := v.(*jsjson.Object); o.GetString("stdout") != "remote-ran\n" || remoteGot != `touch "$HOME/x.txt"` {
		t.Fatalf("%s remote=%q", jsjson.MarshalString(o), remoteGot)
	}
	if n := gateAsks(b); n != 1 {
		t.Fatalf("a remote command asked the gate %d time(s), want 1", n)
	}
}

func TestNativeBashSandboxedCommandEndsWithItsTimeout(t *testing.T) {
	requireBwrap(t)
	tr, _, _ := newBashTestTurn(t)
	tr.p.NativeTools.Bash.Sandbox = bwrapConfig()
	sleeper := fmt.Sprintf("sleep 987.%06d", os.Getpid()%1_000_000)
	v, err := runNative(t, tr, "Bash", bashIn("command", sleeper, "description", "d", "timeout_ms", float64(1000)))
	if err != nil {
		t.Fatal(err)
	}
	o := v.(*jsjson.Object)
	if timed, _ := o.Get("timedOut"); timed != true {
		t.Fatalf("%s", jsjson.MarshalString(o))
	}
	noProcessRunning(t, sleeper)
}

func TestNativeBashSandboxedBackgroundShellIsKilledWithItsTree(t *testing.T) {
	requireBwrap(t)
	blocked := outsideTmp("u2-turns-bg")
	t.Cleanup(func() { os.Remove(blocked) })
	sleeper := fmt.Sprintf("sleep 986.%06d", os.Getpid()%1_000_000)
	tr, b, _ := newBashTestTurn(t)
	tr.p.NativeTools.Bash.Sandbox = bwrapConfig()
	v, err := runNative(t, tr, "Bash", bashIn("command", `(echo x > '`+blocked+`') 2>/dev/null; `+sleeper, "description", "bg", "run_in_background", true))
	if err != nil {
		t.Fatal(err)
	}
	o := v.(*jsjson.Object)
	if id := o.GetString("bash_id"); id == "" {
		t.Fatalf("%s", jsjson.MarshalString(o))
	}
	time.Sleep(500 * time.Millisecond)
	if exists(blocked) {
		t.Fatalf("the background shell wrote outside the sandbox")
	}
	if n := gateAsks(b); n != 0 {
		t.Fatalf("the gate was asked %d time(s) for a sandboxed background command", n)
	}
	k, err := runNative(t, tr, "KillShell", bashIn("shell_id", o.GetString("bash_id")))
	if err != nil {
		t.Fatal(err)
	}
	if got := jsjson.MarshalString(k); got != `{"shell_id":"`+o.GetString("bash_id")+`","killed":true,"signal":"SIGTERM"}` {
		t.Fatalf("%s", got)
	}
	noProcessRunning(t, sleeper)
}
