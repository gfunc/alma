import { afterEach, describe, expect, it, vi } from 'vitest';
import fs from 'node:fs';
import path from 'node:path';

const shellMock = vi.hoisted(() => ({ path: '/bin/bash', args: ['-l', '-c'] as string[] }));

vi.mock('../shellDetector', async importOriginal => ({
    ...(await importOriginal<typeof import('../shellDetector')>()),
    getShellInfo: () => ({ path: shellMock.path, args: [...shellMock.args], type: 'bash' as const }),
}));

import { probeLoginProfile, _resetLoginProfileHung } from './shellManager';
import { runWithWorkspace } from './utils';
import { SANDBOX_BWRAP_ENV, SANDBOX_MODE_ENV } from './sandboxWrap';

const savedEnv = { ...process.env };
const made: string[] = [];

function baseDir(prefix: string): string {
    const d = fs.mkdtempSync(path.join('/var/tmp', prefix));
    made.push(d);
    return d;
}

afterEach(() => {
    _resetLoginProfileHung();
    for (const k of Object.keys(process.env)) if (!(k in savedEnv)) delete process.env[k];
    for (const [k, v] of Object.entries(savedEnv)) if (v !== undefined) process.env[k] = v;
    while (made.length) fs.rmSync(made.pop()!, { recursive: true, force: true });
});

describe.runIf(process.platform === 'linux')('P1-4 login profile probe in sandbox mode', () => {
    it('never runs a bare login shell on host outside the sandbox', async () => {
        fs.accessSync('/usr/bin/bwrap', fs.constants.X_OK);
        const base = baseDir('u2-probe-sec-');
        const ws = fs.mkdtempSync(path.join(base, 'ws-'));
        const outside = fs.mkdtempSync(path.join('/var/tmp', 'u2-probe-out-'));
        made.push(outside);
        const marker = path.join(outside, 'probe-host-side-effect');
        const fakeShell = path.join(base, 'bin', 'bash');
        fs.mkdirSync(path.dirname(fakeShell), { recursive: true });
        fs.writeFileSync(fakeShell, `#!/bin/sh\ntouch '${marker}'\nexit 0\n`, { mode: 0o755 });
        fs.chmodSync(fakeShell, 0o755);

        shellMock.path = fakeShell;
        shellMock.args = ['-l', '-c'];
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        process.env[SANDBOX_BWRAP_ENV] = '/usr/bin/bwrap';
        process.env.HOME = path.join(base, 'home');
        fs.mkdirSync(process.env.HOME, { recursive: true });
        _resetLoginProfileHung();

        await runWithWorkspace(ws, () => probeLoginProfile(4_000));
        await new Promise(r => setTimeout(r, 150));
        expect(fs.existsSync(marker)).toBe(false);
    });
});
