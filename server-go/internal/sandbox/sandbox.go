// Package sandbox runs a local shell command inside bwrap.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

type Mode string

const (
	ModeOff   Mode = "off"
	ModeBwrap Mode = "bwrap"
)

const (
	EnvMode          = "ALMA_SANDBOX_MODE"
	EnvBwrap         = "ALMA_SANDBOX_BWRAP"
	DefaultBwrapPath = "/usr/bin/bwrap"
)

type Config struct {
	Mode          Mode
	BwrapPath     string // default DefaultBwrapPath
	WritableRoots []string
	ReadOnlyPaths []string
	MaskFiles     []string
	MaskDirs      []string
}

type WrapInput struct {
	Shell      string
	ShellArgs  []string
	CWD        string
	ScratchDir string // bound when writable-eligible and set as TMPDIR; otherwise TMPDIR is /tmp
	ExtraRW    []string
	ExtraRO    []string
	Env        []string // inner shell environment as KEY=VALUE; nil reads os.Environ for allowlisted keys
}

// ParseMode maps empty and "off" to ModeOff, "bwrap" to ModeBwrap, and rejects anything else.
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", ModeOff:
		return ModeOff, nil
	case ModeBwrap:
		return ModeBwrap, nil
	}
	return "", fmt.Errorf("unknown sandbox mode %q (want %q or %q)", s, ModeOff, ModeBwrap)
}

func dockerMaskFiles() []string {
	runTarget := "/run"
	if resolved, err := filepath.EvalSymlinks("/run"); err == nil {
		runTarget = filepath.Clean(resolved)
	}
	if resolved, err := filepath.EvalSymlinks("/var/run"); err == nil && filepath.Clean(resolved) == runTarget {
		return []string{"/run/docker.sock"}
	}
	return []string{"/run/docker.sock", "/var/run/docker.sock"}
}

func almaDataDirs(home string) []string {
	var dirs []string
	add := func(d string) {
		if d == "" || !filepath.IsAbs(d) {
			return
		}
		d = filepath.Clean(d)
		if !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	add(os.Getenv("ALMA_DATA_DIR"))
	if x := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(x) {
		add(filepath.Join(x, "alma"))
	}
	add(filepath.Join(home, ".local", "share", "alma"))
	if x := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		add(filepath.Join(x, "alma"))
	}
	add(filepath.Join(home, ".config", "alma"))
	return dirs
}

func withinDir(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func DefaultConfig(mode Mode, home string) Config {
	c := Config{Mode: mode, BwrapPath: DefaultBwrapPath, MaskFiles: dockerMaskFiles()}
	if home == "" {
		return c
	}
	qwenpawDir := filepath.Join(home, ".qwenpaw")
	qwenpaw := filepath.Join(qwenpawDir, "workspaces", "default")
	c.WritableRoots = []string{filepath.Join(home, "Projects"), filepath.Join(home, ".cache")}
	bili := filepath.Join(qwenpaw, "bilibili")
	c.ReadOnlyPaths = []string{
		filepath.Join(home, ".ssh"), filepath.Join(home, ".config", "gh"),
		filepath.Join(bili, "agentresearch", ".ovkey"), filepath.Join(bili, ".ovkey"),
	}
	c.MaskFiles = append(c.MaskFiles,
		filepath.Join(qwenpaw, "credentials.yaml"), filepath.Join(qwenpaw, "agent.json"),
		filepath.Join(qwenpawDir, "config.json"), filepath.Join(qwenpawDir, "nm-bridge.json"),
		filepath.Join(qwenpawDir, "credentials.yaml"), filepath.Join(qwenpawDir, "agent.json"),
	)
	for _, d := range almaDataDirs(home) {
		for _, name := range []string{"tool-cookies.json", "chat_threads.db", "chat_threads.db-wal", "chat_threads.db-shm"} {
			p := filepath.Join(d, name)
			if withinDir(p, d) {
				c.MaskFiles = append(c.MaskFiles, p)
			}
		}
	}
	c.MaskDirs = []string{
		filepath.Join(home, ".gnupg"), filepath.Join(home, ".aws"), filepath.Join(home, ".openclaw"),
		filepath.Join(home, ".openviking"), filepath.Join(home, ".local", "share", "keyrings"),
		filepath.Join(home, ".qwenpaw.secret"),
	}
	if isDir(bili) {
		c.WritableRoots = append(c.WritableRoots, bili)
	}
	return c
}

// Resolve reads sandbox.mode from getenv(EnvMode) then settings. Settings cannot set
// the launcher or mount lists. A setting store error counts as unset (off, which never
// skips approval); EnvMode bwrap never reads settings. Launcher is EnvBwrap or default.
func Resolve(getSetting func(section, key string) (any, error), getenv func(string) string) (Config, error) {
	mode := ModeOff
	if v := getenv(EnvMode); v != "" {
		m, err := ParseMode(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvMode, err)
		}
		mode = m
	} else if getSetting != nil {
		v, err := getSetting("sandbox", "mode")
		if err == nil && v != nil {
			s, ok := v.(string)
			if !ok {
				return Config{}, fmt.Errorf("setting sandbox.mode must be %q or %q, got %T", ModeOff, ModeBwrap, v)
			}
			m, err := ParseMode(s)
			if err != nil {
				return Config{}, fmt.Errorf("setting sandbox.mode: %w", err)
			}
			mode = m
		}
	}
	if mode == ModeOff {
		return Config{Mode: ModeOff}, nil
	}
	home, _ := os.UserHomeDir()
	cfg := DefaultConfig(mode, home)
	cfg.BwrapPath = DefaultBwrapPath
	if v := getenv(EnvBwrap); v != "" {
		cfg.BwrapPath = v
	}
	if !filepath.IsAbs(cfg.BwrapPath) {
		return Config{}, fmt.Errorf("%s: bwrap path must be absolute, got %q", EnvBwrap, cfg.BwrapPath)
	}
	return cfg, nil
}

var innerEnvAllowlist = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "TERM",
	"LC_ALL", "LC_ADDRESS", "LC_COLLATE", "LC_CTYPE", "LC_IDENTIFICATION", "LC_MEASUREMENT", "LC_MESSAGES",
	"LC_MONETARY", "LC_NAME", "LC_NUMERIC", "LC_PAPER", "LC_TELEPHONE", "LC_TIME",
	"ALMA_API_URL", "ALMA_PORT", "ALMA_DATA_DIR", "ALMA_BOT_ID", "ALMA_CHAT_ID", "ALMA_THREAD_ID",
	"ALMA_MESSAGE_ID", "ALMA_TOOL_CALL_ID", "ALMA_TURN_TOKEN", "ALMA_SANDBOX_MODE", "CI", "DEBIAN_FRONTEND", "RTK_DB_PATH",
}

func deniedInnerEnvKey(k string) bool {
	if strings.HasPrefix(k, "LD_") {
		return true
	}
	switch k {
	case "BASH_ENV", "ENV", "PROMPT_COMMAND", "CDPATH", "SHELLOPTS", "BASHOPTS",
		"TMPDIR", "TMP", "TEMP", "PWD", "ALMA_SANDBOX_BWRAP", "CODEX_HOME":
		return true
	}
	return false
}

func validEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func parseEnvList(list []string) map[string]string {
	m := make(map[string]string, len(list))
	for _, kv := range list {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			m[k] = v
		}
	}
	return m
}

func augmentInnerPath(p, home string) string {
	seen := map[string]bool{}
	for _, x := range filepath.SplitList(p) {
		seen[x] = true
	}
	for _, extra := range []string{filepath.Join(home, ".local", "bin"), "/home/linuxbrew/.linuxbrew/bin"} {
		if isDir(extra) && !seen[extra] {
			p += string(os.PathListSeparator) + extra
			seen[extra] = true
		}
	}
	return p
}

func innerEnvArgs(inEnv []string, tmpdir, home string) []string {
	source := os.Environ()
	if inEnv != nil {
		source = inEnv
	}
	m := parseEnvList(source)
	if _, ok := m["PATH"]; !ok || m["PATH"] == "" {
		m["PATH"] = "/usr/bin:/bin"
	}
	if _, ok := m["HOME"]; !ok || m["HOME"] == "" {
		if home != "" {
			m["HOME"] = home
		}
	}
	m["PATH"] = augmentInnerPath(m["PATH"], m["HOME"])

	out := []string{"--clearenv"}
	if m["HOME"] != "" {
		out = append(out, "--setenv", "CODEX_HOME", filepath.Join(m["HOME"], ".cache", "alma-sandbox", "codex-home"))
	}
	for _, k := range innerEnvAllowlist {
		if v, ok := m[k]; ok && v != "" && !deniedInnerEnvKey(k) {
			out = append(out, "--setenv", k, v)
		}
	}
	if sock := m["SSH_AUTH_SOCK"]; sock != "" && exists(sock) {
		out = append(out, "--setenv", "SSH_AUTH_SOCK", sock)
	}
	if inEnv != nil {
		allowed := map[string]bool{}
		for _, k := range innerEnvAllowlist {
			allowed[k] = true
		}
		allowed["SSH_AUTH_SOCK"] = true
		explicit := map[string]string{}
		for _, kv := range inEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				explicit[k] = v
			}
		}
		var extra []string
		for k := range explicit {
			if !allowed[k] && !deniedInnerEnvKey(k) && validEnvKey(k) {
				extra = append(extra, k)
			}
		}
		slices.Sort(extra)
		for _, k := range extra {
			out = append(out, "--setenv", k, explicit[k])
		}
	}
	return append(out, "--setenv", "TMPDIR", tmpdir)
}

func physicalDir(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.IsDir() {
		return "", false
	}
	return filepath.Clean(resolved), true
}

func physicalExisting(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	return filepath.Clean(resolved), true
}

func pathInTree(phys, tree string) bool {
	return tree != "" && (phys == tree || strings.HasPrefix(phys, tree+string(filepath.Separator)))
}

func protectedWritable(phys, homePhys, biliPhys, launcherDir string) bool {
	switch phys {
	case "/", "/tmp", "/etc", "/usr", "/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib64",
		"/bin", "/sbin", "/lib", "/lib64", "/boot", "/proc", "/sys", "/dev", "/run", "/var":
		return true
	}
	if homePhys != "" {
		switch phys {
		case homePhys, filepath.Join(homePhys, ".config"), filepath.Join(homePhys, ".local"):
			return true
		}
		for _, sub := range []string{".ssh", ".gnupg", ".aws", ".openclaw", ".openviking", filepath.Join(".local", "share", "keyrings"), ".qwenpaw.secret", filepath.Join(".config", "herdr-core")} {
			if pathInTree(phys, filepath.Join(homePhys, sub)) {
				return true
			}
		}
		if pathInTree(phys, filepath.Join(homePhys, ".qwenpaw")) && !pathInTree(phys, biliPhys) {
			return true
		}
	}
	if launcherDir != "" && phys == launcherDir && dirWritableByUser(launcherDir) {
		return true
	}
	return false
}

// OuterEnv is the minimal trusted environment for launching the outer bwrap process.
func OuterEnv(home string) []string {
	out := []string{"PATH=/usr/bin:/bin"}
	if home != "" {
		out = append(out, "HOME="+home)
	}
	return out
}

// Wrap builds the command line that runs in.Shell with in.ShellArgs inside
// the sandbox: file is bwrap and args end with --, the shell and its arguments.
// ModeOff returns the shell unchanged; ModeBwrap returns a wrapped command or an error,
// never a bare-shell fallback.
//
// bwrap applies mounts in argument order (bwrap(1)): later mounts cover earlier ones.
// The root read-only bind must precede --proc and --dev so it does not cover them with
// the host's, and writable binds precede read-only binds and masks so masks win.
func Wrap(cfg Config, in WrapInput) (file string, args []string, sandboxed bool, err error) {
	if cfg.Mode != ModeBwrap {
		return in.Shell, slices.Clone(in.ShellArgs), false, nil
	}
	bwrapPath := cfg.BwrapPath
	if bwrapPath == "" {
		bwrapPath = DefaultBwrapPath
	}
	if !filepath.IsAbs(bwrapPath) {
		return "", nil, false, fmt.Errorf("sandbox: bwrap path %q is not absolute", bwrapPath)
	}
	bwrap, err := exec.LookPath(bwrapPath)
	if err != nil {
		return "", nil, false, fmt.Errorf("sandbox: bwrap is not executable at %s: %w", bwrapPath, err)
	}
	if in.Shell == "" {
		return "", nil, false, errors.New("sandbox: no shell to wrap")
	}
	for _, list := range [][]string{cfg.WritableRoots, cfg.ReadOnlyPaths, cfg.MaskFiles, cfg.MaskDirs, in.ExtraRW, in.ExtraRO} {
		for _, p := range list {
			if !filepath.IsAbs(p) {
				return "", nil, false, fmt.Errorf("sandbox: %q is not an absolute path", p)
			}
		}
	}
	home, _ := os.UserHomeDir()
	homePhys, _ := physicalDir(home)
	biliPhys, _ := physicalDir(filepath.Join(home, ".qwenpaw", "workspaces", "default", "bilibili"))
	launcherDir, _ := physicalDir(filepath.Dir(bwrap))

	args = []string{"--new-session", "--die-with-parent", "--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"}
	seenRW := map[string]bool{}
	addWritable := func(p string) (string, bool) {
		phys, ok := physicalDir(p)
		if !ok || protectedWritable(phys, homePhys, biliPhys, launcherDir) {
			return "", false
		}
		if !seenRW[phys] {
			seenRW[phys] = true
			args = append(args, "--bind", phys, phys)
		}
		return phys, true
	}
	tmpdir := "/tmp"
	if in.ScratchDir != "" {
		if phys, ok := addWritable(in.ScratchDir); ok {
			tmpdir = phys
		}
	}
	_, _ = addWritable(in.CWD)
	for _, d := range slices.Concat(cfg.WritableRoots, in.ExtraRW) {
		_, _ = addWritable(d)
	}

	seenRO := map[string]bool{}
	for _, d := range slices.Concat(cfg.ReadOnlyPaths, in.ExtraRO) {
		if phys, ok := physicalExisting(d); ok && !seenRO[phys] {
			seenRO[phys] = true
			args = append(args, "--ro-bind", phys, phys)
		}
	}

	// Aliased paths (/run/docker.sock and /var/run/docker.sock) cannot both bind /dev/null or bwrap exits.
	seenMF := map[string]bool{}
	for _, f := range cfg.MaskFiles {
		if phys, ok := physicalExisting(f); ok && !isDir(phys) && !seenMF[phys] {
			seenMF[phys] = true
			args = append(args, "--ro-bind", "/dev/null", phys)
		}
	}
	seenMD := map[string]bool{}
	for _, d := range cfg.MaskDirs {
		if phys, ok := physicalDir(d); ok && !seenMD[phys] {
			seenMD[phys] = true
			args = append(args, "--tmpfs", phys)
		}
	}
	args = append(args, innerEnvArgs(in.Env, tmpdir, home)...)
	args = append(args, "--", in.Shell)
	args = append(args, in.ShellArgs...)
	return bwrap, args, true, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
