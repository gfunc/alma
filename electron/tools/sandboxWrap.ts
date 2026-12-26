// The sandbox of a local tool shell (spec 4.10), mirrored from Go's
// server-go/internal/sandbox/sandbox.go: the same mounts in the same order.
// The third copy is scripts/sandbox/alma-sandbox-shell.sh, the shell
// herdr-core starts.
import fs from 'node:fs';
import path from 'node:path';

export type SandboxMode = 'off' | 'bwrap';

export interface SandboxConfig {
    mode: SandboxMode;
    /** Where bwrap is; DEFAULT_BWRAP_PATH when empty. */
    bwrapPath: string;
    /** Directories the command may write. */
    writableRoots: string[];
    /** Bound read-only after the writable ones. */
    readOnlyPaths: string[];
    /** Files replaced by /dev/null: credentials, the docker socket. */
    maskFiles: string[];
    /** Directories replaced by an empty tmpfs. */
    maskDirs: string[];
}

export interface WrapInput {
    shell: string;
    shellArgs: string[];
    cwd?: string;
    /** Bound as it is, and set as TMPDIR inside. */
    scratchDir?: string;
    extraRW?: string[];
    extraRO?: string[];
}

export interface WrappedShell {
    file: string;
    args: string[];
    sandboxed: boolean;
}

export const SANDBOX_MODE_ENV = 'ALMA_SANDBOX_MODE';
export const SANDBOX_BWRAP_ENV = 'ALMA_SANDBOX_BWRAP';
export const DEFAULT_BWRAP_PATH = '/usr/bin/bwrap';

/** Reads a mode as the environment and the settings spell it. Empty is off. Anything else throws, so a typo never passes for a sandbox. */
export function parseSandboxMode(value: string): SandboxMode {
    if (value === '' || value === 'off') return 'off';
    if (value === 'bwrap') return 'bwrap';
    throw new Error(`unknown sandbox mode ${JSON.stringify(value)} (want "off" or "bwrap")`);
}

/** The defaults for a home directory: projects and cache writable, ssh and gh read-only, the key stores hidden whole, QwenPaw's two credential files and the docker socket hidden by name. */
export function defaultSandboxConfig(mode: SandboxMode, home: string): SandboxConfig {
    const cfg: SandboxConfig = {
        mode,
        bwrapPath: DEFAULT_BWRAP_PATH,
        writableRoots: [],
        readOnlyPaths: [],
        maskFiles: ['/run/docker.sock'],
        maskDirs: [],
    };
    // A symlink to /run: /run/docker.sock covers both spellings, and a
    // second mask on the same file makes bwrap exit.
    if (!isSymlink('/var/run')) cfg.maskFiles.push('/var/run/docker.sock');
    if (home === '') return cfg;
    const qwenpaw = path.join(home, '.qwenpaw', 'workspaces', 'default');
    cfg.writableRoots = [path.join(home, 'Projects'), path.join(home, '.cache')];
    cfg.readOnlyPaths = [path.join(home, '.ssh'), path.join(home, '.config', 'gh')];
    cfg.maskFiles.push(path.join(qwenpaw, 'credentials.yaml'), path.join(qwenpaw, 'agent.json'));
    cfg.maskDirs = [
        path.join(home, '.gnupg'),
        path.join(home, '.aws'),
        path.join(home, '.openclaw'),
        path.join(home, '.openviking'),
        path.join(home, '.local', 'share', 'keyrings'),
    ];
    const bilibili = path.join(qwenpaw, 'bilibili');
    if (isDir(bilibili)) cfg.writableRoots.push(bilibili);
    return cfg;
}

/**
 * The effective config. SANDBOX_MODE_ENV beats the setting sandbox.mode, and
 * no mode is off. SANDBOX_BWRAP_ENV beats the setting sandbox.bwrapPath. The
 * settings' writableRoots, readOnlyPaths, maskFiles and maskDirs add to the
 * defaults. A setting the store cannot give counts as unset: with no mode the
 * command runs bare behind the approval gate, as it did before the sandbox.
 */
export function resolveSandboxConfig(getSetting: (section: string, key: string) => unknown, env: NodeJS.ProcessEnv): SandboxConfig {
    let mode: SandboxMode = 'off';
    const fromEnv = env[SANDBOX_MODE_ENV];
    if (fromEnv) {
        try {
            mode = parseSandboxMode(fromEnv);
        } catch (error) {
            throw new Error(`${SANDBOX_MODE_ENV}: ${errorText(error)}`);
        }
    } else {
        const setting = readSetting(getSetting, 'mode');
        if (setting !== undefined) {
            if (typeof setting !== 'string') throw new Error(`setting sandbox.mode must be "off" or "bwrap", got ${typeof setting}`);
            try {
                mode = parseSandboxMode(setting);
            } catch (error) {
                throw new Error(`setting sandbox.mode: ${errorText(error)}`);
            }
        }
    }
    if (mode === 'off') return { mode, bwrapPath: DEFAULT_BWRAP_PATH, writableRoots: [], readOnlyPaths: [], maskFiles: [], maskDirs: [] };
    const cfg = defaultSandboxConfig(mode, process.env.HOME ?? '');
    const fromSettings = readSetting(getSetting, 'bwrapPath');
    if (typeof fromSettings === 'string' && fromSettings) cfg.bwrapPath = fromSettings;
    if (env[SANDBOX_BWRAP_ENV]) cfg.bwrapPath = env[SANDBOX_BWRAP_ENV];
    appendSettingList(cfg.writableRoots, readSetting(getSetting, 'writableRoots'));
    appendSettingList(cfg.readOnlyPaths, readSetting(getSetting, 'readOnlyPaths'));
    appendSettingList(cfg.maskFiles, readSetting(getSetting, 'maskFiles'));
    appendSettingList(cfg.maskDirs, readSetting(getSetting, 'maskDirs'));
    return cfg;
}

function readSetting(getSetting: (section: string, key: string) => unknown, key: string): unknown {
    try {
        return getSetting('sandbox', key);
    } catch {
        return undefined;
    }
}

function appendSettingList(into: string[], value: unknown): void {
    if (!Array.isArray(value)) return;
    for (const x of value) {
        if (typeof x === 'string' && x) into.push(x);
    }
}

function errorText(error: unknown): string {
    return error instanceof Error ? error.message : String(error);
}

/**
 * The command line that runs input.shell with input.shellArgs inside the
 * sandbox: file is bwrap and args end with the shell and its arguments, so
 * the caller runs the two as they are. Off, the shell comes back as it went.
 * In mode bwrap the result is a wrapped command or a throw. The bare shell is
 * never the answer to a failure.
 *
 * The mounts come in bwrap's order of applying them:
 * 1. the root, read-only, then /proc for the new PID namespace and /dev. The
 *    root bind goes first: applied later, it covers both with the host's,
 *    and /proc lists every host process while /dev/null is not writable
 * 2. a private /tmp, then what the command may write: the scratch dir (which
 *    is TMPDIR inside), the working directory unless it is /, the home
 *    directory or /tmp, the writable roots and extraRW
 * 3. the read-only binds: readOnlyPaths, then extraRO
 * 4. the masks, last, so each wins over a writable bind above it: every
 *    existing maskFiles path gets /dev/null in its place, every existing
 *    maskDirs directory an empty tmpfs
 *
 * A path that does not exist is left out, since bwrap refuses to start on
 * one. A relative path throws.
 */
export function wrapShellWithSandbox(cfg: SandboxConfig, input: WrapInput): WrappedShell {
    if (cfg.mode !== 'bwrap') return { file: input.shell, args: [...input.shellArgs], sandboxed: false };
    const bwrap = findExecutable(cfg.bwrapPath || DEFAULT_BWRAP_PATH);
    if (input.shell === '') throw new Error('sandbox: no shell to wrap');
    const lists = [cfg.writableRoots, cfg.readOnlyPaths, cfg.maskFiles, cfg.maskDirs, input.extraRW ?? [], input.extraRO ?? []];
    for (const list of lists) {
        for (const p of list) {
            if (!path.isAbsolute(p)) throw new Error(`sandbox: ${JSON.stringify(p)} is not an absolute path`);
        }
    }
    const home = process.env.HOME ?? '';
    const args = ['--new-session', '--die-with-parent', '--unshare-pid', '--ro-bind', '/', '/', '--proc', '/proc', '--dev', '/dev', '--tmpfs', '/tmp'];
    let tmpdir = '';
    const scratch = input.scratchDir ? path.resolve(input.scratchDir) : '';
    if (input.scratchDir && scratch !== '/tmp' && isDir(scratch)) {
        args.push('--bind', scratch, scratch);
        tmpdir = scratch;
    }
    const cwd = input.cwd ? path.resolve(input.cwd) : '';
    if (input.cwd && cwd !== '/' && cwd !== '/tmp' && cwd !== home && isDir(cwd)) args.push('--bind', cwd, cwd);
    for (const d of [...cfg.writableRoots, ...(input.extraRW ?? [])]) if (isDir(d)) args.push('--bind', d, d);
    for (const d of [...cfg.readOnlyPaths, ...(input.extraRO ?? [])]) if (exists(d)) args.push('--ro-bind', d, d);
    for (const f of cfg.maskFiles) if (exists(f) && !isDir(f)) args.push('--ro-bind', '/dev/null', f);
    for (const d of cfg.maskDirs) if (isDir(d)) args.push('--tmpfs', d);
    if (tmpdir) args.push('--setenv', 'TMPDIR', tmpdir);
    args.push('--', input.shell, ...input.shellArgs);
    return { file: bwrap, args, sandboxed: true };
}

function findExecutable(file: string): string {
    const candidates = file.includes('/') ? [file] : (process.env.PATH ?? '').split(path.delimiter).map(dir => path.join(dir, file));
    for (const candidate of candidates) {
        try {
            fs.accessSync(candidate, fs.constants.X_OK);
            if (fs.statSync(candidate).isFile()) return candidate;
        } catch {
            continue;
        }
    }
    throw new Error(`sandbox: bwrap is not executable at ${file}`);
}

function exists(p: string): boolean {
    return fs.existsSync(p);
}

function isDir(p: string): boolean {
    return exists(p) && fs.statSync(p).isDirectory();
}

function isSymlink(p: string): boolean {
    try {
        return fs.lstatSync(p).isSymbolicLink();
    } catch {
        return false;
    }
}
