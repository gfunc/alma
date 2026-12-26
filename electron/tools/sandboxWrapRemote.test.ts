import { EventEmitter } from 'node:events';
import fs from 'node:fs';
import { PassThrough } from 'node:stream';
import { afterEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => ({
    spawn: vi.fn(),
    remoteArgs: vi.fn(() => ({ file: '/usr/bin/ssh', args: ['fake-host', 'sh -c true'] })),
}));

vi.mock('node:child_process', () => ({ spawn: mocks.spawn }));
vi.mock('../remote/remoteHostService', async importOriginal => ({
    ...(await importOriginal<typeof import('../remote/remoteHostService')>()),
    buildRemoteShellArgs: mocks.remoteArgs,
}));

import { SANDBOX_MODE_ENV } from './sandboxWrap';
import { bashCommandIsSandboxed, runForegroundCommand } from './shellManager';
import { runWithWorkspace } from './utils';

// A remote workspace's command runs through ssh on the host: the sandbox
// wraps nothing there, and such a command still owes the approval gate.

const saved = process.env[SANDBOX_MODE_ENV];
afterEach(() => {
    if (saved === undefined) delete process.env[SANDBOX_MODE_ENV];
    else process.env[SANDBOX_MODE_ENV] = saved;
    mocks.spawn.mockReset();
    mocks.remoteArgs.mockClear();
    // resolveSpawnCwd makes the workspace when the spawn is planned.
    fs.rmSync('/tmp/u2-vitest-remote-ws', { recursive: true, force: true });
});

function fakeChild(stdout: string): EventEmitter & { pid: number; stdin: { end(): void }; stdout: PassThrough; stderr: PassThrough; kill(): boolean } {
    const child = Object.assign(new EventEmitter(), { pid: 4242, stdin: { end() {} }, stdout: new PassThrough(), stderr: new PassThrough(), kill: () => true });
    setImmediate(() => {
        child.stdout.write(stdout);
        child.stdout.end();
        child.stderr.end();
        child.emit('exit', 0);
        child.emit('close', 0, null);
    });
    return child;
}

describe('a remote workspace command', () => {
    it('is spawned through ssh unwrapped, with the sandbox on', async () => {
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        mocks.spawn.mockImplementation(() => fakeChild('remote-ran\n'));
        const ws = '/tmp/u2-vitest-remote-ws';
        const run = await runWithWorkspace(ws, () => runForegroundCommand('touch x', 10_000, undefined, { disableStallGuard: true }), 'fake-host');
        expect('promoted' in run).toBe(false);
        if ('promoted' in run) return;
        expect(run.stdout).toBe('remote-ran\n');
        expect(mocks.remoteArgs).toHaveBeenCalledWith('fake-host', ws, 'touch x');
        expect(mocks.spawn).toHaveBeenCalledTimes(1);
        const [file, args] = mocks.spawn.mock.calls[0] as unknown as [string, string[]];
        expect(file).toBe('/usr/bin/ssh');
        expect(args).toEqual(['fake-host', 'sh -c true']);
        expect(file).not.toContain('bwrap');
    });

    it('is not excused from the approval gate', () => {
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        mocks.spawn.mockImplementation(() => fakeChild(''));
        expect(runWithWorkspace('/tmp/u2-vitest-remote-ws', () => bashCommandIsSandboxed('touch x'), 'fake-host')).toBe(false);
    });
});
