package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// outsideTmp puts fixtures on the root filesystem, outside the sandbox's private tmpfs /tmp.
func outsideTmp(t *testing.T, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", pattern)
	if err != nil {
		t.Skipf("/var/tmp is not writable here: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func mkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func hasPath(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func realBwrap(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("bwrap is Linux-only")
	}
	p, err := exec.LookPath(DefaultBwrapPath)
	if err != nil {
		t.Fatalf("bwrap is required at %s: %v", DefaultBwrapPath, err)
	}
	if out, err := exec.Command(p, "--ro-bind", "/", "/", "--", "/bin/true").CombinedOutput(); err != nil {
		t.Fatalf("bwrap cannot start a sandbox here: %v %s", err, out)
	}
	return p
}

type result struct {
	stdout, stderr string
	code           int
}

func envList(kv map[string]string) []string {
	out := make([]string, 0, len(kv))
	for k, v := range kv {
		out = append(out, k+"="+v)
	}
	return out
}

func runWrapped(t *testing.T, cfg Config, in WrapInput, env map[string]string) result {
	t.Helper()
	base := map[string]string{"PATH": "/usr/bin:/bin"}
	for k, v := range env {
		base[k] = v
	}
	in.Env = envList(base)
	file, args, sandboxed, err := Wrap(cfg, in)
	if err != nil || !sandboxed {
		t.Fatalf("Wrap: sandboxed=%v err=%v", sandboxed, err)
	}
	cmd := exec.Command(file, args...)
	cmd.Dir = in.CWD
	cmd.Env = OuterEnv(base["HOME"])
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run %s: %v", file, err)
		}
		code = ee.ExitCode()
	}
	return result{stdout.String(), stderr.String(), code}
}

// TestSandboxHelper is the subprocess probe entry selected by ALMA_SANDBOX_TEST_OP.
func TestSandboxHelper(t *testing.T) {
	op := os.Getenv("ALMA_SANDBOX_TEST_OP")
	if op == "" {
		return
	}
	code := 0
	switch op {
	case "dial":
		c, err := net.DialTimeout("unix", os.Getenv("ALMA_SANDBOX_TEST_PATH"), 2*time.Second)
		if err != nil {
			fmt.Println("CONNECT-FAIL " + err.Error())
			code = 3
		} else {
			c.Close()
			fmt.Println("CONNECT-OK")
		}
	case "tcp":
		c, err := net.DialTimeout("tcp", os.Getenv("ALMA_SANDBOX_TEST_ADDR"), 2*time.Second)
		if err != nil {
			fmt.Println("CONNECT-FAIL " + err.Error())
			code = 3
		} else {
			c.Close()
			fmt.Println("CONNECT-OK")
		}
	default:
		fmt.Println("unknown probe " + op)
		code = 4
	}
	os.Exit(code)
}

func probeBin(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, fmt.Sprintf("probe-%d-%d.test", os.Getpid(), time.Now().UnixNano()))
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, src); err != nil {
		t.Fatal(err)
	}
	out.Close()
	return dst
}

func runProbe(t *testing.T, cfg Config, scratch string, env map[string]string) result {
	t.Helper()
	exe := probeBin(t, scratch)
	in := WrapInput{Shell: exe, ShellArgs: []string{"-test.run=^TestSandboxHelper$"}, ScratchDir: scratch}
	return runWrapped(t, cfg, in, env)
}

func lastIndex(v []string, value string) int {
	for i := len(v) - 1; i >= 0; i-- {
		if v[i] == value {
			return i
		}
	}
	return -1
}

func sh(script string) WrapInput {
	return WrapInput{Shell: "/bin/sh", ShellArgs: []string{"-c", script}}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeOff, "off": ModeOff, "bwrap": ModeBwrap} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q, nil", in, got, err, want)
		}
	}
	for _, in := range []string{"bwarp", "BWRAP", "on", "1", " off"} {
		if got, err := ParseMode(in); err == nil {
			t.Errorf("ParseMode(%q) = %q, nil; want an error", in, got)
		}
	}
}

func TestWrapOffReturnsTheShellUnchanged(t *testing.T) {
	in := WrapInput{Shell: "/bin/zsh", ShellArgs: []string{"-l", "-c", "echo hi"}, CWD: "/nowhere", ScratchDir: "/nowhere"}
	for _, cfg := range []Config{
		{},
		{Mode: ModeOff, BwrapPath: "/nonexistent/bwrap", WritableRoots: []string{"relative"}},
	} {
		file, args, sandboxed, err := Wrap(cfg, in)
		if err != nil || sandboxed || file != in.Shell || !slices.Equal(args, in.ShellArgs) {
			t.Fatalf("off: file=%q args=%q sandboxed=%v err=%v", file, args, sandboxed, err)
		}
	}
}

func TestWrapBwrapMissingFailsClosed(t *testing.T) {
	bwrap := realBwrap(t)
	notExecutable := writeFile(t, filepath.Join(t.TempDir(), "bwrap"), "#!/bin/sh\nexit 0\n")
	for _, path := range []string{"/nonexistent/bwrap", filepath.Join(t.TempDir(), "missing-dir", "bwrap"), notExecutable} {
		cfg := Config{Mode: ModeBwrap, BwrapPath: path}
		file, args, sandboxed, err := Wrap(cfg, sh("echo ran"))
		if err == nil || sandboxed || file != "" || args != nil {
			t.Fatalf("bwrap %q: file=%q args=%q sandboxed=%v err=%v; want an error and no command", path, file, args, sandboxed, err)
		}
	}
	cfg := Config{Mode: ModeBwrap}
	file, _, sandboxed, err := Wrap(cfg, sh("echo ran"))
	if err != nil || !sandboxed || file != bwrap {
		t.Fatalf("default path: file=%q sandboxed=%v err=%v", file, sandboxed, err)
	}
	if _, _, sandboxed, err := (Wrap)(cfg, WrapInput{ShellArgs: []string{"-c", "x"}}); err == nil || sandboxed {
		t.Fatalf("no shell: sandboxed=%v err=%v; want an error", sandboxed, err)
	}
}

func TestWrapRejectsRelativePaths(t *testing.T) {
	bwrap := realBwrap(t)
	dir := mkdir(t, filepath.Join(t.TempDir(), "dir"))
	cfg := Config{Mode: ModeBwrap, BwrapPath: bwrap, WritableRoots: []string{dir}, MaskDirs: []string{"relative/dir"}}
	if _, _, sandboxed, err := Wrap(cfg, sh("true")); err == nil || sandboxed {
		t.Fatalf("relative mask dir: sandboxed=%v err=%v; want an error", sandboxed, err)
	}
	cfg = Config{Mode: ModeBwrap, BwrapPath: bwrap, MaskFiles: []string{"relative/file"}}
	if _, _, sandboxed, err := Wrap(cfg, sh("true")); err == nil || sandboxed {
		t.Fatalf("relative mask file: sandboxed=%v err=%v; want an error", sandboxed, err)
	}
}

func TestWrapArgvOrder(t *testing.T) {
	bwrap := realBwrap(t)
	base := t.TempDir()
	scratch := mkdir(t, filepath.Join(base, "scratch"))
	rw := mkdir(t, filepath.Join(base, "rw"))
	cwd := mkdir(t, filepath.Join(base, "cwd"))
	ro := mkdir(t, filepath.Join(base, "ro"))
	vault := mkdir(t, filepath.Join(base, "vault"))
	secret := writeFile(t, filepath.Join(base, "secret.txt"), "SECRET-SENTINEL")
	missing := filepath.Join(base, "missing")

	cfg := Config{
		Mode: ModeBwrap, BwrapPath: bwrap,
		WritableRoots: []string{rw, missing},
		ReadOnlyPaths: []string{ro, missing},
		MaskFiles:     []string{secret, missing},
		MaskDirs:      []string{vault, missing},
	}
	in := WrapInput{Shell: "/bin/bash", ShellArgs: []string{"-l", "-c", "echo x"}, CWD: cwd, ScratchDir: scratch,
		ExtraRW: []string{filepath.Join(base, "xrw")}, ExtraRO: []string{filepath.Join(base, "xro")},
		Env: []string{"PATH=/usr/bin:/bin", "HOME=" + base}}
	xrw := mkdir(t, filepath.Join(base, "xrw"))
	xro := mkdir(t, filepath.Join(base, "xro"))

	file, args, sandboxed, err := Wrap(cfg, in)
	if err != nil || !sandboxed || file != bwrap {
		t.Fatalf("file=%q sandboxed=%v err=%v", file, sandboxed, err)
	}
	want := []string{
		"--new-session", "--die-with-parent", "--unshare-pid",
		"--ro-bind", "/", "/",
		"--proc", "/proc", "--dev", "/dev",
		"--tmpfs", "/tmp",
		"--bind", scratch, scratch,
		"--bind", cwd, cwd,
		"--bind", rw, rw,
		"--bind", xrw, xrw,
		"--ro-bind", ro, ro,
		"--ro-bind", xro, xro,
		"--ro-bind", "/dev/null", secret,
		"--tmpfs", vault,
		"--clearenv",
		"--setenv", "CODEX_HOME", filepath.Join(base, ".cache", "alma-sandbox", "codex-home"),
		"--setenv", "PATH", augmentInnerPath("/usr/bin:/bin", base),
		"--setenv", "HOME", base,
		"--setenv", "TMPDIR", scratch,
		"--", "/bin/bash", "-l", "-c", "echo x",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("argv differs\n got: %q\nwant: %q", args, want)
	}
	for _, m := range []string{missing} {
		if slices.Contains(args, m) {
			t.Fatalf("a path that does not exist (%s) reached bwrap, which refuses to start", m)
		}
	}
	iRoot, iProc, iDev := slices.Index(args, "--ro-bind"), slices.Index(args, "--proc"), slices.Index(args, "--dev")
	iFirstBind := slices.Index(args, "--bind")
	if !(iRoot < iProc && iProc < iDev && iDev < iFirstBind) {
		t.Fatalf("root, proc, dev must precede every other mount: root=%d proc=%d dev=%d first bind=%d", iRoot, iProc, iDev, iFirstBind)
	}
	iMaskFile := slices.Index(args, "/dev/null") - 1
	iMaskDir := lastIndex(args, "--tmpfs")
	for i, a := range args {
		if (a == "--bind" || (a == "--ro-bind" && i != iRoot)) && i > iMaskFile {
			t.Fatalf("a bind follows the masks: %q", args)
		}
	}
	if iMaskDir < iMaskFile || iMaskDir > slices.Index(args, "--") {
		t.Fatalf("mask order: file=%d dir=%d %q", iMaskFile, iMaskDir, args)
	}
}

func TestWrapCwdIsBoundUnlessRootOrHome(t *testing.T) {
	bwrap := realBwrap(t)
	base := t.TempDir()
	home := mkdir(t, filepath.Join(base, "home"))
	t.Setenv("HOME", home)
	cfg := Config{Mode: ModeBwrap, BwrapPath: bwrap}
	work := mkdir(t, filepath.Join(base, "work"))
	for _, c := range []struct {
		cwd  string
		bind bool
	}{
		{"/", false},
		{home, false},
		{"/tmp", false},
		{filepath.Join(base, "gone"), false},
		{work, true},
	} {
		_, args, _, err := Wrap(cfg, WrapInput{Shell: "/bin/sh", CWD: c.cwd})
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Index(args, "--bind") >= 0 && args[slices.Index(args, "--bind")+1] == c.cwd; got != c.bind {
			t.Errorf("cwd %s bound=%v, want %v (%q)", c.cwd, got, c.bind, args)
		}
	}
}

func TestWrapRealSandboxFilesystem(t *testing.T) {
	bwrap := realBwrap(t)
	base := outsideTmp(t, "u2-sandbox-*")
	home := mkdir(t, filepath.Join(base, "home"))
	scratch := mkdir(t, "/tmp/u2-scratch-"+filepath.Base(base))
	t.Cleanup(func() { os.RemoveAll(scratch) })
	rw := mkdir(t, filepath.Join(base, "rw"))
	ro := mkdir(t, filepath.Join(base, "ro"))
	blocked := mkdir(t, filepath.Join(base, "blocked"))
	secret := writeFile(t, filepath.Join(rw, "secret.txt"), "SECRET-SENTINEL")
	pub := writeFile(t, filepath.Join(rw, "pub.txt"), "public")
	vault := mkdir(t, filepath.Join(rw, "vault"))
	writeFile(t, filepath.Join(vault, "v.txt"), "VAULT-SENTINEL")

	cfg := Config{
		Mode: ModeBwrap, BwrapPath: bwrap,
		WritableRoots: []string{rw},
		MaskFiles:     []string{secret, filepath.Join(base, "no-such-cred")},
		MaskDirs:      []string{vault, filepath.Join(base, "no-such-dir")},
	}
	env := map[string]string{"HOME": home, "U2_PROBE_VAR": "passthrough"}
	run := func(script string) result {
		in := sh(script)
		in.ExtraRO = []string{ro}
		return runWrapped(t, cfg, in, env)
	}

	if r := run("echo made > '" + rw + "/w.txt'"); r.code != 0 || !hasPath(filepath.Join(rw, "w.txt")) {
		t.Fatalf("write in a writable root: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := run("echo leaked > '" + blocked + "/b.txt'"); r.code == 0 || hasPath(filepath.Join(blocked, "b.txt")) {
		t.Fatalf("write outside the writable roots: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := run("echo ro > '" + ro + "/r.txt'"); r.code == 0 || hasPath(filepath.Join(ro, "r.txt")) {
		t.Fatalf("write in a read-only bind: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	private := "/tmp/u2-private-" + filepath.Base(base)
	if r := run("echo p > '" + private + "' && ls '" + private + "'"); r.code != 0 || hasPath(private) {
		t.Fatalf("private /tmp: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	inScratch := sh("echo s > \"$TMPDIR/scratch.txt\" && cat \"$TMPDIR/scratch.txt\"")
	inScratch.ScratchDir = scratch
	if r := runWrapped(t, cfg, inScratch, env); r.code != 0 || r.stdout != "s\n" {
		t.Fatalf("TMPDIR write: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if b, err := os.ReadFile(filepath.Join(scratch, "scratch.txt")); err != nil || string(b) != "s\n" {
		t.Fatalf("the host does not see the scratch file: %q %v", b, err)
	}
	if r := run("cat '" + secret + "'; echo \" exit=$?\""); strings.Contains(r.stdout+r.stderr, "SECRET-SENTINEL") {
		t.Fatalf("the masked file's content is readable: %q %q", r.stdout, r.stderr)
	}
	if r := run("cat '" + pub + "'"); r.code != 0 || r.stdout != "public" {
		t.Fatalf("the file next to the masked one: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := run("cat '" + filepath.Join(vault, "v.txt") + "' || ls -A '" + vault + "'"); strings.Contains(r.stdout+r.stderr, "VAULT-SENTINEL") {
		t.Fatalf("the masked directory's content is readable: %q %q", r.stdout, r.stderr)
	}
	if r := run("cat '" + pub + "'"); r.code != 0 {
		t.Fatalf("masking a directory hid its sibling: %q %q", r.stdout, r.stderr)
	}
	if r := run("echo hi > /dev/null && echo dev-ok"); r.code != 0 || r.stdout != "dev-ok\n" {
		t.Fatalf("/dev/null is not writable: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := run("ls /proc | grep -c '^[0-9][0-9]*$'"); r.code != 0 || strings.TrimSpace(r.stdout) == "" || len(strings.Fields(r.stdout)) != 1 {
		t.Fatalf("/proc: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	} else if n := strings.TrimSpace(r.stdout); n == "0" {
		t.Fatalf("/proc shows no processes: %q", r.stdout)
	}
	if r := run("echo \"$U2_PROBE_VAR\""); r.code != 0 || r.stdout != "passthrough\n" {
		t.Fatalf("environment: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := run("exit 7"); r.code != 7 {
		t.Fatalf("exit code %d, want 7", r.code)
	}
	inCwd := sh("pwd && echo rel > rel.txt")
	inCwd.CWD = filepath.Join(rw, "sub")
	inCwd.ExtraRO = []string{ro}
	mkdir(t, inCwd.CWD)
	if r := runWrapped(t, cfg, inCwd, env); r.code != 0 || r.stdout != inCwd.CWD+"\n" || !hasPath(filepath.Join(inCwd.CWD, "rel.txt")) {
		t.Fatalf("cwd: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
}

func TestWrapRealSandboxMaskBeatsWritableBind(t *testing.T) {
	bwrap := realBwrap(t)
	base := outsideTmp(t, "u2-sandbox-mask-*")
	data := mkdir(t, filepath.Join(base, "data"))
	secret := writeFile(t, filepath.Join(data, "token.txt"), "TOKEN-SENTINEL")
	cfg := Config{Mode: ModeBwrap, BwrapPath: bwrap, WritableRoots: []string{data}, MaskFiles: []string{secret}}
	r := runWrapped(t, cfg, sh("cat '"+secret+"'; echo \" exit=$?\""), map[string]string{"HOME": base})
	if strings.Contains(r.stdout+r.stderr, "TOKEN-SENTINEL") {
		t.Fatalf("a secret inside a writable directory is readable: %q %q", r.stdout, r.stderr)
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "TOKEN-SENTINEL" {
		t.Fatalf("the host copy changed: %q %v", b, err)
	}
}

func echoServer(t *testing.T, sock string) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("PONG\n"))
			c.Close()
		}
	}()
}

func dialOK(t *testing.T, path string) bool {
	t.Helper()
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func TestWrapRealSandboxSocketMask(t *testing.T) {
	bwrap := realBwrap(t)
	base := outsideTmp(t, "u2-sandbox-sock-*")
	sock := filepath.Join(base, "test.sock")
	echoServer(t, sock)
	if !dialOK(t, sock) {
		t.Fatal("the test socket does not answer on the host")
	}
	env := map[string]string{"HOME": base, "ALMA_SANDBOX_TEST_OP": "dial", "ALMA_SANDBOX_TEST_PATH": sock}
	scratch := mkdir(t, "/tmp/u2-scratch-"+filepath.Base(base))
	t.Cleanup(func() { os.RemoveAll(scratch) })

	open := Config{Mode: ModeBwrap, BwrapPath: bwrap}
	if r := runProbe(t, open, scratch, env); r.code != 0 || !strings.Contains(r.stdout, "CONNECT-OK") {
		t.Fatalf("control: the socket is not reachable inside the sandbox without a mask: %d %q %q", r.code, r.stdout, r.stderr)
	}
	masked := Config{Mode: ModeBwrap, BwrapPath: bwrap, MaskFiles: []string{sock}}
	if r := runProbe(t, masked, scratch, env); r.code == 0 || !strings.Contains(r.stdout, "CONNECT-FAIL") {
		t.Fatalf("the masked socket still accepts connections: %d %q %q", r.code, r.stdout, r.stderr)
	}
	if !dialOK(t, sock) {
		t.Fatal("the host socket stopped answering after the sandbox ran")
	}
}

func TestWrapRealSandboxDockerSocketIsMasked(t *testing.T) {
	realBwrap(t)
	const sock = "/run/docker.sock"
	if fi, err := os.Stat(sock); err != nil || fi.IsDir() {
		t.Fatalf("docker socket path %s missing or not a file/socket: %v", sock, err)
	}
	scratch := mkdir(t, "/tmp/u2-scratch-docker-"+fmt.Sprint(os.Getpid()))
	t.Cleanup(func() { os.RemoveAll(scratch) })
	cfg := DefaultConfig(ModeBwrap, "")
	for _, path := range []string{sock, "/var/run/docker.sock"} {
		env := map[string]string{"ALMA_SANDBOX_TEST_OP": "dial", "ALMA_SANDBOX_TEST_PATH": path}
		r := runProbe(t, cfg, scratch, env)
		if r.code == 0 || !strings.Contains(r.stdout, "CONNECT-FAIL") {
			t.Fatalf("%s accepts connections inside the default sandbox: %d %q %q", path, r.code, r.stdout, r.stderr)
		}
	}
}

func TestWrapRealSandboxSharesTheHostNetwork(t *testing.T) {
	bwrap := realBwrap(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("TCP-PONG\n"))
			c.Close()
		}
	}()
	scratch := mkdir(t, "/tmp/u2-scratch-net-"+fmt.Sprint(os.Getpid()))
	t.Cleanup(func() { os.RemoveAll(scratch) })
	cfg := Config{Mode: ModeBwrap, BwrapPath: bwrap}
	env := map[string]string{"ALMA_SANDBOX_TEST_OP": "tcp", "ALMA_SANDBOX_TEST_ADDR": ln.Addr().String()}
	if r := runProbe(t, cfg, scratch, env); r.code != 0 || !strings.Contains(r.stdout, "CONNECT-OK") {
		t.Fatalf("loopback is unreachable inside the sandbox: %d %q %q", r.code, r.stdout, r.stderr)
	}
}

func settingsOf(m map[string]map[string]any) func(string, string) (any, error) {
	return func(section, key string) (any, error) {
		return m[section][key], nil
	}
}

func TestResolvePrecedence(t *testing.T) {
	home := mkdir(t, filepath.Join(t.TempDir(), "home"))
	t.Setenv("HOME", home)
	t.Setenv(EnvMode, "")
	t.Setenv(EnvBwrap, "")
	none := settingsOf(map[string]map[string]any{})
	if cfg, err := Resolve(none, os.Getenv); err != nil || cfg.Mode != ModeOff {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	bwrapSetting := settingsOf(map[string]map[string]any{"sandbox": {"mode": "bwrap", "bwrapPath": "/opt/bwrap-from-settings"}})
	if cfg, err := Resolve(bwrapSetting, os.Getenv); err != nil || cfg.Mode != ModeBwrap || cfg.BwrapPath != DefaultBwrapPath {
		t.Fatalf("settings mode must not replace launcher: %+v %v", cfg, err)
	}
	t.Setenv(EnvMode, "off")
	if cfg, err := Resolve(bwrapSetting, os.Getenv); err != nil || cfg.Mode != ModeOff {
		t.Fatalf("env off must win over settings: %+v %v", cfg, err)
	}
	t.Setenv(EnvMode, "bwrap")
	offSetting := settingsOf(map[string]map[string]any{"sandbox": {"mode": "off"}})
	if cfg, err := Resolve(offSetting, os.Getenv); err != nil || cfg.Mode != ModeBwrap {
		t.Fatalf("env bwrap must win over settings: %+v %v", cfg, err)
	}
	t.Setenv(EnvBwrap, "/opt/bwrap-from-env")
	if cfg, err := Resolve(bwrapSetting, os.Getenv); err != nil || cfg.BwrapPath != "/opt/bwrap-from-env" {
		t.Fatalf("env bwrap path must win: %+v %v", cfg, err)
	}
	t.Setenv(EnvBwrap, "relative/bwrap")
	if _, err := Resolve(bwrapSetting, os.Getenv); err == nil {
		t.Fatal("relative ALMA_SANDBOX_BWRAP must be rejected by Resolve")
	}
}

func TestResolveRejectsUnknownModes(t *testing.T) {
	home := mkdir(t, filepath.Join(t.TempDir(), "home"))
	t.Setenv("HOME", home)
	t.Setenv(EnvBwrap, "")
	t.Setenv(EnvMode, "bwarp")
	if _, err := Resolve(settingsOf(nil), os.Getenv); err == nil || !strings.Contains(err.Error(), EnvMode) {
		t.Fatalf("unknown env mode: %v", err)
	}
	t.Setenv(EnvMode, "")
	for _, v := range []any{"nope", float64(1), true} {
		if _, err := Resolve(settingsOf(map[string]map[string]any{"sandbox": {"mode": v}}), os.Getenv); err == nil {
			t.Fatalf("setting sandbox.mode=%v accepted", v)
		}
	}
}

func TestResolveIgnoresSettingsMountLists(t *testing.T) {
	home := mkdir(t, filepath.Join(t.TempDir(), "home"))
	t.Setenv("HOME", home)
	t.Setenv(EnvMode, "")
	t.Setenv(EnvBwrap, "")
	m := map[string]map[string]any{"sandbox": {
		"mode":          "bwrap",
		"writableRoots": []any{"/", "/srv/data"},
		"readOnlyPaths": []any{"/srv/ro"},
		"maskFiles":     []any{"/srv/secret"},
		"maskDirs":      []any{"/srv/vault"},
	}}
	cfg, err := Resolve(settingsOf(m), os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(cfg.WritableRoots, "/srv/data") || slices.Contains(cfg.WritableRoots, "/") ||
		slices.Contains(cfg.ReadOnlyPaths, "/srv/ro") || slices.Contains(cfg.MaskFiles, "/srv/secret") || slices.Contains(cfg.MaskDirs, "/srv/vault") {
		t.Fatalf("settings mount overrides reached config: %+v", cfg)
	}
	if !slices.Equal(cfg.WritableRoots, []string{filepath.Join(home, "Projects"), filepath.Join(home, ".cache")}) {
		t.Fatalf("default writable roots changed: %q", cfg.WritableRoots)
	}
}

func TestResolveUnreadableSettingIsUnset(t *testing.T) {
	home := mkdir(t, filepath.Join(t.TempDir(), "home"))
	t.Setenv("HOME", home)
	t.Setenv(EnvMode, "")
	t.Setenv(EnvBwrap, "")
	unreadable := func(string, string) (any, error) { return nil, errors.New("database is locked") }
	if cfg, err := Resolve(unreadable, os.Getenv); err != nil || cfg.Mode != ModeOff {
		t.Fatalf("unreadable settings must read as gated off mode: %+v %v", cfg, err)
	}
	t.Setenv(EnvMode, "bwrap")
	if cfg, err := Resolve(unreadable, os.Getenv); err != nil || cfg.Mode != ModeBwrap {
		t.Fatalf("env bwrap must not read failing settings: %+v %v", cfg, err)
	}
	t.Setenv(EnvMode, "off")
	if cfg, err := Resolve(unreadable, os.Getenv); err != nil || cfg.Mode != ModeOff {
		t.Fatalf("explicit env off must stay off without settings read: %+v %v", cfg, err)
	}
}

func dockerMasks(creds ...string) []string {
	files := []string{"/run/docker.sock"}
	runPhys, _ := filepath.EvalSymlinks("/run")
	varRunPhys, varErr := filepath.EvalSymlinks("/var/run")
	if varErr != nil || filepath.Clean(varRunPhys) != filepath.Clean(runPhys) {
		files = append(files, "/var/run/docker.sock")
	}
	return append(files, creds...)
}

func TestDefaultConfig(t *testing.T) {
	home := mkdir(t, filepath.Join(t.TempDir(), "home"))
	t.Setenv("ALMA_DATA_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	qwenpawDir := filepath.Join(home, ".qwenpaw")
	qwenpaw := filepath.Join(qwenpawDir, "workspaces", "default")
	wantMasks := dockerMasks(
		filepath.Join(qwenpaw, "credentials.yaml"), filepath.Join(qwenpaw, "agent.json"),
		filepath.Join(qwenpawDir, "config.json"), filepath.Join(qwenpawDir, "nm-bridge.json"),
		filepath.Join(qwenpawDir, "credentials.yaml"), filepath.Join(qwenpawDir, "agent.json"),
	)
	for _, d := range []string{filepath.Join(home, ".local", "share", "alma"), filepath.Join(home, ".config", "alma")} {
		wantMasks = append(wantMasks, filepath.Join(d, "tool-cookies.json"), filepath.Join(d, "chat_threads.db"), filepath.Join(d, "chat_threads.db-wal"), filepath.Join(d, "chat_threads.db-shm"))
	}
	cfg := DefaultConfig(ModeBwrap, home)
	if cfg.BwrapPath != DefaultBwrapPath ||
		!slices.Equal(cfg.WritableRoots, []string{filepath.Join(home, "Projects"), filepath.Join(home, ".cache")}) ||
		!slices.Equal(cfg.ReadOnlyPaths, []string{
			filepath.Join(home, ".ssh"), filepath.Join(home, ".config", "gh"),
			filepath.Join(qwenpaw, "bilibili", "agentresearch", ".ovkey"), filepath.Join(qwenpaw, "bilibili", ".ovkey"),
		}) ||
		!slices.Equal(cfg.MaskFiles, wantMasks) ||
		!slices.Equal(cfg.MaskDirs, []string{
			filepath.Join(home, ".gnupg"), filepath.Join(home, ".aws"), filepath.Join(home, ".openclaw"),
			filepath.Join(home, ".openviking"), filepath.Join(home, ".local", "share", "keyrings"), filepath.Join(home, ".qwenpaw.secret"),
		}) {
		t.Fatalf("defaults: %+v", cfg)
	}
	bili := mkdir(t, filepath.Join(home, ".qwenpaw", "workspaces", "default", "bilibili"))
	if cfg := DefaultConfig(ModeBwrap, home); !slices.Contains(cfg.WritableRoots, bili) {
		t.Fatalf("the bilibili data root is writable when it exists: %q", cfg.WritableRoots)
	}
	if cfg := DefaultConfig(ModeOff, home); cfg.Mode != ModeOff {
		t.Fatalf("off: %+v", cfg)
	}
}

func TestSandboxEchoOverheadProbe(t *testing.T) {
	if os.Getenv("U2_PERF_PROBE") != "1" {
		t.Skip("set U2_PERF_PROBE=1 to measure")
	}
	bwrap := realBwrap(t)
	scratch := mkdir(t, "/tmp/u2-scratch-perf-"+fmt.Sprint(os.Getpid()))
	t.Cleanup(func() { os.RemoveAll(scratch) })
	home, _ := os.UserHomeDir()
	cfg := DefaultConfig(ModeBwrap, home)
	cfg.BwrapPath = bwrap
	in := WrapInput{Shell: "/bin/bash", ShellArgs: []string{"-c", "echo ok"}, ScratchDir: scratch, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + home}}
	file, args, _, err := Wrap(cfg, in)
	if err != nil {
		t.Fatal(err)
	}
	plain := []string{"/bin/bash", "-c", "echo ok"}
	boxed := append([]string{file}, args...)
	if os.Getenv("U2_PERF_PRINT_ARGV") == "1" {
		raw, _ := json.Marshal(map[string]any{"bare": plain, "boxed": boxed, "env": OuterEnv(home)})
		fmt.Println("U2PERF-ARGV " + string(raw))
		return
	}
	mounts := 0
	for _, a := range args {
		if a == "--bind" || a == "--ro-bind" || a == "--tmpfs" || a == "--proc" || a == "--dev" {
			mounts++
		}
	}
	errCount := 0
	timeit := func(argv []string) float64 {
		start := time.Now()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = OuterEnv(home)
		out, err := cmd.CombinedOutput()
		ms := float64(time.Since(start).Nanoseconds()) / 1e6
		if err != nil || string(out) != "ok\n" {
			errCount++
		}
		return ms
	}
	warm, n := 5, 30
	if v, err := strconv.Atoi(os.Getenv("U2_PERF_N")); err == nil && v > 0 {
		n = v
	}
	for i := 0; i < warm; i++ {
		timeit(plain)
		timeit(boxed)
	}
	var bare, box []float64
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			bare = append(bare, timeit(plain))
			box = append(box, timeit(boxed))
		} else {
			box = append(box, timeit(boxed))
			bare = append(bare, timeit(plain))
		}
	}
	median := func(v []float64) float64 {
		s := slices.Clone(v)
		slices.Sort(s)
		if len(s)%2 == 1 {
			return s[len(s)/2]
		}
		return (s[len(s)/2-1] + s[len(s)/2]) / 2
	}
	p95 := func(v []float64) float64 {
		s := slices.Clone(v)
		slices.Sort(s)
		return s[(95*len(s)+99)/100-1]
	}
	minMax := func(v []float64) (float64, float64) {
		s := slices.Clone(v)
		slices.Sort(s)
		return s[0], s[len(s)-1]
	}
	var diffs []float64
	for i := range bare {
		diffs = append(diffs, box[i]-bare[i])
	}
	bMin, bMax := minMax(bare)
	sMin, sMax := minMax(box)
	dMin, dMax := minMax(diffs)
	summary := map[string]any{
		"n": n, "warmup": warm, "errors": errCount, "mounts": mounts,
		"bare_median": median(bare), "bare_p95": p95(bare), "bare_min": bMin, "bare_max": bMax,
		"box_median": median(box), "box_p95": p95(box), "box_min": sMin, "box_max": sMax,
		"paired_diff_median": median(diffs), "paired_diff_min": dMin, "paired_diff_max": dMax,
		"median_of_medians_diff": median(box) - median(bare),
	}
	raw, _ := json.Marshal(summary)
	fmt.Println("U2PERF-JSON " + string(raw))
	fmt.Printf("U2 perf: bare echo median %.3f ms p95 %.3f ms; sandboxed echo median %.3f ms p95 %.3f ms; paired diff median %.3f ms (n=%d, warmup=%d, errors=%d)\n",
		median(bare), p95(bare), median(box), p95(box), median(diffs), n, warm, errCount)
	if errCount > 0 {
		t.Fatalf("%d runs errored or returned wrong output", errCount)
	}
	if d := median(diffs); d > 80 {
		t.Fatalf("sandbox adds %.3f ms median, budget 80 ms", d)
	}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func TestHerdrWrapperScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bwrap wrapper is Linux-only")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "sandbox", "alma-sandbox-shell.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/bash", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v %s", err, out)
	}
	if st, err := os.Stat(script); err != nil || st.Mode().Perm()&0o111 != 0o111 {
		t.Fatalf("the script is not executable: %v %v", st, err)
	}
	runScript := func(env map[string]string, args ...string) result {
		t.Helper()
		cmd := exec.Command(script, args...)
		cmd.Env = envList(env)
		cmd.Dir = env["PWD"]
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		code := exitCode(cmd.Run())
		return result{stdout.String(), stderr.String(), code}
	}

	sentinel := filepath.Join(t.TempDir(), "sentinel")
	env := map[string]string{"PATH": "/usr/bin:/bin", "HOME": t.TempDir(), "ALMA_SANDBOX_BWRAP": filepath.Join(t.TempDir(), "no", "bwrap")}
	r := runScript(env, "/bin/sh", "-c", "touch '"+sentinel+"'")
	if r.code != 127 || hasPath(sentinel) || !strings.Contains(r.stderr, "bwrap") {
		t.Fatalf("missing bwrap: code=%d out=%q err=%q sentinel=%v", r.code, r.stdout, r.stderr, hasPath(sentinel))
	}

	base := outsideTmp(t, "u2-herdr-*")
	home := mkdir(t, filepath.Join(base, "home dir"))
	cwd := mkdir(t, filepath.Join(home, "pane cwd"))
	scratch := mkdir(t, filepath.Join(base, "scratch"))
	writeFile(t, filepath.Join(home, ".qwenpaw", "workspaces", "default", "credentials.yaml"), "x")
	mkdir(t, filepath.Join(home, ".gnupg"))
	mkdir(t, filepath.Join(home, "Projects"))
	recorded := filepath.Join(base, "argv.txt")
	bwrap := writeFile(t, filepath.Join(base, "bin dir", "bwrap"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+recorded+"'\n")
	if err := os.Chmod(bwrap, 0o755); err != nil {
		t.Fatal(err)
	}
	env = map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": home, "TERM": "xterm-256color", "SHELL": "/bin/bash",
		"ALMA_SANDBOX_BWRAP": bwrap, "ALMA_SANDBOX_SCRATCH": scratch, "PWD": cwd,
	}
	if r := runScript(env, "/bin/bash", "--login"); r.code != 0 {
		t.Fatalf("stand-in bwrap: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	lines, err := os.ReadFile(recorded)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(lines), "\n"), "\n")
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	_, want, _, err := Wrap(DefaultConfig(ModeBwrap, home), WrapInput{
		Shell: "/bin/bash", ShellArgs: []string{"--login"}, CWD: cwd, ScratchDir: scratch,
		Env: []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TERM=xterm-256color", "SHELL=/bin/bash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the script's bwrap argv differs from Wrap's\nscript: %q\nWrap:   %q", got, want)
	}
	if tail := got[len(got)-3:]; !slices.Equal(tail, []string{"--", "/bin/bash", "--login"}) {
		t.Fatalf("the shell and its arguments go after -- once: %q", tail)
	}

	realBwrap(t)
	env = map[string]string{"PATH": "/usr/bin:/bin", "HOME": home, "ALMA_SANDBOX_BWRAP": DefaultBwrapPath, "PWD": cwd}
	target := filepath.Join(home, "ro.txt")
	if r := runScript(env, "/bin/sh", "-c", "echo x > '"+target+"'"); r.code == 0 || hasPath(target) {
		t.Fatalf("a write outside the writable roots succeeded through the script: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if r := runScript(env, "/bin/sh", "-c", "echo in-sandbox && echo ok > '"+filepath.Join(home, "Projects", "w.txt")+"'"); r.code != 0 || r.stdout != "in-sandbox\n" {
		t.Fatalf("the sandboxed shell did not run: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
}
