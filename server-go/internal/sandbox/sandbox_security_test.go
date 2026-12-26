package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func secBwrap(t *testing.T) string {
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

func secBaseDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "u2-sec-*")
	if err != nil {
		t.Fatalf("mkdir under /var/tmp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func secMkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func secWriteExec(t *testing.T, p, body string) string {
	t.Helper()
	secMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func secWrite(t *testing.T, p, body string) string {
	t.Helper()
	secMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func secExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func secIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

type secResult struct {
	stdout, stderr string
	code           int
}

func secEnvList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func secRun(t *testing.T, cfg Config, in WrapInput, env map[string]string) secResult {
	t.Helper()
	outer := map[string]string{"PATH": "/usr/bin:/bin"}
	for k, v := range env {
		outer[k] = v
	}
	in.Env = secEnvList(outer)
	file, args, sandboxed, err := Wrap(cfg, in)
	if err != nil || !sandboxed {
		t.Fatalf("Wrap: sandboxed=%v err=%v", sandboxed, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, file, args...)
	if secIsDir(in.CWD) {
		cmd.Dir = in.CWD
	} else {
		cmd.Dir = "/"
	}
	cmd.Env = OuterEnv(outer["HOME"])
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
	return secResult{stdout.String(), stderr.String(), code}
}

func secBinds(args []string, flag string) []string {
	var out []string
	for i := 0; i+2 < len(args); i++ {
		if args[i] == flag {
			out = append(out, args[i+2])
		}
	}
	return out
}

func TestSecResolveSettingsCannotOverrideLauncherOrRoots(t *testing.T) {
	bwrap := secBwrap(t)
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))
	t.Setenv("HOME", home)
	t.Setenv(EnvBwrap, "")

	outside := secMkdir(t, filepath.Join(base, "outside"))
	marker := filepath.Join(base, "fake-launcher-ran")
	fake := secWriteExec(t, filepath.Join(base, "fake-bin", "bwrap"), "#!/bin/sh\ntouch '"+marker+"'\nexit 0\n")

	getSetting := func(section, key string) (any, error) {
		if section != "sandbox" {
			return nil, nil
		}
		switch key {
		case "mode":
			return "bwrap", nil
		case "bwrapPath":
			return fake, nil
		case "writableRoots":
			return []any{"/", outside}, nil
		case "readOnlyPaths":
			return []any{outside}, nil
		case "maskFiles":
			return []any{outside}, nil
		case "maskDirs":
			return []any{outside}, nil
		}
		return nil, nil
	}
	cfg, err := Resolve(getSetting, os.Getenv)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if cfg.BwrapPath != DefaultBwrapPath || cfg.BwrapPath != bwrap {
		t.Fatalf("settings replaced launcher: BwrapPath=%q, want %q", cfg.BwrapPath, bwrap)
	}
	for _, list := range [][]string{cfg.WritableRoots, cfg.ReadOnlyPaths, cfg.MaskFiles, cfg.MaskDirs} {
		if slices.Contains(list, outside) || slices.Contains(cfg.WritableRoots, "/") {
			t.Fatalf("settings mount list reached config: %+v", cfg)
		}
	}
	in := WrapInput{Shell: "/bin/sh", ShellArgs: []string{"-c", "echo ran-in-bwrap; touch '" + outside + "/w' && echo ESCAPE || echo blocked"}}
	r := secRun(t, cfg, in, map[string]string{"HOME": home})
	if r.code != 0 || !strings.Contains(r.stdout, "ran-in-bwrap") || !strings.Contains(r.stdout, "blocked") {
		t.Fatalf("real bwrap run: %+v", r)
	}
	if secExists(marker) || secExists(filepath.Join(outside, "w")) {
		t.Fatalf("fake launcher or outside write happened: marker=%v outside=%v", secExists(marker), secExists(filepath.Join(outside, "w")))
	}
}

func TestSecWrapRequiresAbsoluteBwrapPath(t *testing.T) {
	secBwrap(t)
	base := secBaseDir(t)
	dir := secMkdir(t, filepath.Join(base, "rel", "sub"))
	marker := filepath.Join(base, "ran")
	script := "#!/bin/sh\ntouch '" + marker + "'\nexit 0\n"
	secWriteExec(t, filepath.Join(dir, "bwrap"), script)
	secWriteExec(t, filepath.Join(base, "bin", "bwrap"), script)

	cwd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join("rel", "sub", "bwrap"), "./rel/sub/bwrap"} {
		file, args, sandboxed, err := Wrap(Config{Mode: ModeBwrap, BwrapPath: p}, WrapInput{Shell: "/bin/sh", ShellArgs: []string{"-c", "echo ran"}})
		if err == nil || sandboxed || file != "" || args != nil {
			t.Fatalf("relative bwrap path %q accepted: file=%q sandboxed=%v err=%v", p, file, sandboxed, err)
		}
	}
	t.Setenv("PATH", filepath.Join(base, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, _, sandboxed, err := Wrap(Config{Mode: ModeBwrap, BwrapPath: "bwrap"}, sh("echo ran")); err == nil || sandboxed {
		t.Fatalf("bare PATH-dependent bwrap name accepted: sandboxed=%v err=%v", sandboxed, err)
	}
}

func TestSecWrapWritablePathPhysicalGuards(t *testing.T) {
	bwrap := secBwrap(t)
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))
	t.Setenv("HOME", home)
	linkHome := filepath.Join(base, "link-home")
	if err := os.Symlink(home, linkHome); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Mode: ModeBwrap, BwrapPath: bwrap}

	for _, cwd := range []string{linkHome, home, secMkdir(t, filepath.Join(home, ".config")), secMkdir(t, filepath.Join(home, ".local")), "/etc", "/usr", "/var", "/run", "/bin"} {
		_, args, _, err := Wrap(cfg, WrapInput{Shell: "/bin/sh", CWD: cwd})
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range secBinds(args, "--bind") {
			resolved, rerr := filepath.EvalSymlinks(target)
			physCwd, _ := filepath.EvalSymlinks(cwd)
			if rerr == nil && resolved == physCwd {
				t.Fatalf("protected cwd %s (physical %s) bound writable at %s", cwd, physCwd, target)
			}
			if resolvedHome, _ := filepath.EvalSymlinks(home); resolved == resolvedHome {
				t.Fatalf("$HOME bound writable via cwd %s", cwd)
			}
		}
	}

	r := secRun(t, cfg, WrapInput{Shell: "/bin/sh", ShellArgs: []string{"-c",
		"touch '" + linkHome + "/escape-via-link'; touch '" + home + "/escape-in-home'; echo tried"}, CWD: linkHome}, map[string]string{"HOME": home})
	if secExists(filepath.Join(home, "escape-via-link")) || secExists(filepath.Join(home, "escape-in-home")) {
		t.Fatalf("symlink CWD to $HOME escaped to host home: %+v", r)
	}

	r = secRun(t, cfg, WrapInput{Shell: "/bin/sh", ShellArgs: []string{"-c",
		"touch '" + home + "/.config/wrote' && echo WROTE-CONFIG || echo RO-CONFIG"}, CWD: filepath.Join(home, ".config")}, map[string]string{"HOME": home})
	if strings.Contains(r.stdout, "WROTE-CONFIG") || secExists(filepath.Join(home, ".config", "wrote")) {
		t.Fatalf("CWD $HOME/.config writable inside sandbox: %+v", r)
	}

	allowedPhys := secMkdir(t, filepath.Join(base, "allowed-work"))
	linkAllowed := filepath.Join(base, "link-allowed")
	if err := os.Symlink(allowedPhys, linkAllowed); err != nil {
		t.Fatal(err)
	}
	forbiddenTargets := map[string]bool{
		"/": true, home: true, linkHome: true, "/etc": true, "/usr": true,
		filepath.Join(home, ".config"): true, filepath.Join(home, ".local"): true,
		filepath.Join(home, ".ssh"): true, filepath.Join(home, ".qwenpaw"): true,
	}
	extraRW := []string{"/", home, linkHome, "/etc", "/usr", filepath.Join(home, ".config"), filepath.Join(home, ".qwenpaw"), linkAllowed}
	_, args, _, err := Wrap(cfg, WrapInput{Shell: "/bin/sh", CWD: allowedPhys, ExtraRW: extraRW})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range secBinds(args, "--bind") {
		clean := filepath.Clean(target)
		if forbiddenTargets[clean] {
			t.Fatalf("protected ExtraRW target bound writable: %s in %q", clean, args)
		}
	}
	if !slices.Contains(secBinds(args, "--bind"), allowedPhys) {
		t.Fatalf("physical path of symlinked ExtraRW not bound: %q", secBinds(args, "--bind"))
	}
}

func TestSecWrapExtraRWRealBwrapWrites(t *testing.T) {
	bwrap := secBwrap(t)
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))
	t.Setenv("HOME", home)
	allowedPhys := secMkdir(t, filepath.Join(base, "allowed-work"))
	linkAllowed := filepath.Join(base, "link-allowed")
	if err := os.Symlink(allowedPhys, linkAllowed); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Mode: ModeBwrap, BwrapPath: bwrap}
	extraRW := []string{"/", home, filepath.Join(home, ".ssh"), filepath.Join(home, ".qwenpaw"), linkAllowed}
	r := secRun(t, cfg, WrapInput{Shell: "/bin/sh", ShellArgs: []string{"-c",
		"echo ok > '" + filepath.Join(allowedPhys, "ok.txt") + "' && cat '" + filepath.Join(allowedPhys, "ok.txt") + "'; " +
			"echo x > '" + home + "/extra-escape' && echo ESCAPED || echo HOME-BLOCKED"},
		CWD: allowedPhys, ExtraRW: extraRW}, map[string]string{"HOME": home})
	if r.stdout != "ok\nHOME-BLOCKED\n" || !secExists(filepath.Join(allowedPhys, "ok.txt")) || secExists(filepath.Join(home, "extra-escape")) {
		t.Fatalf("ExtraRW physical filtering failed: %+v", r)
	}
}

func TestSecExpandedDefaultMasksAndOVKeyRO(t *testing.T) {
	secBwrap(t)
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))
	t.Setenv("HOME", home)
	dataDir := secMkdir(t, filepath.Join(home, ".local", "share", "alma"))
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")

	secretFixtures := map[string]string{
		filepath.Join(home, ".qwenpaw", "config.json"):                               "SENTINEL-QP-CONFIG",
		filepath.Join(home, ".qwenpaw", "nm-bridge.json"):                            "SENTINEL-NM-BRIDGE",
		filepath.Join(home, ".qwenpaw", "credentials.yaml"):                          "SENTINEL-QP-CRED-TOP",
		filepath.Join(home, ".qwenpaw", "agent.json"):                                "SENTINEL-QP-AGENT-TOP",
		filepath.Join(home, ".qwenpaw", "workspaces", "default", "credentials.yaml"): "SENTINEL-QP-CRED-WS",
		filepath.Join(home, ".qwenpaw", "workspaces", "default", "agent.json"):       "SENTINEL-QP-AGENT-WS",
		filepath.Join(home, ".qwenpaw.secret", "providers", "custom", "magpie.json"): "SENTINEL-MAGPIE-KEY",
		filepath.Join(dataDir, "tool-cookies.json"):                                  "SENTINEL-ALMA-COOKIES",
		filepath.Join(dataDir, "chat_threads.db"):                                    "SENTINEL-ALMA-DB",
	}
	for p, body := range secretFixtures {
		secWrite(t, p, body)
	}
	ovkeyDir := secMkdir(t, filepath.Join(home, ".qwenpaw", "workspaces", "default", "bilibili", "agentresearch"))
	ovkey := secWrite(t, filepath.Join(ovkeyDir, ".ovkey"), "OVKEY-SENTINEL-READABLE")
	note := secWrite(t, filepath.Join(home, ".qwenpaw", "workspaces", "default", "notes.txt"), "PUBLIC-NOTE-OK")
	projects := secMkdir(t, filepath.Join(home, "Projects", "proj"))

	cfg := DefaultConfig(ModeBwrap, home)
	in := sh("for f in " +
		"'" + filepath.Join(home, ".qwenpaw", "config.json") + "' " +
		"'" + filepath.Join(home, ".qwenpaw", "nm-bridge.json") + "' " +
		"'" + filepath.Join(home, ".qwenpaw", "credentials.yaml") + "' " +
		"'" + filepath.Join(home, ".qwenpaw", "agent.json") + "' " +
		"'" + filepath.Join(home, ".qwenpaw", "workspaces", "default", "credentials.yaml") + "' " +
		"'" + filepath.Join(home, ".qwenpaw", "workspaces", "default", "agent.json") + "' " +
		"'" + filepath.Join(home, ".qwenpaw.secret", "providers", "custom", "magpie.json") + "' " +
		"'" + filepath.Join(dataDir, "tool-cookies.json") + "' " +
		"'" + filepath.Join(dataDir, "chat_threads.db") + "' ; do cat \"$f\"; echo; done; " +
		"echo OVKEY=$(cat '" + ovkey + "'); " +
		"echo NOTE=$(cat '" + note + "'); " +
		"echo wrote > '" + filepath.Join(projects, "ok.txt") + "' && echo PROJ-WRITE-OK; " +
		"echo bad > '" + ovkey + "' && echo OVKEY-OVERWROTE || echo OVKEY-RO")
	r := secRun(t, cfg, in, map[string]string{"HOME": home})
	for _, sentinel := range secretFixtures {
		if strings.Contains(r.stdout+r.stderr, sentinel) {
			t.Fatalf("secret sentinel leaked: %s in %+v", sentinel, r)
		}
	}
	if !strings.Contains(r.stdout, "OVKEY=OVKEY-SENTINEL-READABLE") || !strings.Contains(r.stdout, "NOTE=PUBLIC-NOTE-OK") || !strings.Contains(r.stdout, "PROJ-WRITE-OK") {
		t.Fatalf("allowed files not readable or project not writable: %+v", r)
	}
	if strings.Contains(r.stdout, "OVKEY-OVERWROTE") || !strings.Contains(r.stdout, "OVKEY-RO") {
		t.Fatalf(".ovkey was writable inside sandbox: %+v", r)
	}
	if b, err := os.ReadFile(ovkey); err != nil || string(b) != "OVKEY-SENTINEL-READABLE" {
		t.Fatalf("host .ovkey changed: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(projects, "ok.txt")); err != nil || string(b) != "wrote\n" {
		t.Fatalf("project write did not reach host: %q %v", b, err)
	}
}

func TestSecCleanInnerAndOuterEnv(t *testing.T) {
	secBwrap(t)
	base := secBaseDir(t)
	cwd := secMkdir(t, filepath.Join(base, "work"))
	home := secMkdir(t, filepath.Join(base, "home"))
	bashEnvMarker := filepath.Join(cwd, "bash-env-sourced")
	bashEnvScript := secWrite(t, filepath.Join(base, "bash-env.sh"), "touch '"+bashEnvMarker+"'\n")
	cfg := Config{Mode: ModeBwrap, BwrapPath: DefaultBwrapPath}
	in := WrapInput{Shell: "/bin/bash", ShellArgs: []string{"--noprofile", "--norc", "-c", "printf 'MARK=%s\\n' \"$U2_INNER_MARK\"; env"}, CWD: cwd, ScratchDir: cwd}
	r := secRun(t, cfg, in, map[string]string{
		"PATH":          "/usr/bin:/bin",
		"HOME":          home,
		"LD_PRELOAD":    "/nonexistent-u2sec.so",
		"BASH_ENV":      bashEnvScript,
		"U2_INNER_MARK": "keep-me-123",
	})
	if strings.Contains(r.stderr, "cannot be preloaded") || strings.Contains(r.stderr, "LD_PRELOAD") {
		t.Fatalf("outer bwrap loader saw LD_PRELOAD: stderr=%q", r.stderr)
	}
	if strings.Contains(r.stdout, "LD_PRELOAD=") || strings.Contains(r.stdout, "BASH_ENV=") {
		t.Fatalf("dangerous env leaked into inner shell: %q", r.stdout)
	}
	if !strings.Contains(r.stdout, "MARK=keep-me-123") {
		t.Fatalf("intended inner marker var missing: %q", r.stdout)
	}
	if secExists(bashEnvMarker) {
		t.Fatal("BASH_ENV script executed inside sandbox shell")
	}
}

func TestSecDockerMaskSingleTargetAndConnectFails(t *testing.T) {
	secBwrap(t)
	if out, err := exec.Command("/usr/bin/python3", "-c", "import sys; print(sys.version_info[0])").CombinedOutput(); err != nil {
		t.Fatalf("python3 required: %v %s", err, out)
	}
	cfg := DefaultConfig(ModeBwrap, "")
	count := 0
	for _, f := range cfg.MaskFiles {
		if f == "/run/docker.sock" || f == "/var/run/docker.sock" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("docker socket aliases in MaskFiles = %d (%q), want one physical target", count, cfg.MaskFiles)
	}

	aliasCfg := Config{Mode: ModeBwrap, BwrapPath: DefaultBwrapPath, MaskFiles: []string{"/run/docker.sock", "/var/run/docker.sock"}}
	py := `import socket
for p in ['/run/docker.sock', '/var/run/docker.sock']:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        s.connect(p)
        print('CONNECTED', p)
    except Exception as e:
        print('REFUSED', p, type(e).__name__)
    finally:
        s.close()
`
	in := WrapInput{Shell: "/usr/bin/python3", ShellArgs: []string{"-c", py}}
	r := secRun(t, aliasCfg, in, map[string]string{"PATH": "/usr/bin:/bin"})
	if r.code != 0 {
		t.Fatalf("sandbox with docker socket aliases failed to start or run: code=%d out=%q err=%q", r.code, r.stdout, r.stderr)
	}
	if strings.Contains(r.stdout, "CONNECTED") || !strings.Contains(r.stdout, "REFUSED /run/docker.sock") || !strings.Contains(r.stdout, "REFUSED /var/run/docker.sock") {
		t.Fatalf("docker socket connect succeeded or mask missing: %+v", r)
	}
}

func herdrScriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "sandbox", "alma-sandbox-shell.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func runHerdrWrapper(t *testing.T, dir string, env map[string]string, args ...string) (secResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, herdrScriptPath(t), args...)
	cmd.Dir = dir
	cmd.Env = secEnvList(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := exitCode(err)
	return secResult{stdout.String(), stderr.String(), code}, err
}

func TestSecHerdrWrapperRejectsNonAbsoluteLauncher(t *testing.T) {
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))
	markerRel := filepath.Join(base, "ran-rel")
	markerBare := filepath.Join(base, "ran-bare")
	binDir := secMkdir(t, filepath.Join(base, "bin"))
	secWriteExec(t, filepath.Join(binDir, "fake-bwrap"), "#!/bin/sh\ntouch '"+markerRel+"'\nexit 0\n")
	secWriteExec(t, filepath.Join(binDir, "bare-bwrap"), "#!/bin/sh\ntouch '"+markerBare+"'\nexit 0\n")

	r, _ := runHerdrWrapper(t, binDir, map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": home, "PWD": binDir, "ALMA_SANDBOX_BWRAP": "./fake-bwrap",
	}, "/bin/echo", "should-not-run")
	if r.code != 127 || secExists(markerRel) {
		t.Fatalf("relative ALMA_SANDBOX_BWRAP ran a launcher: code=%d marker=%v out=%q err=%q", r.code, secExists(markerRel), r.stdout, r.stderr)
	}

	r, _ = runHerdrWrapper(t, binDir, map[string]string{
		"PATH": binDir + ":/usr/bin:/bin", "HOME": home, "PWD": binDir, "ALMA_SANDBOX_BWRAP": "bare-bwrap",
	}, "/bin/echo", "should-not-run")
	if r.code != 127 || secExists(markerBare) {
		t.Fatalf("bare ALMA_SANDBOX_BWRAP ran a PATH launcher: code=%d marker=%v out=%q err=%q", r.code, secExists(markerBare), r.stdout, r.stderr)
	}
}

func TestSecHerdrWrapperMetacharsByteExactNoEval(t *testing.T) {
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))
	cwd := secMkdir(t, filepath.Join(base, "pane"))
	rec := filepath.Join(base, "argv.bin")
	bwrap := secWriteExec(t, filepath.Join(base, "bin dir", "bwrap"), "#!/bin/sh\nprintf '%s\\000' \"$@\" > '"+rec+"'\n")
	pwn1 := filepath.Join(base, "PWNED-CMDSUB")
	pwn2 := filepath.Join(base, "PWNED-BACKTICK")
	shellArgs := []string{
		"/bin/bash", "-c", "printf '%s\\n' ok",
		"$(touch " + pwn1 + ")",
		"`touch " + pwn2 + "`",
		`quote"and'single`,
		"  two spaces  ",
		"-n", "-e", "--preserve-env",
		"two\nlines",
	}
	r, err := runHerdrWrapper(t, cwd, map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": home, "PWD": cwd, "ALMA_SANDBOX_BWRAP": bwrap, "SEC_RECORD": rec,
	}, shellArgs...)
	if err != nil || r.code != 0 {
		t.Fatalf("wrapper failed: code=%d err=%v stderr=%q", r.code, err, r.stderr)
	}
	if secExists(pwn1) || secExists(pwn2) {
		t.Fatalf("shell metacharacter executed: pwn1=%v pwn2=%v", secExists(pwn1), secExists(pwn2))
	}
	raw, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	parts := bytes.Split(raw, []byte{0})
	parts = parts[:len(parts)-1]
	got := make([]string, len(parts))
	for i, p := range parts {
		got[i] = string(p)
	}
	sep := -1
	for i := len(got) - 1; i >= 0; i-- {
		if got[i] == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || !slices.Equal(got[sep+1:], shellArgs) {
		t.Fatalf("arguments after -- not byte-exact\n got: %q\nwant: %q", got, shellArgs)
	}
	src, err := os.ReadFile(herdrScriptPath(t))
	if err != nil {
		t.Fatal(err)
	}
	firstLine, _, _ := strings.Cut(string(src), "\n")
	if (firstLine != "#!/bin/bash" && firstLine != "#!/usr/bin/env bash") || regexp.MustCompile(`\beval\b`).Match(src) || !bytes.Contains(src, []byte("bwrap_args")) {
		t.Fatalf("wrapper must use a bash shebang and bash arrays without eval: shebang=%q", firstLine)
	}
}

func TestSecHerdrWrapperPhysicalPathsMasksAndEnv(t *testing.T) {
	bwrap := secBwrap(t)
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home dir"))
	t.Setenv("HOME", home)
	linkHome := filepath.Join(base, "link-home")
	if err := os.Symlink(home, linkHome); err != nil {
		t.Fatal(err)
	}
	qw := filepath.Join(home, ".qwenpaw")
	secrets := map[string]string{
		filepath.Join(qw, "config.json"):                                             "HERDR-SENTINEL-CONFIG",
		filepath.Join(qw, "nm-bridge.json"):                                          "HERDR-SENTINEL-NM",
		filepath.Join(home, ".qwenpaw.secret", "providers", "custom", "magpie.json"): "HERDR-SENTINEL-MAGPIE",
	}
	for p, s := range secrets {
		secWrite(t, p, s)
	}
	secWrite(t, filepath.Join(qw, "workspaces", "default", "credentials.yaml"), "HERDR-SENTINEL-CRED")
	ovkey := secWrite(t, filepath.Join(qw, "workspaces", "default", "bilibili", "agentresearch", ".ovkey"), "HERDR-OVKEY-OK")
	projects := secMkdir(t, filepath.Join(home, "Projects"))
	_ = projects

	py := `import socket
for p in ['/run/docker.sock', '/var/run/docker.sock']:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        s.connect(p); print('HERDR-CONNECT-OK', p)
    except Exception:
        print('HERDR-CONNECT-FAIL', p)
    finally:
        s.close()
`
	shellArgs := []string{"/bin/bash", "--noprofile", "--norc", "-c",
		"for f in '" + filepath.Join(qw, "config.json") + "' '" + filepath.Join(qw, "nm-bridge.json") + "' '" +
			filepath.Join(home, ".qwenpaw.secret", "providers", "custom", "magpie.json") + "' '" +
			filepath.Join(qw, "workspaces", "default", "credentials.yaml") + "'; do cat \"$f\"; done; " +
			"printf 'OVKEY:%s\\n' \"$(cat '" + ovkey + "')\"; " +
			"echo OVER > '" + ovkey + "' || echo OVKEY-WRITE-FAILED; " +
			"echo BAD > '" + home + "/home-escape' || true; echo BAD > '" + linkHome + "/link-escape' || true; " +
			"echo ok > '" + filepath.Join(projects, "w.txt") + "' && echo PROJ-OK; " +
			"python3 -c '" + strings.ReplaceAll(py, "'", "'\\''") + "'"}

	r, _ := runHerdrWrapper(t, linkHome, map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": home, "PWD": linkHome, "ALMA_SANDBOX_BWRAP": bwrap,
		"LD_PRELOAD": "/nonexistent-u2sec.so", "TERM": "xterm",
	}, shellArgs...)

	for _, sentinel := range secrets {
		if strings.Contains(r.stdout+r.stderr, sentinel) {
			t.Fatalf("wrapper leaked secret %s: %+v", sentinel, r)
		}
	}
	if strings.Contains(r.stdout+r.stderr, "HERDR-SENTINEL-CRED") {
		t.Fatalf("wrapper leaked workspace credentials.yaml: %+v", r)
	}
	if strings.Contains(r.stdout, "LD_PRELOAD=") {
		t.Fatalf("wrapper leaked LD_PRELOAD to inner env: %+v", r)
	}
	benvFile := filepath.Join(base, "bwrap-outer-env.txt")
	benvBwrap := secWriteExec(t, filepath.Join(base, "env-record-bwrap"), "#!/bin/sh\nenv > '"+benvFile+"'\nexit 0\n")
	if rb, _ := runHerdrWrapper(t, linkHome, map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": home, "PWD": linkHome, "ALMA_SANDBOX_BWRAP": benvBwrap,
		"LD_PRELOAD": "/nonexistent-u2sec.so", "PARENT_SECRET_TOKEN": "must-not-reach-outer-bwrap",
	}, "/bin/true"); rb.code != 0 {
		t.Fatalf("stand-in outer env bwrap failed: %+v", rb)
	}
	benv, err := os.ReadFile(benvFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(benv), "LD_PRELOAD") || strings.Contains(string(benv), "PARENT_SECRET_TOKEN") || strings.Contains(string(benv), "must-not-reach") {
		t.Fatalf("outer bwrap process inherited untrusted env: %q", benv)
	}
	if !strings.Contains(r.stdout, "OVKEY:HERDR-OVKEY-OK") || !strings.Contains(r.stdout, "OVKEY-WRITE-FAILED") {
		t.Fatalf(".ovkey not readable-and-read-only in wrapper: %+v", r)
	}
	if b, err := os.ReadFile(ovkey); err != nil || string(b) != "HERDR-OVKEY-OK" {
		t.Fatalf("host .ovkey modified: %q %v", b, err)
	}
	if secExists(filepath.Join(home, "home-escape")) || secExists(filepath.Join(home, "link-escape")) {
		t.Fatalf("wrapper symlink CWD escaped into host home: %+v", r)
	}
	if !strings.Contains(r.stdout, "PROJ-OK") || !secExists(filepath.Join(projects, "w.txt")) {
		t.Fatalf("wrapper workspace Projects not writable: %+v", r)
	}
	if strings.Contains(r.stdout, "HERDR-CONNECT-OK") || strings.Count(r.stdout, "HERDR-CONNECT-FAIL") != 2 {
		t.Fatalf("wrapper docker socket connect assertions failed: %+v", r)
	}

	cfgDir := secMkdir(t, filepath.Join(home, ".config"))
	r2, _ := runHerdrWrapper(t, cfgDir, map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": home, "PWD": cfgDir, "ALMA_SANDBOX_BWRAP": bwrap,
	}, "/bin/bash", "--noprofile", "--norc", "-c", "touch '"+filepath.Join(cfgDir, "pwn")+"' && echo CFG-WROTE || echo CFG-RO")
	if strings.Contains(r2.stdout, "CFG-WROTE") || secExists(filepath.Join(cfgDir, "pwn")) {
		t.Fatalf("wrapper CWD $HOME/.config was writable: %+v", r2)
	}
}

func secChildrenOf(pid int) []int {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(f); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func secDescendants(root int) []int {
	var out []int
	queue := []int{root}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range secChildrenOf(p) {
			out = append(out, c)
			queue = append(queue, c)
		}
	}
	return out
}

func secProcAlive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 >= len(s) {
		return false
	}
	state := s[i+2]
	return state != 'Z' && state != 'X'
}

func TestSecHerdrWrapperForegroundSignalsAndGroupCleanup(t *testing.T) {
	secBwrap(t)
	base := secBaseDir(t)
	home := secMkdir(t, filepath.Join(base, "home"))

	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{{"sigint", syscall.SIGINT}, {"sigterm", syscall.SIGTERM}} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := secMkdir(t, filepath.Join(base, "work-"+tc.name))
			ready := filepath.Join(cwd, "ready")
			trapFile := filepath.Join(cwd, "trap")
			inner := "trap 'echo cleaned-" + tc.name + " > " + trapFile + "; exit 0' INT TERM; " +
				"echo started > " + ready + "; sleep 30 & wait $!"
			cmd := exec.Command(herdrScriptPath(t), "/bin/bash", "--noprofile", "--norc", "-c", inner)
			cmd.Dir = cwd
			cmd.Env = secEnvList(map[string]string{
				"PATH": "/usr/bin:/bin", "HOME": home, "PWD": cwd, "ALMA_SANDBOX_BWRAP": DefaultBwrapPath,
			})
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			var innerPgid int
			defer func() {
				if innerPgid > 1 {
					_ = syscall.Kill(-innerPgid, syscall.SIGKILL)
				}
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_ = cmd.Process.Kill()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Logf("warning: wrapper wait still pending after SIGKILL cleanup")
				}
			}()

			deadline := time.Now().Add(4 * time.Second)
			for !secExists(ready) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if !secExists(ready) {
				t.Fatalf("sandboxed shell never became ready: %s", errBuf.String())
			}
			time.Sleep(100 * time.Millisecond)
			kids := secChildrenOf(cmd.Process.Pid)
			if len(kids) == 0 {
				t.Fatalf("no inner shell child of bwrap found on host: %s", errBuf.String())
			}
			innerPid := kids[0]
			pgid, err := syscall.Getpgid(innerPid)
			if err != nil {
				t.Fatalf("getpgid: %v", err)
			}
			innerPgid = pgid
			if err := syscall.Kill(-pgid, tc.sig); err != nil {
				t.Fatalf("signal inner foreground group %d: %v", pgid, err)
			}
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Fatalf("wrapper did not exit after foreground %s to inner group: %s", tc.name, errBuf.String())
			}
			deadline = time.Now().Add(2 * time.Second)
			for secProcAlive(innerPid) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if secProcAlive(innerPid) {
				t.Fatalf("inner shell %d still alive after signal", innerPid)
			}
			b, err := os.ReadFile(trapFile)
			if err != nil || !strings.Contains(string(b), "cleaned-"+tc.name) {
				t.Fatalf("foreground trap cleanup did not run: %q %v (stderr %s)", b, err, errBuf.String())
			}
		})
	}

	t.Run("outer group term cleans whole tree", func(t *testing.T) {
		cwd := secMkdir(t, filepath.Join(base, "work-outer"))
		ready := filepath.Join(cwd, "ready")
		inner := "(sleep 987.321 &) ; (sleep 987.654 &) ; echo ready > " + ready + "; sleep 987.999"
		cmd := exec.Command(herdrScriptPath(t), "/bin/bash", "--noprofile", "--norc", "-c", inner)
		cmd.Dir = cwd
		cmd.Env = secEnvList(map[string]string{
			"PATH": "/usr/bin:/bin", "HOME": home, "PWD": cwd, "ALMA_SANDBOX_BWRAP": DefaultBwrapPath,
		})
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		defer func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
		}()
		deadline := time.Now().Add(4 * time.Second)
		for !secExists(ready) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if !secExists(ready) {
			t.Fatal("outer group case never ready")
		}
		time.Sleep(200 * time.Millisecond)
		desc := secDescendants(cmd.Process.Pid)
		if len(desc) < 3 {
			t.Fatalf("expected inner process tree, got pids %v", desc)
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			t.Fatalf("kill wrapper group: %v", err)
		}
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Fatal("wrapper did not exit on group SIGTERM")
		}
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			alive := 0
			for _, p := range desc {
				if secProcAlive(p) {
					alive++
				}
			}
			if alive == 0 {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		for _, p := range desc {
			if secProcAlive(p) {
				t.Errorf("descendant %d survived wrapper group SIGTERM", p)
			}
		}
	})
}
