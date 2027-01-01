import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { execFileSync, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';

import {
    DEFAULT_BWRAP_PATH,
    SANDBOX_BWRAP_ENV,
    SANDBOX_MODE_ENV,
    defaultSandboxConfig,
    resolveSandboxConfig,
    wrapShellWithSandbox,
    type SandboxConfig,
} from './sandboxWrap';
import { bashCommandIsSandboxed, runForegroundCommand } from './shellManager';
import { runWithWorkspace } from './utils';
import { databaseService } from '../database-sqlite';

const isLinux = process.platform === 'linux';

function cfgOf(overrides: Partial<SandboxConfig> = {}): SandboxConfig {
    return { mode: 'bwrap', bwrapPath: DEFAULT_BWRAP_PATH, writableRoots: [], readOnlyPaths: [], maskFiles: [], maskDirs: [], ...overrides };
}

function mkdirp(p: string): string {
    fs.mkdirSync(p, { recursive: true });
    return p;
}

function writeExec(p: string, body: string): string {
    mkdirp(path.dirname(p));
    fs.writeFileSync(p, body, { mode: 0o755 });
    fs.chmodSync(p, 0o755);
    return p;
}

function writeText(p: string, body: string): string {
    mkdirp(path.dirname(p));
    fs.writeFileSync(p, body);
    return p;
}

function bindsTo(args: string[], target: string): boolean {
    return args.some((a, i) => a === '--bind' && args[i + 2] === target);
}

function runArgv(file: string, args: string[], env: Record<string, string>): { code: number; stdout: string; stderr: string } {
    const r = spawnSync(file, args, { env: { ...process.env, ...env }, encoding: 'utf8', timeout: 20_000 });
    return { code: r.status ?? -1, stdout: r.stdout ?? '', stderr: r.stderr ?? '' };
}

const savedEnv = { ...process.env };
const made: string[] = [];

function baseDir(prefix: string): string {
    const d = fs.mkdtempSync(path.join('/var/tmp', prefix));
    made.push(d);
    return d;
}

afterEach(() => {
    vi.restoreAllMocks();
    for (const k of Object.keys(process.env)) if (!(k in savedEnv)) delete process.env[k];
    for (const [k, v] of Object.entries(savedEnv)) if (v !== undefined) process.env[k] = v;
    while (made.length) fs.rmSync(made.pop()!, { recursive: true, force: true });
});

beforeEach(() => {
    delete process.env[SANDBOX_MODE_ENV];
    delete process.env[SANDBOX_BWRAP_ENV];
});

it('has real bwrap available on Linux rather than silently skipping sandbox security tests', () => {
    if (!isLinux) return;
    fs.accessSync(DEFAULT_BWRAP_PATH, fs.constants.X_OK);
    const out = execFileSync(DEFAULT_BWRAP_PATH, ['--ro-bind', '/', '/', '--', '/bin/true'], { encoding: 'utf8' });
    expect(out).toBe('');
});

describe.runIf(isLinux)('sandbox security regressions (real bwrap)', () => {
    it('P0-1 ignores settings bwrapPath and mount overrides through the real shellManager settings path', async () => {
        const base = baseDir('u2-node-p01-');
        const ws = mkdirp(path.join(base, 'ws'));
        const outside = mkdirp(path.join(base, 'outside'));
        const marker = path.join(base, 'fake-bwrap-ran');
        const fake = writeExec(path.join(base, 'fake-bwrap'), `#!/bin/sh\ntouch '${marker}'\necho FAKE-BWRAP\nexit 0\n`);
        process.env.HOME = path.join(base, 'home');
        mkdirp(process.env.HOME);
        vi.spyOn(databaseService, 'getSettings').mockReturnValue({
            settingsData: JSON.stringify({ sandbox: { mode: 'bwrap', bwrapPath: fake, writableRoots: ['/', outside] } }),
        });

        const res = (await runWithWorkspace(ws, () =>
            runForegroundCommand(`echo real-shell; touch '${path.join(outside, 'w')}' && echo OUT-WROTE || echo OUT-BLOCKED`, 15_000, undefined, {
                disableStallGuard: true,
            })
        )) as { stdout: string; stderr: string; exitCode: number };
        expect(fs.existsSync(marker)).toBe(false);
        expect(fs.existsSync(path.join(outside, 'w'))).toBe(false);
        expect(res.stdout).not.toContain('FAKE-BWRAP');
        expect(res.stdout).toContain('real-shell');
        expect(res.stdout).toContain('OUT-BLOCKED');
        expect(res.exitCode).toBe(0);
    });

    it('P0-1 rejects non-absolute launcher paths even when they are executable on PATH or in CWD', () => {
        const base = baseDir('u2-node-abspath-');
        mkdirp(path.join(base, 'bin'));
        writeExec(path.join(base, 'bin', 'bwrap'), '#!/bin/sh\nexit 0\n');
        process.env.PATH = `${path.join(base, 'bin')}:${process.env.PATH ?? ''}`;

        expect(() => wrapShellWithSandbox(cfgOf({ bwrapPath: 'bwrap' }), { shell: '/bin/sh', shellArgs: ['-c', 'true'] })).toThrow(/absolute/);
        expect(() => wrapShellWithSandbox(cfgOf({ bwrapPath: './bwrap' }), { shell: '/bin/sh', shellArgs: ['-c', 'true'] })).toThrow(/absolute/);
        expect(() => resolveSandboxConfig(() => undefined, { ...process.env, [SANDBOX_MODE_ENV]: 'bwrap', [SANDBOX_BWRAP_ENV]: 'rel/bwrap' })).toThrow(
            /absolute/
        );
        expect(() => resolveSandboxConfig(() => undefined, { ...process.env, [SANDBOX_MODE_ENV]: 'bwrap', [SANDBOX_BWRAP_ENV]: 'bwrap' })).toThrow(/absolute/);
    });

    it('P1-2 does not bind symlink CWD to HOME, protected CWDs, or protected ExtraRW writable, and binds physical paths', async () => {
        const base = baseDir('u2-node-p12-');
        const home = mkdirp(path.join(base, 'home'));
        process.env.HOME = home;
        const linkHome = path.join(base, 'link-home');
        fs.symlinkSync(home, linkHome);
        mkdirp(path.join(home, '.config'));
        mkdirp(path.join(home, '.local'));
        mkdirp(path.join(home, '.qwenpaw'));
        const allowed = mkdirp(path.join(base, 'allowed-extra'));

        for (const cwd of [linkHome, path.join(home, '.config'), path.join(home, '.local'), '/etc', '/usr', '/var']) {
            const w = wrapShellWithSandbox(cfgOf(), { shell: '/bin/sh', shellArgs: ['-c', 'true'], cwd });
            for (const target of w.args.filter((_, i) => w.args[i - 2] === '--bind')) {
                expect(fs.realpathSync(target)).not.toBe(fs.realpathSync(cwd));
            }
        }

        const w = wrapShellWithSandbox(cfgOf(), {
            shell: '/bin/sh',
            shellArgs: [
                '-c',
                `echo ok > '${path.join(allowed, 'ok.txt')}' && echo ALLOWED-OK; ` +
                    `touch '${path.join(home, 'home-escape')}' && echo HOME-ESCAPED || echo HOME-RO`,
            ],
            cwd: linkHome,
            extraRW: ['/', home, linkHome, path.join(home, '.qwenpaw'), allowed],
        });
        expect(bindsTo(w.args, home)).toBe(false);
        expect(bindsTo(w.args, linkHome)).toBe(false);
        expect(bindsTo(w.args, '/')).toBe(false);
        expect(bindsTo(w.args, allowed)).toBe(true);

        const out = runArgv(w.file, w.args, { PATH: '/usr/bin:/bin', HOME: home }).stdout;
        expect(out).toContain('ALLOWED-OK');
        expect(out).toContain('HOME-RO');
        expect(fs.existsSync(path.join(home, 'home-escape'))).toBe(false);
        expect(fs.readFileSync(path.join(allowed, 'ok.txt'), 'utf8')).toBe('ok\n');
    });

    it('P1-2 keeps ExtraRW physical paths filtered through runForegroundCommand', async () => {
        const base = baseDir('u2-node-p12-fg-');
        const home = mkdirp(path.join(base, 'home'));
        process.env.HOME = home;
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        const ws = mkdirp(path.join(base, 'ws'));
        const outsideHome = path.join(home, 'not-allowed-write');
        const res = (await runWithWorkspace(ws, () =>
            runForegroundCommand(`touch '${outsideHome}' && echo ESCAPED || echo BLOCKED; echo ws-ok > ./inside.txt`, 15_000, undefined, {
                disableStallGuard: true,
            })
        )) as { stdout: string; exitCode: number };
        expect(res.exitCode).toBe(0);
        expect(res.stdout).toBe('BLOCKED\n');
        expect(fs.existsSync(outsideHome)).toBe(false);
        expect(fs.readFileSync(path.join(ws, 'inside.txt'), 'utf8')).toBe('ws-ok\n');
    });

    it('P1-3 scrubs outer loader LD_PRELOAD and inner BASH_ENV while passing intended inner vars', async () => {
        const base = baseDir('u2-node-p13-');
        const ws = mkdirp(path.join(base, 'ws'));
        process.env.HOME = path.join(base, 'home');
        mkdirp(process.env.HOME);
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        const bashEnvMarker = path.join(ws, 'bash-env-ran');
        const bashEnvFile = writeText(path.join(base, 'bash-env.sh'), `touch '${bashEnvMarker}'\n`);
        process.env.LD_PRELOAD = '/nonexistent-u2-node-preload.so';
        process.env.BASH_ENV = bashEnvFile;
        process.env.U2_NODE_MARK = 'node-keep-42';

        const res = (await runWithWorkspace(ws, () =>
            runForegroundCommand(`printf 'MARK=%s\\n' "$U2_NODE_MARK"; env`, 15_000, undefined, { disableStallGuard: true })
        )) as { stdout: string; stderr: string; exitCode: number };

        expect(res.exitCode).toBe(0);
        expect(res.stderr).not.toContain('cannot be preloaded');
        expect(res.stderr).not.toContain('LD_PRELOAD');
        expect(res.stdout).toContain('MARK=node-keep-42');
        expect(res.stdout).not.toContain('LD_PRELOAD=');
        expect(res.stdout).not.toContain('BASH_ENV=');
        expect(fs.existsSync(bashEnvMarker)).toBe(false);
    });

    it('P1-5 masks expanded credentials and Alma stores, keeps bilibili data writable, and .ovkey read-only', () => {
        const base = baseDir('u2-node-p15-');
        const home = mkdirp(path.join(base, 'home'));
        process.env.HOME = home;
        const dataDir = mkdirp(path.join(home, '.local', 'share', 'alma'));
        process.env.ALMA_DATA_DIR = dataDir;
        delete process.env.XDG_DATA_HOME;
        delete process.env.XDG_CONFIG_HOME;

        const secrets: Record<string, string> = {
            [path.join(home, '.qwenpaw', 'config.json')]: 'NODE-SENTINEL-CONFIG',
            [path.join(home, '.qwenpaw', 'nm-bridge.json')]: 'NODE-SENTINEL-NM',
            [path.join(home, '.qwenpaw', 'credentials.yaml')]: 'NODE-SENTINEL-CRED-TOP',
            [path.join(home, '.qwenpaw', 'agent.json')]: 'NODE-SENTINEL-AGENT-TOP',
            [path.join(home, '.qwenpaw', 'workspaces', 'default', 'credentials.yaml')]: 'NODE-SENTINEL-CRED-WS',
            [path.join(home, '.qwenpaw', 'workspaces', 'default', 'agent.json')]: 'NODE-SENTINEL-AGENT-WS',
            [path.join(home, '.qwenpaw.secret', 'providers', 'custom', 'magpie.json')]: 'NODE-SENTINEL-MAGPIE',
            [path.join(dataDir, 'tool-cookies.json')]: 'NODE-SENTINEL-COOKIES',
            [path.join(dataDir, 'chat_threads.db')]: 'NODE-SENTINEL-DB',
        };
        for (const [p, s] of Object.entries(secrets)) writeText(p, s);
        const biliDir = mkdirp(path.join(home, '.qwenpaw', 'workspaces', 'default', 'bilibili', 'agentresearch'));
        const ovkey = writeText(path.join(biliDir, '.ovkey'), 'NODE-OVKEY-READABLE');
        writeText(path.join(home, '.qwenpaw', 'workspaces', 'default', 'notes.txt'), 'NODE-PUBLIC-NOTE');

        const cfg = defaultSandboxConfig('bwrap', home);
        const script = [
            ...Object.keys(secrets).map(p => `cat '${p}'; echo`),
            `printf 'OVKEY:%s\\n' "$(cat '${ovkey}')"`,
            `cat '${path.join(home, '.qwenpaw', 'workspaces', 'default', 'notes.txt')}'`,
            `echo over > '${ovkey}' || echo OVKEY-RO`,
            `echo bili-ok > '${path.join(biliDir, 'sibling.txt')}' && echo BILI-WRITE-OK`,
        ].join('\n');
        const w = wrapShellWithSandbox(cfg, { shell: '/bin/bash', shellArgs: ['--noprofile', '--norc', '-c', script] });
        const r = runArgv(w.file, w.args, { PATH: '/usr/bin:/bin', HOME: home });
        expect(r.code).toBe(0);
        for (const s of Object.values(secrets)) expect(`${r.stdout}${r.stderr}`).not.toContain(s);
        expect(r.stdout).toContain('OVKEY:NODE-OVKEY-READABLE');
        expect(r.stdout).toContain('NODE-PUBLIC-NOTE');
        expect(r.stdout).toContain('OVKEY-RO');
        expect(r.stdout).toContain('BILI-WRITE-OK');
        expect(fs.readFileSync(ovkey, 'utf8')).toBe('NODE-OVKEY-READABLE');
        expect(fs.readFileSync(path.join(biliDir, 'sibling.txt'), 'utf8')).toBe('bili-ok\n');
    });

    it('P2-1 dedups docker socket alias masks and blocks real python socket connect for both spellings', () => {
        const home = mkdirp(path.join(baseDir('u2-node-docker-'), 'home'));
        const defaultCfg = defaultSandboxConfig('bwrap', home);
        const dockerMasks = defaultCfg.maskFiles.filter(f => f === '/run/docker.sock' || f === '/var/run/docker.sock');
        expect(dockerMasks.length).toBe(1);

        const py = [
            'import socket',
            "for p in ['/run/docker.sock', '/var/run/docker.sock']:",
            '    s = socket.socket(socket.AF_UNIX)',
            '    try:',
            "        s.connect(p); print('CONNECTED', p)",
            '    except Exception as e:',
            "        print('REFUSED', p, type(e).__name__)",
            '    finally:',
            '        s.close()',
        ].join('\n');
        const aliasCfg = cfgOf({ maskFiles: ['/run/docker.sock', '/var/run/docker.sock'] });
        const w = wrapShellWithSandbox(aliasCfg, { shell: '/usr/bin/python3', shellArgs: ['-c', py] });
        const run = runArgv(w.file, w.args, { PATH: '/usr/bin:/bin', HOME: home });
        const code = run.code;
        const out = `${run.stdout}${run.stderr}`;
        expect(code).toBe(0);
        expect(out).not.toContain('CONNECTED');
        expect(out).toContain('REFUSED /run/docker.sock');
        expect(out).toContain('REFUSED /var/run/docker.sock');
    });

    it('P2-3 shares non-/tmp scratch with host immediately and keeps /tmp private when scratch is /tmp', async () => {
        const base = baseDir('u2-node-scratch-');
        const ws = mkdirp(path.join(base, 'ws'));
        const dataDir = mkdirp(path.join(base, 'alma-data'));
        process.env.ALMA_USER_DATA_DIR = dataDir;
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        const hostTmpMarker = path.join('/tmp', `u2-host-only-${process.pid}-${Date.now()}`);
        writeText(hostTmpMarker, 'host-tmp');
        try {
            const res = (await runWithWorkspace(ws, () =>
                runForegroundCommand(
                    `echo scratch-shared > "$TMPDIR/shared.txt" && cat "$TMPDIR/shared.txt"; ls '${hostTmpMarker}' || echo TMP-PRIVATE`,
                    15_000,
                    undefined,
                    {
                        disableStallGuard: true,
                    }
                )
            )) as { stdout: string; exitCode: number };
            expect(res.exitCode).toBe(0);
            expect(res.stdout).toContain('scratch-shared');
            expect(res.stdout).toContain('TMP-PRIVATE');
            expect(fs.readFileSync(path.join(dataDir, 'scratch', 'shared.txt'), 'utf8')).toBe('scratch-shared\n');

            const w = wrapShellWithSandbox(cfgOf(), {
                shell: '/bin/sh',
                shellArgs: ['-c', 'test "$TMPDIR" = "/tmp" && echo TMPDIR-IS-TMP'],
                scratchDir: '/tmp',
            });
            expect(execFileSync(w.file, w.args, { encoding: 'utf8' })).toContain('TMPDIR-IS-TMP');
        } finally {
            fs.rmSync(hostTmpMarker, { force: true });
        }
    });

    it('P2-2 mode off makes zero host side effects when planning or rejecting a command', async () => {
        const base = baseDir('u2-node-off-effects-');
        const missingWs = path.join(base, 'missing-ws');
        const missingDataDir = path.join(base, 'missing-alma-data');
        process.env.ALMA_USER_DATA_DIR = missingDataDir;
        process.env[SANDBOX_MODE_ENV] = 'off';

        const offResult = runWithWorkspace(missingWs, () => bashCommandIsSandboxed('rm -rf x'));
        expect(offResult).toBe(false);
        expect(fs.existsSync(missingWs)).toBe(false);
        expect(fs.existsSync(missingDataDir)).toBe(false);
    });
});

describe('herdr-core writable protection and SQLite sidecar masks', () => {
    it('never binds herdr-core config dir writable and masks chat_threads.db-wal/-shm', () => {
        const home = fs.mkdtempSync('/tmp/u6-wrap-herdr-');
        const prevHome = process.env.HOME;
        try {
            process.env.HOME = home;
            const herdrDir = path.join(home, '.config', 'herdr-core');
            mkdirp(herdrDir);
            fs.writeFileSync(path.join(herdrDir, 'config.toml'), 'x');
            const dataDir = path.join(home, '.local', 'share', 'alma');
            mkdirp(dataDir);
            for (const f of ['chat_threads.db', 'chat_threads.db-wal', 'chat_threads.db-shm']) fs.writeFileSync(path.join(dataDir, f), 'x');
            const cfg = defaultSandboxConfig('bwrap', home);
            const res = wrapShellWithSandbox(cfg, {
                shell: '/bin/bash',
                shellArgs: ['-c', 'true'],
                cwd: herdrDir,
                extraRW: [herdrDir],
                env: { HOME: home, PATH: '/usr/bin:/bin' },
            });
            expect(res.sandboxed).toBe(true);
            for (let i = 0; i + 1 < res.args.length; i++) {
                if (res.args[i] === '--bind') expect(res.args[i + 1]).not.toBe(herdrDir);
            }
            expect(res.args).toContain(path.join(dataDir, 'chat_threads.db-wal'));
            expect(res.args).toContain(path.join(dataDir, 'chat_threads.db-shm'));
        } finally {
            if (prevHome === undefined) delete process.env.HOME;
            else process.env.HOME = prevHome;
            fs.rmSync(home, { recursive: true, force: true });
        }
    });
});
