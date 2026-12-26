// Package sandbox runs a local shell command inside bwrap.
//
// Wrap is the one place that builds the sandbox's mounts. Go's native Bash
// (turns/native_bash.go), Node's shell manager
// (electron/tools/sandboxWrap.ts) and the shell herdr-core starts
// (scripts/sandbox/alma-sandbox-shell.sh) all use its shape, and
// TestHerdrWrapperScript keeps the script equal to it.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
)

// Mode is whether a local command runs in a sandbox.
type Mode string

const (
	ModeOff   Mode = "off"
	ModeBwrap Mode = "bwrap"
)

// The environment variables an operator sets.
const (
	EnvMode          = "ALMA_SANDBOX_MODE"
	EnvBwrap         = "ALMA_SANDBOX_BWRAP"
	DefaultBwrapPath = "/usr/bin/bwrap"
)

// Config is the sandbox a command runs in.
type Config struct {
	Mode          Mode
	BwrapPath     string   // default DefaultBwrapPath
	WritableRoots []string // directories the command may write
	ReadOnlyPaths []string // directories bound read-only after the writable ones
	MaskFiles     []string // files replaced by /dev/null: credentials, docker.sock
	MaskDirs      []string // directories replaced by an empty tmpfs
}

// WrapInput is the command to wrap and what it needs to see.
type WrapInput struct {
	Shell      string
	ShellArgs  []string
	CWD        string
	ScratchDir string // bound as it is, and set as TMPDIR
	ExtraRW    []string
	ExtraRO    []string
}

// ParseMode reads a mode as the environment and the settings spell it. Empty
// is off. Anything else but "off" and "bwrap" is an error, so a typo never
// passes for a sandbox.
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", ModeOff:
		return ModeOff, nil
	case ModeBwrap:
		return ModeBwrap, nil
	}
	return "", fmt.Errorf("unknown sandbox mode %q (want %q or %q)", s, ModeOff, ModeBwrap)
}

// DefaultConfig is the sandbox's defaults for a home directory: the projects
// and the cache are writable, and the bilibili data root when it exists too.
// ssh and gh stay readable but read-only. The key stores are hidden whole,
// and QwenPaw's two credential files and the docker socket are hidden by
// name.
func DefaultConfig(mode Mode, home string) Config {
	c := Config{Mode: mode, BwrapPath: DefaultBwrapPath, MaskFiles: []string{"/run/docker.sock"}}
	if !isSymlink("/var/run") { // a symlink to /run: /run/docker.sock covers both spellings
		c.MaskFiles = append(c.MaskFiles, "/var/run/docker.sock")
	}
	if home == "" { // no home directory: nothing under it is listed
		return c
	}
	qwenpaw := filepath.Join(home, ".qwenpaw", "workspaces", "default")
	c.WritableRoots = []string{filepath.Join(home, "Projects"), filepath.Join(home, ".cache")}
	c.ReadOnlyPaths = []string{filepath.Join(home, ".ssh"), filepath.Join(home, ".config", "gh")}
	c.MaskFiles = append(c.MaskFiles, filepath.Join(qwenpaw, "credentials.yaml"), filepath.Join(qwenpaw, "agent.json"))
	c.MaskDirs = []string{
		filepath.Join(home, ".gnupg"), filepath.Join(home, ".aws"), filepath.Join(home, ".openclaw"),
		filepath.Join(home, ".openviking"), filepath.Join(home, ".local", "share", "keyrings"),
	}
	if bili := filepath.Join(qwenpaw, "bilibili"); isDir(bili) {
		c.WritableRoots = append(c.WritableRoots, bili)
	}
	return c
}

// Resolve is the effective Config. ALMA_SANDBOX_MODE beats the setting
// sandbox.mode, and no mode is off. ALMA_SANDBOX_BWRAP beats the setting
// sandbox.bwrapPath. The settings' writableRoots, readOnlyPaths, maskFiles
// and maskDirs add to the defaults. A setting that cannot be read counts as
// unset: with no mode the command runs bare behind the approval gate, as it
// did before the sandbox existed.
func Resolve(getSetting func(section, key string) (any, error), getenv func(string) string) (Config, error) {
	mode := ModeOff
	if v := getenv(EnvMode); v != "" {
		m, err := ParseMode(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvMode, err)
		}
		mode = m
	} else if v, _ := getSetting("sandbox", "mode"); v != nil {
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
	if mode == ModeOff {
		return Config{Mode: ModeOff}, nil
	}
	home, _ := os.UserHomeDir()
	cfg := DefaultConfig(mode, home)
	if s, ok := settingString(getSetting, "bwrapPath"); ok {
		cfg.BwrapPath = s
	}
	if v := getenv(EnvBwrap); v != "" {
		cfg.BwrapPath = v
	}
	cfg.WritableRoots = appendSettingList(cfg.WritableRoots, getSetting, "writableRoots")
	cfg.ReadOnlyPaths = appendSettingList(cfg.ReadOnlyPaths, getSetting, "readOnlyPaths")
	cfg.MaskFiles = appendSettingList(cfg.MaskFiles, getSetting, "maskFiles")
	cfg.MaskDirs = appendSettingList(cfg.MaskDirs, getSetting, "maskDirs")
	return cfg, nil
}

func settingString(getSetting func(string, string) (any, error), key string) (string, bool) {
	v, _ := getSetting("sandbox", key)
	s, ok := v.(string)
	return s, ok
}

func appendSettingList(defaults []string, getSetting func(string, string) (any, error), key string) []string {
	v, _ := getSetting("sandbox", key)
	list, ok := v.([]any)
	if !ok {
		return defaults
	}
	for _, x := range list {
		if s, ok := x.(string); ok && s != "" {
			defaults = append(defaults, s)
		}
	}
	return defaults
}

// Wrap builds the command line that runs in.Shell with in.ShellArgs inside
// the sandbox: file is bwrap and args end with the shell and its arguments,
// so the caller runs the two as they are. With ModeOff it returns the shell
// as it came. With ModeBwrap the result is either sandboxed or an error.
// The bare shell is never the answer to a failure.
//
// The mounts come in bwrap's order of applying them:
//
//   - the root, read-only, then /proc for the new PID namespace and /dev.
//     The root bind goes first: applied later, it covers both with the
//     host's, and /proc lists every host process and /dev/null is not
//     writable
//   - a private /tmp, then what the command may write: the scratch dir
//     (which is TMPDIR inside), the working directory unless it is /, the
//     home directory or /tmp, the writable roots and ExtraRW
//   - the read-only binds: ReadOnlyPaths, then ExtraRO
//   - the masks, last, so each wins over a writable bind above it: every
//     existing MaskFiles path gets /dev/null in its place, every existing
//     MaskDirs directory an empty tmpfs
//
// A path that does not exist is left out, since bwrap refuses to start on
// one. A relative path is an error.
func Wrap(cfg Config, in WrapInput) (file string, args []string, sandboxed bool, err error) {
	if cfg.Mode != ModeBwrap {
		return in.Shell, slices.Clone(in.ShellArgs), false, nil
	}
	bwrapPath := cfg.BwrapPath
	if bwrapPath == "" {
		bwrapPath = DefaultBwrapPath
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
	args = []string{"--new-session", "--die-with-parent", "--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"}
	tmpdir := ""
	if s := filepath.Clean(in.ScratchDir); in.ScratchDir != "" && s != "/tmp" && isDir(s) {
		args = append(args, "--bind", s, s)
		tmpdir = s
	}
	if c := filepath.Clean(in.CWD); in.CWD != "" && c != "/" && c != "/tmp" && c != home && isDir(c) {
		args = append(args, "--bind", c, c)
	}
	for _, d := range slices.Concat(cfg.WritableRoots, in.ExtraRW) {
		if isDir(d) {
			args = append(args, "--bind", d, d)
		}
	}
	for _, d := range slices.Concat(cfg.ReadOnlyPaths, in.ExtraRO) {
		if exists(d) {
			args = append(args, "--ro-bind", d, d)
		}
	}
	for _, f := range cfg.MaskFiles {
		if exists(f) && !isDir(f) {
			args = append(args, "--ro-bind", "/dev/null", f)
		}
	}
	for _, d := range cfg.MaskDirs {
		if isDir(d) {
			args = append(args, "--tmpfs", d)
		}
	}
	if tmpdir != "" {
		args = append(args, "--setenv", "TMPDIR", tmpdir)
	}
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

func isSymlink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}
