import fs from 'node:fs';
import path from 'node:path';

export type SandboxMode = 'off' | 'bwrap';

export interface SandboxConfig {
    mode: SandboxMode;
    /** DEFAULT_BWRAP_PATH when empty. */
    bwrapPath: string;
    writableRoots: string[];
    readOnlyPaths: string[];
    maskFiles: string[];
    maskDirs: string[];
}

export interface WrapInput {
    shell: string;
    shellArgs: string[];
    cwd?: string;
    /** Bound when writable-eligible and set as TMPDIR; otherwise TMPDIR is /tmp. */
    scratchDir?: string;
    extraRW?: string[];
    extraRO?: string[];
    /** Inner shell environment; undefined reads process.env for allowlisted keys. */
    env?: Record<string, string | undefined>;
}

export interface WrappedShell {
    file: string;
    args: string[];
    sandboxed: boolean;
}

export const SANDBOX_MODE_ENV = 'ALMA_SANDBOX_MODE';
export const SANDBOX_BWRAP_ENV = 'ALMA_SANDBOX_BWRAP';
export const DEFAULT_BWRAP_PATH = '/usr/bin/bwrap';

/** Empty is off, bwrap is bwrap, and anything else throws. */
export function parseSandboxMode(value: string): SandboxMode {
    if (value === '' || value === 'off') return 'off';
    if (value === 'bwrap') return 'bwrap';
    throw new Error(`unknown sandbox mode ${JSON.stringify(value)} (want "off" or "bwrap")`);
}

function exists(p: string): boolean {
    return fs.existsSync(p);
}

function isDir(p: string): boolean {
    try {
        return fs.statSync(p).isDirectory();
    } catch {
        return false;
    }
}

function realpathClean(p: string): string | null {
    try {
        return path.resolve(fs.realpathSync(p));
    } catch {
        return null;
    }
}

function physicalDir(p: string): string | null {
    if (!p) return null;
    const phys = realpathClean(path.resolve(p));
    return phys && isDir(phys) ? phys : null;
}

function pathInTree(phys: string, tree: string): boolean {
    return tree !== '' && (phys === tree || phys.startsWith(tree + path.sep));
}

function dirWritableByUser(dir: string): boolean {
    try {
        fs.accessSync(dir, fs.constants.W_OK);
        return true;
    } catch {
        return false;
    }
}

function protectedWritable(phys: string, homePhys: string, biliPhys: string, launcherDir: string): boolean {
    switch (phys) {
        case '/':
        case '/tmp':
        case '/etc':
        case '/usr':
        case '/usr/bin':
        case '/usr/sbin':
        case '/usr/lib':
        case '/usr/lib64':
        case '/bin':
        case '/sbin':
        case '/lib':
        case '/lib64':
        case '/boot':
        case '/proc':
        case '/sys':
        case '/dev':
        case '/run':
        case '/var':
            return true;
    }
    if (homePhys) {
        if (phys === homePhys || phys === path.join(homePhys, '.config') || phys === path.join(homePhys, '.local')) return true;
        for (const sub of [
            '.ssh',
            '.gnupg',
            '.aws',
            '.openclaw',
            '.openviking',
            path.join('.local', 'share', 'keyrings'),
            '.qwenpaw.secret',
            path.join('.config', 'herdr-core'),
        ]) {
            if (pathInTree(phys, path.join(homePhys, sub))) return true;
        }
        if (pathInTree(phys, path.join(homePhys, '.qwenpaw')) && !pathInTree(phys, biliPhys)) return true;
    }
    return launcherDir !== '' && phys === launcherDir && dirWritableByUser(launcherDir);
}

function dockerMaskFiles(): string[] {
    let runTarget = '/run';
    try {
        runTarget = fs.realpathSync('/run');
    } catch {
        runTarget = '/run';
    }
    try {
        if (fs.realpathSync('/var/run') === runTarget) return ['/run/docker.sock'];
    } catch {
        return ['/run/docker.sock', '/var/run/docker.sock'];
    }
    return ['/run/docker.sock', '/var/run/docker.sock'];
}

function almaDataDirs(home: string): string[] {
    const dirs: string[] = [];
    const add = (d: string | undefined) => {
        if (!d || !path.isAbsolute(d)) return;
        const clean = path.resolve(d);
        if (!dirs.includes(clean)) dirs.push(clean);
    };
    add(process.env.ALMA_DATA_DIR);
    const xdgData = process.env.XDG_DATA_HOME;
    if (xdgData && path.isAbsolute(xdgData)) add(path.join(xdgData, 'alma'));
    add(path.join(home, '.local', 'share', 'alma'));
    const xdgCfg = process.env.XDG_CONFIG_HOME;
    if (xdgCfg && path.isAbsolute(xdgCfg)) add(path.join(xdgCfg, 'alma'));
    add(path.join(home, '.config', 'alma'));
    return dirs;
}

function withinDir(p: string, dir: string): boolean {
    const rel = path.relative(dir, p);
    return rel !== '..' && !rel.startsWith('..' + path.sep) && !path.isAbsolute(rel);
}

export function defaultSandboxConfig(mode: SandboxMode, home: string): SandboxConfig {
    const cfg: SandboxConfig = {
        mode,
        bwrapPath: DEFAULT_BWRAP_PATH,
        writableRoots: [],
        readOnlyPaths: [],
        maskFiles: dockerMaskFiles(),
        maskDirs: [],
    };
    if (home === '') return cfg;
    const qwenpawDir = path.join(home, '.qwenpaw');
    const qwenpaw = path.join(qwenpawDir, 'workspaces', 'default');
    const bilibili = path.join(qwenpaw, 'bilibili');
    cfg.writableRoots = [path.join(home, 'Projects'), path.join(home, '.cache')];
    cfg.readOnlyPaths = [
        path.join(home, '.ssh'),
        path.join(home, '.config', 'gh'),
        path.join(bilibili, 'agentresearch', '.ovkey'),
        path.join(bilibili, '.ovkey'),
    ];
    cfg.maskFiles.push(
        path.join(qwenpaw, 'credentials.yaml'),
        path.join(qwenpaw, 'agent.json'),
        path.join(qwenpawDir, 'config.json'),
        path.join(qwenpawDir, 'nm-bridge.json'),
        path.join(qwenpawDir, 'credentials.yaml'),
        path.join(qwenpawDir, 'agent.json')
    );
    for (const d of almaDataDirs(home)) {
        for (const name of ['tool-cookies.json', 'chat_threads.db', 'chat_threads.db-wal', 'chat_threads.db-shm']) {
            const p = path.join(d, name);
            if (withinDir(p, d)) cfg.maskFiles.push(p);
        }
    }
    cfg.maskDirs = [
        path.join(home, '.gnupg'),
        path.join(home, '.aws'),
        path.join(home, '.openclaw'),
        path.join(home, '.openviking'),
        path.join(home, '.local', 'share', 'keyrings'),
        path.join(home, '.qwenpaw.secret'),
    ];
    if (isDir(bilibili)) cfg.writableRoots.push(bilibili);
    return cfg;
}

/**
 * sandbox.mode comes from SANDBOX_MODE_ENV then settings. Settings cannot set the
 * launcher or mount lists. A setting store error counts as unset (off, which never
 * skips approval); SANDBOX_MODE_ENV bwrap never reads settings. Launcher is
 * SANDBOX_BWRAP_ENV or DEFAULT_BWRAP_PATH.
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
        let setting: unknown;
        try {
            setting = getSetting('sandbox', 'mode');
        } catch {
            setting = undefined;
        }
        if (setting !== undefined && setting !== null) {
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
    cfg.bwrapPath = env[SANDBOX_BWRAP_ENV] || DEFAULT_BWRAP_PATH;
    if (!path.isAbsolute(cfg.bwrapPath)) throw new Error(`${SANDBOX_BWRAP_ENV}: bwrap path must be absolute, got ${JSON.stringify(cfg.bwrapPath)}`);
    return cfg;
}

function errorText(error: unknown): string {
    return error instanceof Error ? error.message : String(error);
}

const INNER_ENV_ALLOWLIST = [
    'PATH',
    'HOME',
    'USER',
    'LOGNAME',
    'SHELL',
    'LANG',
    'TERM',
    'LC_ALL',
    'LC_ADDRESS',
    'LC_COLLATE',
    'LC_CTYPE',
    'LC_IDENTIFICATION',
    'LC_MEASUREMENT',
    'LC_MESSAGES',
    'LC_MONETARY',
    'LC_NAME',
    'LC_NUMERIC',
    'LC_PAPER',
    'LC_TELEPHONE',
    'LC_TIME',
    'ALMA_API_URL',
    'ALMA_PORT',
    'ALMA_DATA_DIR',
    'ALMA_BOT_ID',
    'ALMA_CHAT_ID',
    'ALMA_THREAD_ID',
    'ALMA_MESSAGE_ID',
    'ALMA_TOOL_CALL_ID',
    'ALMA_TURN_TOKEN',
    'ALMA_SANDBOX_MODE',
    'CI',
    'DEBIAN_FRONTEND',
    'RTK_DB_PATH',
] as const;

const INNER_ENV_ALLOWED_SET = new Set<string>([...INNER_ENV_ALLOWLIST, 'SSH_AUTH_SOCK']);

function deniedInnerEnvKey(k: string): boolean {
    if (k.startsWith('LD_')) return true;
    return (
        k === 'BASH_ENV' ||
        k === 'ENV' ||
        k === 'PROMPT_COMMAND' ||
        k === 'CDPATH' ||
        k === 'SHELLOPTS' ||
        k === 'BASHOPTS' ||
        k === 'TMPDIR' ||
        k === 'TMP' ||
        k === 'TEMP' ||
        k === 'PWD' ||
        k === 'ALMA_SANDBOX_BWRAP'
    );
}

function innerEnvArgs(inEnv: Record<string, string | undefined> | undefined, tmpdir: string, home: string): string[] {
    const m: Record<string, string | undefined> = { ...(inEnv ?? process.env) };
    if (!m.PATH) m.PATH = '/usr/bin:/bin';
    if (!m.HOME && home) m.HOME = home;

    const out = ['--clearenv'];
    for (const k of INNER_ENV_ALLOWLIST) {
        const v = m[k];
        if (v && !deniedInnerEnvKey(k)) out.push('--setenv', k, v);
    }
    const sock = m.SSH_AUTH_SOCK;
    if (sock && exists(sock)) out.push('--setenv', 'SSH_AUTH_SOCK', sock);
    if (inEnv !== undefined) {
        const pairs: Array<[string, string]> = [];
        for (const k of Object.keys(inEnv)) {
            const v = inEnv[k];
            if (v !== undefined && !INNER_ENV_ALLOWED_SET.has(k) && !deniedInnerEnvKey(k) && /^[A-Za-z_][A-Za-z0-9_]*$/.test(k)) {
                pairs.push([k, v]);
            }
        }
        pairs.sort((a, b) => (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
        for (const [k, v] of pairs) out.push('--setenv', k, v);
    }
    out.push('--setenv', 'TMPDIR', tmpdir);
    return out;
}

/** Minimal trusted environment for spawning outer bwrap. */
export function outerSandboxEnv(): NodeJS.ProcessEnv {
    return { PATH: '/usr/bin:/bin', HOME: process.env.HOME || '/', APP_ROOT: '', VITE_PUBLIC: '' };
}

/**
 * Off returns the shell unchanged; mode bwrap returns a wrapped command or throws,
 * never a bare shell. bwrap applies mounts in argument order (bwrap(1)): later mounts
 * cover earlier ones, so root ro-bind precedes --proc and --dev, writable binds precede
 * read-only binds, and masks come last.
 */
export function wrapShellWithSandbox(cfg: SandboxConfig, input: WrapInput, checkExecutable?: (file: string) => boolean): WrappedShell {
    if (cfg.mode !== 'bwrap') return { file: input.shell, args: [...input.shellArgs], sandboxed: false };
    const requestedBwrap = cfg.bwrapPath || DEFAULT_BWRAP_PATH;
    if (!path.isAbsolute(requestedBwrap)) throw new Error(`sandbox: bwrap path ${JSON.stringify(requestedBwrap)} is not absolute`);
    const bwrap = findExecutable(requestedBwrap, checkExecutable);
    if (input.shell === '') throw new Error('sandbox: no shell to wrap');
    const lists = [cfg.writableRoots, cfg.readOnlyPaths, cfg.maskFiles, cfg.maskDirs, input.extraRW ?? [], input.extraRO ?? []];
    for (const list of lists) {
        for (const p of list) {
            if (!path.isAbsolute(p)) throw new Error(`sandbox: ${JSON.stringify(p)} is not an absolute path`);
        }
    }

    const home = process.env.HOME ?? '';
    const homePhys = home ? (physicalDir(home) ?? '') : '';
    const biliPhys = physicalDir(path.join(home, '.qwenpaw', 'workspaces', 'default', 'bilibili')) ?? '';
    const launcherDir = physicalDir(path.dirname(bwrap)) ?? '';

    const args = ['--new-session', '--die-with-parent', '--unshare-pid', '--ro-bind', '/', '/', '--proc', '/proc', '--dev', '/dev', '--tmpfs', '/tmp'];
    const seenRW = new Set<string>();
    const addWritable = (p: string | undefined): string | null => {
        const phys = p ? physicalDir(p) : null;
        if (!phys || protectedWritable(phys, homePhys, biliPhys, launcherDir)) return null;
        if (!seenRW.has(phys)) {
            seenRW.add(phys);
            args.push('--bind', phys, phys);
        }
        return phys;
    };
    let tmpdir = '/tmp';
    if (input.scratchDir) {
        const phys = addWritable(input.scratchDir);
        if (phys) tmpdir = phys;
    }
    addWritable(input.cwd);
    for (const d of [...cfg.writableRoots, ...(input.extraRW ?? [])]) addWritable(d);

    const seenRO = new Set<string>();
    for (const d of [...cfg.readOnlyPaths, ...(input.extraRO ?? [])]) {
        const phys = realpathClean(d);
        if (phys && !seenRO.has(phys)) {
            seenRO.add(phys);
            args.push('--ro-bind', phys, phys);
        }
    }

    // Aliased socket paths cannot both bind /dev/null or bwrap exits at startup.
    const seenMF = new Set<string>();
    for (const f of cfg.maskFiles) {
        const phys = realpathClean(f);
        if (phys && !isDir(phys) && !seenMF.has(phys)) {
            seenMF.add(phys);
            args.push('--ro-bind', '/dev/null', phys);
        }
    }
    const seenMD = new Set<string>();
    for (const d of cfg.maskDirs) {
        const phys = physicalDir(d);
        if (phys && !seenMD.has(phys)) {
            seenMD.add(phys);
            args.push('--tmpfs', phys);
        }
    }
    args.push(...innerEnvArgs(input.env, tmpdir, home));
    args.push('--', input.shell, ...input.shellArgs);
    return { file: bwrap, args, sandboxed: true };
}

function findExecutable(file: string, checkExecutable?: (file: string) => boolean): string {
    if (checkExecutable) {
        if (checkExecutable(file)) return file;
        throw new Error(`sandbox: bwrap is not executable at ${file}`);
    }
    try {
        fs.accessSync(file, fs.constants.X_OK);
        if (fs.statSync(file).isFile()) return file;
    } catch {
        throw new Error(`sandbox: bwrap is not executable at ${file}`);
    }
    throw new Error(`sandbox: bwrap is not executable at ${file}`);
}
