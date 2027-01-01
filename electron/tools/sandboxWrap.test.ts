import { afterAll, afterEach, beforeAll, describe, expect, it } from 'vitest';
import fs from 'node:fs';
import path from 'node:path';

import {
    DEFAULT_BWRAP_PATH,
    SANDBOX_BWRAP_ENV,
    SANDBOX_MODE_ENV,
    defaultSandboxConfig,
    parseSandboxMode,
    resolveSandboxConfig,
    wrapShellWithSandbox,
    type SandboxConfig,
} from './sandboxWrap';
import { bashCommandIsSandboxed, runForegroundCommand } from './shellManager';
import { runWithWorkspace } from './utils';

const TEST_BWRAP = '/opt/test-bwrap/bin/bwrap';
const testBwrapExec = (file: string): boolean => file === TEST_BWRAP;

const made: string[] = [];
function tmp(parent: string, prefix: string): string {
    const dir = fs.mkdtempSync(path.join(parent, prefix));
    made.push(dir);
    return dir;
}
const mkdir = (p: string): string => {
    fs.mkdirSync(p, { recursive: true });
    return p;
};
const exists = (p: string): boolean => fs.existsSync(p);

const saved = {
    mode: process.env[SANDBOX_MODE_ENV],
    bwrap: process.env[SANDBOX_BWRAP_ENV],
    home: process.env.HOME,
    dataDir: process.env.ALMA_DATA_DIR,
    xdgData: process.env.XDG_DATA_HOME,
    xdgCfg: process.env.XDG_CONFIG_HOME,
    sandboxedVar: process.env.ALMA_SANDBOXED,
};
afterEach(() => {
    for (const [key, value] of [
        [SANDBOX_MODE_ENV, saved.mode],
        [SANDBOX_BWRAP_ENV, saved.bwrap],
        ['HOME', saved.home],
        ['ALMA_DATA_DIR', saved.dataDir],
        ['XDG_DATA_HOME', saved.xdgData],
        ['XDG_CONFIG_HOME', saved.xdgCfg],
        ['ALMA_SANDBOXED', saved.sandboxedVar],
    ] as const) {
        if (value === undefined) delete process.env[key];
        else process.env[key] = value;
    }
    fs.rmSync('/tmp/u2-vitest-private.txt', { force: true });
    while (made.length) fs.rmSync(made.pop()!, { recursive: true, force: true });
});

function sandbox(overrides: Partial<SandboxConfig> = {}): SandboxConfig {
    return { mode: 'bwrap', bwrapPath: DEFAULT_BWRAP_PATH, writableRoots: [], readOnlyPaths: [], maskFiles: [], maskDirs: [], ...overrides };
}

const hasBwrap = (() => {
    try {
        fs.accessSync(DEFAULT_BWRAP_PATH, fs.constants.X_OK);
        return true;
    } catch {
        return false;
    }
})();
const real = hasBwrap ? describe : describe.skip;

it('has real bwrap executable on Linux so sandbox tests never silently skip', () => {
    if (process.platform === 'linux') expect(hasBwrap).toBe(true);
});

describe('parseSandboxMode', () => {
    it('reads empty and off as off, bwrap as bwrap', () => {
        expect(parseSandboxMode('')).toBe('off');
        expect(parseSandboxMode('off')).toBe('off');
        expect(parseSandboxMode('bwrap')).toBe('bwrap');
    });
    it('refuses anything else, so a typo never passes for a sandbox', () => {
        for (const value of ['bwarp', 'BWRAP', 'on', '1', ' off']) {
            expect(() => parseSandboxMode(value)).toThrow(value);
        }
    });
});

describe('wrapShellWithSandbox', () => {
    it('returns the shell as it came when the sandbox is off', () => {
        const input = { shell: '/bin/zsh', shellArgs: ['-l', '-c', 'echo hi'], cwd: '/nowhere', scratchDir: '/nowhere' };
        const emptyMode: SandboxConfig = { mode: 'off', bwrapPath: TEST_BWRAP, writableRoots: [], readOnlyPaths: [], maskFiles: [], maskDirs: [] };
        for (const cfg of [sandbox({ mode: 'off', bwrapPath: '/nonexistent/bwrap', writableRoots: ['relative'] }), emptyMode]) {
            expect(wrapShellWithSandbox(cfg, input)).toEqual({ file: '/bin/zsh', args: ['-l', '-c', 'echo hi'], sandboxed: false });
        }
    });
    it('throws instead of handing back a bare shell when bwrap is missing', () => {
        const notExecutable = path.join(mkdir(tmp('/tmp', 'u2-vitest-bin-')), 'bwrap');
        fs.writeFileSync(notExecutable, '#!/bin/sh\nexit 0\n');
        for (const bwrapPath of ['/nonexistent/bwrap', '/no/such/dir/bwrap', notExecutable]) {
            expect(() => wrapShellWithSandbox(sandbox({ bwrapPath }), { shell: '/bin/sh', shellArgs: ['-c', 'echo ran'] })).toThrow(bwrapPath);
        }
        expect(() => wrapShellWithSandbox(sandbox({ bwrapPath: TEST_BWRAP }), { shell: '', shellArgs: [] }, testBwrapExec)).toThrow();
    });
    it('refuses a relative path', () => {
        expect(() =>
            wrapShellWithSandbox(
                sandbox({ bwrapPath: TEST_BWRAP, writableRoots: ['/tmp'], maskDirs: ['relative/dir'] }),
                { shell: '/bin/sh', shellArgs: [] },
                testBwrapExec
            )
        ).toThrow('relative/dir');
    });
    it('puts the root bind before proc and dev, then /tmp, the writable binds, the read-only binds and the masks last', () => {
        const base = tmp('/tmp', 'u2-vitest-argv-');
        const scratch = mkdir(path.join(base, 'scratch'));
        const rw = mkdir(path.join(base, 'rw'));
        const cwd = mkdir(path.join(base, 'cwd'));
        const ro = mkdir(path.join(base, 'ro'));
        const xrw = mkdir(path.join(base, 'xrw'));
        const xro = mkdir(path.join(base, 'xro'));
        const vault = mkdir(path.join(base, 'vault'));
        const secret = path.join(base, 'secret.txt');
        fs.writeFileSync(secret, 'SECRET-SENTINEL');
        const missing = path.join(base, 'missing');
        const phys = (p: string) => fs.realpathSync(p);

        const cfg = sandbox({
            bwrapPath: TEST_BWRAP,
            writableRoots: [rw, missing],
            readOnlyPaths: [ro, missing],
            maskFiles: [secret, missing],
            maskDirs: [vault, missing],
        });
        const wrapped = wrapShellWithSandbox(
            cfg,
            {
                shell: '/bin/bash',
                shellArgs: ['-l', '-c', 'echo x'],
                cwd,
                scratchDir: scratch,
                extraRW: [xrw],
                extraRO: [xro],
                env: { PATH: '/usr/bin:/bin', HOME: base },
            },
            testBwrapExec
        );
        expect(wrapped.sandboxed).toBe(true);
        expect(wrapped.file).toBe(TEST_BWRAP);
        expect(wrapped.args).toEqual([
            '--new-session',
            '--die-with-parent',
            '--unshare-pid',
            '--ro-bind',
            '/',
            '/',
            '--proc',
            '/proc',
            '--dev',
            '/dev',
            '--tmpfs',
            '/tmp',
            '--bind',
            phys(scratch),
            phys(scratch),
            '--bind',
            phys(cwd),
            phys(cwd),
            '--bind',
            phys(rw),
            phys(rw),
            '--bind',
            phys(xrw),
            phys(xrw),
            '--ro-bind',
            phys(ro),
            phys(ro),
            '--ro-bind',
            phys(xro),
            phys(xro),
            '--ro-bind',
            '/dev/null',
            phys(secret),
            '--tmpfs',
            phys(vault),
            '--clearenv',
            '--setenv',
            'PATH',
            '/usr/bin:/bin',
            '--setenv',
            'HOME',
            base,
            '--setenv',
            'TMPDIR',
            phys(scratch),
            '--',
            '/bin/bash',
            '-l',
            '-c',
            'echo x',
        ]);
    });
    it('binds physical working directory unless protected or missing', () => {
        const base = tmp('/tmp', 'u2-vitest-cwd-');
        const home = mkdir(path.join(base, 'home'));
        process.env.HOME = home;
        const bound = (cwd: string) => {
            const { args } = wrapShellWithSandbox(sandbox({ bwrapPath: TEST_BWRAP }), { shell: '/bin/sh', shellArgs: [], cwd }, testBwrapExec);
            return args.some((arg, i) => arg === '--bind' && args[i + 1] === fs.realpathSync(cwd));
        };
        expect(bound('/')).toBe(false);
        expect(bound(home)).toBe(false);
        expect(bound('/tmp')).toBe(false);
        expect(bound(path.join(base, 'gone'))).toBe(false);
        expect(bound(mkdir(path.join(base, 'work')))).toBe(true);
    });
});

describe('resolveSandboxConfig', () => {
    it('is off by default, lets environment beat settings, and ignores settings launcher path', () => {
        const home = mkdir(path.join(tmp('/tmp', 'u2-vitest-resolve-'), 'home'));
        process.env.HOME = home;
        const env: NodeJS.ProcessEnv = { ...process.env, PATH: '/usr/bin' };
        const none = () => undefined;
        expect(resolveSandboxConfig(none, env).mode).toBe('off');

        const table: Record<string, Record<string, unknown>> = { sandbox: { mode: 'bwrap', bwrapPath: '/opt/bwrap-from-settings' } };
        const settings = (section: string, key: string) => table[section]?.[key];
        const fromSettings = resolveSandboxConfig(settings, env);
        expect(fromSettings.mode).toBe('bwrap');
        expect(fromSettings.bwrapPath).toBe(DEFAULT_BWRAP_PATH);

        expect(resolveSandboxConfig(settings, { ...env, [SANDBOX_MODE_ENV]: 'off' }).mode).toBe('off');
        expect(resolveSandboxConfig(() => undefined, { ...env, [SANDBOX_MODE_ENV]: 'bwrap' }).mode).toBe('bwrap');
        expect(resolveSandboxConfig(settings, { ...env, [SANDBOX_MODE_ENV]: 'bwrap', [SANDBOX_BWRAP_ENV]: '/opt/bwrap-from-env' }).bwrapPath).toBe(
            '/opt/bwrap-from-env'
        );
    });
    it('refuses a mode it does not know', () => {
        process.env.HOME = mkdir(path.join(tmp('/tmp', 'u2-vitest-reject-'), 'home'));
        expect(() => resolveSandboxConfig(() => undefined, { ...process.env, [SANDBOX_MODE_ENV]: 'bwarp' })).toThrow(SANDBOX_MODE_ENV);
        for (const value of ['nope', 1, true]) {
            expect(() => resolveSandboxConfig((section, key) => (section === 'sandbox' && key === 'mode' ? value : undefined), { ...process.env })).toThrow();
        }
    });
    it('ignores settings mount lists so they cannot widen writable roots', () => {
        const home = mkdir(path.join(tmp('/tmp', 'u2-vitest-lists-'), 'home'));
        process.env.HOME = home;
        const lists: Record<string, unknown> = {
            mode: 'bwrap',
            writableRoots: ['/', '/srv/data'],
            readOnlyPaths: ['/srv/ro'],
            maskFiles: ['/srv/secret'],
            maskDirs: ['/srv/vault'],
        };
        const cfg = resolveSandboxConfig((_, key) => lists[key], { ...process.env });
        expect(cfg.writableRoots.slice(0, 2)).toEqual([path.join(home, 'Projects'), path.join(home, '.cache')]);
        expect(cfg.writableRoots).not.toContain('/srv/data');
        expect(cfg.writableRoots).not.toContain('/');
        expect(cfg.readOnlyPaths).not.toContain('/srv/ro');
        expect(cfg.maskFiles).not.toContain('/srv/secret');
        expect(cfg.maskDirs).not.toContain('/srv/vault');
    });
    it('reads a failing settings store as gated off mode unless environment names mode explicitly', () => {
        process.env.HOME = mkdir(path.join(tmp('/tmp', 'u2-vitest-unreadable-'), 'home'));
        const unreadable = () => {
            throw new Error('database is locked');
        };
        expect(resolveSandboxConfig(unreadable, { ...process.env }).mode).toBe('off');
        expect(resolveSandboxConfig(unreadable, { ...process.env, [SANDBOX_MODE_ENV]: 'bwrap' }).mode).toBe('bwrap');
        expect(resolveSandboxConfig(unreadable, { ...process.env, [SANDBOX_MODE_ENV]: 'off' }).mode).toBe('off');
    });
});

describe('defaultSandboxConfig', () => {
    it('lists the writable roots, the read-only credentials and the masks', () => {
        process.env.ALMA_DATA_DIR = '';
        process.env.XDG_DATA_HOME = '';
        process.env.XDG_CONFIG_HOME = '';
        const home = mkdir(path.join(tmp('/tmp', 'u2-vitest-defaults-'), 'home'));
        const docker = fs.realpathSync('/var/run') === fs.realpathSync('/run') ? ['/run/docker.sock'] : ['/run/docker.sock', '/var/run/docker.sock'];
        const qwenpawDir = path.join(home, '.qwenpaw');
        const qwenpaw = path.join(qwenpawDir, 'workspaces', 'default');
        const expectedMasks = [
            ...docker,
            path.join(qwenpaw, 'credentials.yaml'),
            path.join(qwenpaw, 'agent.json'),
            path.join(qwenpawDir, 'config.json'),
            path.join(qwenpawDir, 'nm-bridge.json'),
            path.join(qwenpawDir, 'credentials.yaml'),
            path.join(qwenpawDir, 'agent.json'),
        ];
        for (const d of [path.join(home, '.local', 'share', 'alma'), path.join(home, '.config', 'alma')]) {
            expectedMasks.push(
                path.join(d, 'tool-cookies.json'),
                path.join(d, 'chat_threads.db'),
                path.join(d, 'chat_threads.db-wal'),
                path.join(d, 'chat_threads.db-shm')
            );
        }
        expect(defaultSandboxConfig('bwrap', home)).toEqual({
            mode: 'bwrap',
            bwrapPath: DEFAULT_BWRAP_PATH,
            writableRoots: [path.join(home, 'Projects'), path.join(home, '.cache')],
            readOnlyPaths: [
                path.join(home, '.ssh'),
                path.join(home, '.config', 'gh'),
                path.join(qwenpaw, 'bilibili', 'agentresearch', '.ovkey'),
                path.join(qwenpaw, 'bilibili', '.ovkey'),
            ],
            maskFiles: expectedMasks,
            maskDirs: [
                path.join(home, '.gnupg'),
                path.join(home, '.aws'),
                path.join(home, '.openclaw'),
                path.join(home, '.openviking'),
                path.join(home, '.local', 'share', 'keyrings'),
                path.join(home, '.qwenpaw.secret'),
            ],
        });
        const bili = mkdir(path.join(qwenpaw, 'bilibili'));
        expect(defaultSandboxConfig('bwrap', home).writableRoots).toContain(bili);
    });
});
let dataDir: string;
beforeAll(() => {
    dataDir = fs.mkdtempSync(path.join('/tmp', 'u2-vitest-data-'));
    process.env.ALMA_USER_DATA_DIR = dataDir;
});
afterAll(() => {
    delete process.env.ALMA_USER_DATA_DIR;
    fs.rmSync(dataDir, { recursive: true, force: true });
});

real('a local tool shell in a real sandbox', () => {
    it('runs the command with the working directory writable and the rest read-only', async () => {
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        const ws = tmp('/tmp', 'u2-vitest-ws-');
        const blocked = mkdir(tmp('/var/tmp', 'u2-vitest-blocked-'));
        expect(bashCommandIsSandboxed('echo x')).toBe(true);

        const result = await runWithWorkspace(ws, () =>
            runForegroundCommand(
                `echo hi > ./w.txt && cat ./w.txt; (echo x > '${blocked}/b.txt') 2>/dev/null && echo LEAK || echo blocked; (echo p > /tmp/u2-vitest-private.txt) && echo private-ok; echo "mode=\${${SANDBOX_MODE_ENV}:-unset}"`,
                20_000,
                undefined,
                { disableStallGuard: true }
            )
        );
        expect('promoted' in result).toBe(false);
        if ('promoted' in result) return;
        expect(result.exitCode).toBe(0);
        expect(result.stdout).toBe('hi\nblocked\nprivate-ok\nmode=bwrap\n');
        expect(fs.readFileSync(path.join(ws, 'w.txt'), 'utf8')).toBe('hi\n');
        expect(exists(path.join(blocked, 'b.txt'))).toBe(false);
        expect(exists('/tmp/u2-vitest-private.txt')).toBe(false);
    });

    it('gives the shell TMPDIR on the host and passes the exit code through', async () => {
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        const ws = tmp('/tmp', 'u2-vitest-ws-');
        const run = async (command: string) => {
            const r = await runWithWorkspace(ws, () => runForegroundCommand(command, 20_000, undefined, { disableStallGuard: true }));
            if ('promoted' in r) throw new Error('unexpected promotion');
            return r;
        };
        const written = await run('echo s > "$TMPDIR/u2-vitest-scratch.txt" && cat "$TMPDIR/u2-vitest-scratch.txt"');
        expect(written.stdout).toBe('s\n');
        expect(fs.readFileSync(path.join(dataDir, 'scratch', 'u2-vitest-scratch.txt'), 'utf8')).toBe('s\n');
        fs.rmSync(path.join(dataDir, 'scratch', 'u2-vitest-scratch.txt'), { force: true });
        expect((await run('exit 7')).exitCode).toBe(7);
    });

    it('runs nothing when bwrap is missing: the shell manager throws instead of spawning a bare shell', async () => {
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        process.env[SANDBOX_BWRAP_ENV] = '/nonexistent/bwrap';
        const ws = tmp('/tmp', 'u2-vitest-ws-');
        expect(() => runWithWorkspace(ws, () => bashCommandIsSandboxed('echo x'))).toThrow('/nonexistent/bwrap');
        await expect(runWithWorkspace(ws, () => runForegroundCommand('echo ran', 20_000, undefined, { disableStallGuard: true }))).rejects.toThrow(
            '/nonexistent/bwrap'
        );
    });

    it('is off when mode is off, whatever ALMA_SANDBOXED says', () => {
        process.env[SANDBOX_MODE_ENV] = 'off';
        process.env.ALMA_SANDBOXED = '1';
        const ws = tmp('/tmp', 'u2-vitest-ws-');
        expect(runWithWorkspace(ws, () => bashCommandIsSandboxed('echo x'))).toBe(false);
        delete process.env.ALMA_SANDBOXED;
    });
});
