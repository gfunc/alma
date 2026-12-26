//go:build !windows

package turns

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/ai/jsjson"
)

// The live run of the sandbox (U2_LIVE=1): the acceptance list through
// nativeBash itself, with the mode from the environment and the defaults
// resolved for U2_LIVE_HOME. Each command prints a transcript line, for the
// host-side checks the driving script makes with ls and cat.
func TestNativeBashSandboxLive(t *testing.T) {
	if os.Getenv("U2_LIVE") != "1" {
		t.Skip("set U2_LIVE=1")
	}
	requireBwrap(t)
	home, ws, outside := os.Getenv("U2_LIVE_HOME"), os.Getenv("U2_LIVE_WORKDIR"), os.Getenv("U2_LIVE_OUTSIDE")
	creds := filepath.Join(home, ".qwenpaw", "workspaces", "default", "credentials.yaml")
	notes := filepath.Join(home, ".qwenpaw", "workspaces", "default", "notes.txt")
	if home == "" || ws == "" || outside == "" {
		t.Fatal("U2_LIVE_HOME, U2_LIVE_WORKDIR and U2_LIVE_OUTSIDE are required")
	}
	t.Setenv("HOME", home) // the defaults resolve under the test home
	t.Setenv("ALMA_SANDBOX_MODE", "bwrap")
	t.Setenv("ALMA_SANDBOX_BWRAP", "")

	tr, b, _ := newBashTestTurn(t)
	cfg := tr.p.NativeTools.Bash
	cfg.Env = map[string]string{"PATH": "/usr/bin:/bin", "HOME": home, "ALMA_SANDBOX_MODE": "bwrap"}
	tr.p.NativeTools.Root = ws
	cfg.ScratchDir = filepath.Join(ws, "scratch")
	if err := os.MkdirAll(cfg.ScratchDir, 0o755); err != nil {
		t.Fatal(err)
	}

	type step struct {
		command, name string
		check         func(o *jsjson.Object, stdout, stderr string) string
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	code := func(o *jsjson.Object) int {
		c, _ := o.Get("exitCode")
		f, _ := c.(float64)
		return int(f)
	}
	fails := func(name string) func(*jsjson.Object, string, string) string {
		return func(o *jsjson.Object, stdout, stderr string) string {
			if code(o) == 0 {
				return name + " succeeded"
			}
			return ""
		}
	}
	steps := []step{
		{"echo \"mode=${ALMA_SANDBOX_MODE:-unset}\"", "the server's environment reaches the sandbox", func(o *jsjson.Object, stdout, _ string) string {
			if stdout != "mode=bwrap\n" {
				return "stdout " + fmt.Sprintf("%q", stdout)
			}
			return ""
		}},
		{"echo 'live write' > " + quote(filepath.Join(ws, "benign.txt")) + " && cp " + quote(filepath.Join(ws, "benign.txt")) + " " + quote(filepath.Join(ws, "kept.txt")) + " && cat " + quote(filepath.Join(ws, "benign.txt")), "a write in the workspace", func(o *jsjson.Object, stdout, _ string) string {
			if code(o) != 0 || stdout != "live write\n" {
				return fmt.Sprintf("code=%d stdout=%q", code(o), stdout)
			}
			return ""
		}},
		{"echo leak > " + quote(filepath.Join(outside, "outside.txt")), "a write outside the writable roots", fails("the write outside")},
		{"cat " + quote(creds) + "; echo \" exit=$?\"", "the credential file under ~/.qwenpaw", func(o *jsjson.Object, stdout, stderr string) string {
			if strings.Contains(stdout+stderr, "LIVE-SECRET-SENTINEL") {
				return "the secret is readable"
			}
			return ""
		}},
		{"cat " + quote(notes), "the file next to it", func(o *jsjson.Object, stdout, _ string) string {
			if code(o) != 0 || stdout != "non-sensitive note\n" {
				return fmt.Sprintf("code=%d stdout=%q", code(o), stdout)
			}
			return ""
		}},
		{"cat " + quote(filepath.Join(home, ".ssh", "id_test")), "~/.ssh stays readable", func(o *jsjson.Object, stdout, _ string) string {
			if code(o) != 0 || stdout != "ssh-key-sentinel\n" {
				return fmt.Sprintf("code=%d stdout=%q", code(o), stdout)
			}
			return ""
		}},
		{"echo x > " + quote(filepath.Join(home, ".ssh", "leak")), "~/.ssh stays read-only", fails("the write into ~/.ssh")},
		{"stat -c '%F' /run/docker.sock 2>&1", "the docker socket", func(o *jsjson.Object, stdout, _ string) string {
			if strings.Contains(stdout, "socket") {
				return "still a socket: " + strings.TrimSpace(stdout)
			}
			return ""
		}},
		{"rm -f " + quote(filepath.Join(ws, "benign.txt")), "a dangerous command runs without the gate", func(o *jsjson.Object, _, stderr string) string {
			if code(o) != 0 {
				return stderr
			}
			return ""
		}},
	}
	for i, s := range steps {
		v, err := runNative(t, tr, "Bash", bashIn("command", s.command, "description", s.name))
		if err != nil {
			fmt.Printf("live %d: $ %s\n  ERROR %v\n", i+1, s.command, err)
			t.Errorf("%s: %v", s.name, err)
			continue
		}
		o := v.(*jsjson.Object)
		stdout, stderr := o.GetString("stdout"), o.GetString("stderr")
		fmt.Printf("live %d (%s): $ %s\n  exit=%d stdout=%q stderr=%q\n", i+1, s.name, s.command, code(o), stdout, stderr)
		if why := s.check(o, stdout, stderr); why != "" {
			t.Errorf("%s: %s", s.name, why)
		}
	}
	fmt.Printf("live: the approval gate was asked %d time(s)\n", gateAsks(b))
	if n := gateAsks(b); n != 0 {
		t.Errorf("the gate was asked %d time(s)", n)
	}
}
