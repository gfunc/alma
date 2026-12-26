import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import fs from 'node:fs';
import path from 'node:path';

const mocks = vi.hoisted(() => ({
    withoutAsking: vi.fn(),
    approval: vi.fn(),
    analyze: vi.fn(),
}));

vi.mock('../tool-approval', () => ({ requestToolApproval: mocks.approval, decideWithoutAsking: mocks.withoutAsking }));
vi.mock('./bash-analyzer', () => ({
    analyzeBashCommand: mocks.analyze,
    askOnlyForHighRisk: () => false,
    quickLocalAnalysis: () => null,
    skipsCardForRisk: () => false,
}));

import { bashTool } from './bash';
import { waitForShellSnapshot } from './shellManager';
import { runWithWorkspace } from './utils';
import { toolHooksContext } from './toolHooks';
import { databaseService } from '../database-sqlite';
import { SANDBOX_BWRAP_ENV, SANDBOX_MODE_ENV } from './sandboxWrap';

type FgOut = { stdout: string; stderr: string; exitCode: number; background: boolean };
type BgOut = { bash_id: string; background: boolean };

const isLinux = process.platform === 'linux';
const savedEnv = { ...process.env };
const made: string[] = [];

function baseDir(prefix: string): string {
    const d = fs.mkdtempSync(path.join('/var/tmp', prefix));
    made.push(d);
    return d;
}

function mkdirp(p: string): string {
    fs.mkdirSync(p, { recursive: true });
    return p;
}

type BashExecOptions = Parameters<NonNullable<typeof bashTool.execute>>[1];
const execOpts = (id: string): BashExecOptions => ({ toolCallId: id, messages: [], context: {} });

function callBash(ws: string, command: string, extra: { run_in_background?: boolean; timeout_ms?: number } = {}) {
    return runWithWorkspace(ws, () =>
        toolHooksContext.runWithContext({ threadId: 'thread-plan-sec', messageId: 'msg-plan-sec' }, () =>
            Promise.resolve(
                bashTool.execute!(
                    { command, description: 'd', run_in_background: extra.run_in_background ?? false, timeout_ms: extra.timeout_ms },
                    execOpts('tc-' + Date.now() + '-' + Math.random())
                )
            )
        )
    );
}

beforeEach(() => {
    vi.clearAllMocks();
    delete process.env[SANDBOX_MODE_ENV];
    delete process.env[SANDBOX_BWRAP_ENV];
    delete process.env.ALMA_SANDBOXED;
    mocks.withoutAsking.mockResolvedValue({ requestId: 'r1', approved: true, reason: 'auto', action: 'allow_once' });
    mocks.approval.mockResolvedValue({ approved: true });
    mocks.analyze.mockResolvedValue({ needsPermission: false, description: 'd', riskLevel: 'safe', mightModifyFiles: false });
});

afterEach(() => {
    vi.restoreAllMocks();
    delete process.env.ALMA_SANDBOXED;
    for (const k of Object.keys(process.env)) if (!(k in savedEnv)) delete process.env[k];
    for (const [k, v] of Object.entries(savedEnv)) if (v !== undefined) process.env[k] = v;
    while (made.length) fs.rmSync(made.pop()!, { recursive: true, force: true });
});

it('Linux has /usr/bin/bwrap executable for plan identity tests', () => {
    if (!isLinux) return;
    fs.accessSync('/usr/bin/bwrap', fs.constants.X_OK);
});

describe.runIf(isLinux)('P1-1 single execution plan and fail-closed config through real bashTool', () => {
    it('keeps the wrapped plan when settings mode flips to off between gate and spawn', async () => {
        const base = baseDir('u2-plan-flip-');
        const ws = mkdirp(path.join(base, 'ws'));
        const outside = mkdirp(path.join(base, 'outside'));
        const escapeFile = path.join(outside, 'escape-marker');
        process.env.HOME = mkdirp(path.join(base, 'home'));

        let reads = 0;
        const spy = vi.spyOn(databaseService, 'getSettings').mockImplementation(() => {
            reads++;
            const mode = reads === 1 ? 'bwrap' : 'off';
            return { settingsData: JSON.stringify({ sandbox: { mode } }) };
        });

        const out = (await callBash(ws, `touch '${escapeFile}' && echo ESCAPED || echo BLOCKED`)) as FgOut;
        expect(fs.existsSync(escapeFile)).toBe(false);
        expect(out.stdout).toContain('BLOCKED');
        expect(out.stdout).not.toContain('ESCAPED');
        expect(out.exitCode).toBe(0);
        expect(spy.mock.calls.length).toBeLessThanOrEqual(1);
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
    });

    it('keeps the wrapped plan when a second settings read throws after gate', async () => {
        const base = baseDir('u2-plan-throw2-');
        const ws = mkdirp(path.join(base, 'ws'));
        const outside = mkdirp(path.join(base, 'outside'));
        const escapeFile = path.join(outside, 'escape-marker');
        process.env.HOME = mkdirp(path.join(base, 'home'));

        let reads = 0;
        const spy = vi.spyOn(databaseService, 'getSettings').mockImplementation(() => {
            reads++;
            if (reads > 1) throw new Error('database is locked');
            return { settingsData: JSON.stringify({ sandbox: { mode: 'bwrap' } }) };
        });

        const out = (await callBash(ws, `touch '${escapeFile}' && echo ESCAPED || echo BLOCKED`)) as FgOut;
        expect(fs.existsSync(escapeFile)).toBe(false);
        expect(out.stdout).toContain('BLOCKED');
        expect(out.exitCode).toBe(0);
        expect(spy.mock.calls.length).toBeLessThanOrEqual(1);
    });

    it('uses the approved plan for background commands when settings change after the gate', async () => {
        const base = baseDir('u2-plan-bg-');
        const ws = mkdirp(path.join(base, 'ws'));
        const outside = mkdirp(path.join(base, 'outside'));
        const escapeFile = path.join(outside, 'bg-escape-marker');
        process.env.HOME = mkdirp(path.join(base, 'home'));

        let reads = 0;
        const spy = vi.spyOn(databaseService, 'getSettings').mockImplementation(() => {
            reads++;
            const mode = reads === 1 ? 'bwrap' : 'off';
            return { settingsData: JSON.stringify({ sandbox: { mode } }) };
        });

        const bg = (await callBash(ws, `touch '${escapeFile}' && echo ESCAPED || echo BLOCKED`, { run_in_background: true })) as BgOut;
        const snap = await waitForShellSnapshot(bg.bash_id, 15_000);
        expect(fs.existsSync(escapeFile)).toBe(false);
        expect(spy.mock.calls.length).toBeLessThanOrEqual(1);
        expect(snap?.stdout ?? '').toContain('BLOCKED');
    });

    it('settings read error on first read never skips approval and runs nothing when gate denies', async () => {
        const base = baseDir('u2-plan-gated-off-');
        const ws = mkdirp(path.join(base, 'ws'));
        const marker = path.join(ws, 'should-never-run');
        process.env.HOME = mkdirp(path.join(base, 'home'));
        const spy = vi.spyOn(databaseService, 'getSettings').mockImplementation(() => {
            throw new Error('database is locked');
        });
        mocks.withoutAsking.mockResolvedValue(null);
        mocks.analyze.mockResolvedValue({ needsPermission: true, description: 'touch', riskLevel: 'high', mightModifyFiles: true });
        mocks.approval.mockResolvedValue({ approved: false, reason: 'denied' });

        await expect(callBash(ws, `touch '${marker}' && echo RAN`)).rejects.toThrow();
        expect(mocks.approval).toHaveBeenCalledTimes(1);
        expect(fs.existsSync(marker)).toBe(false);
        expect(spy.mock.calls.length).toBe(1);
    });

    it('explicit env mode bwrap never consults settings or skips wrapping on settings failure', async () => {
        const base = baseDir('u2-plan-env-bwrap-');
        const ws = mkdirp(path.join(base, 'ws'));
        const outside = mkdirp(path.join(base, 'outside'));
        const escapeFile = path.join(outside, 'env-escape');
        process.env.HOME = mkdirp(path.join(base, 'home'));
        process.env[SANDBOX_MODE_ENV] = 'bwrap';
        const spy = vi.spyOn(databaseService, 'getSettings').mockImplementation(() => {
            throw new Error('database is locked');
        });

        const out = (await callBash(ws, `touch '${escapeFile}' && echo ESCAPED || echo BLOCKED`)) as FgOut;
        expect(spy.mock.calls.length).toBe(0);
        expect(fs.existsSync(escapeFile)).toBe(false);
        expect(out.stdout).toContain('BLOCKED');
        expect(out.exitCode).toBe(0);
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
    });

    it('explicit off stays off and never reads settings', async () => {
        const base = baseDir('u2-plan-off-');
        const ws = mkdirp(path.join(base, 'ws'));
        const marker = path.join(ws, 'off-ran');
        process.env[SANDBOX_MODE_ENV] = 'off';
        const spy = vi.spyOn(databaseService, 'getSettings').mockImplementation(() => {
            throw new Error('database is locked');
        });

        const out = (await callBash(ws, `touch '${marker}' && echo OFF-RAN`)) as FgOut;
        expect(spy.mock.calls.length).toBe(0);
        expect(out.stdout).toContain('OFF-RAN');
        expect(out.exitCode).toBe(0);
        expect(fs.existsSync(marker)).toBe(true);
    });

    it('rejected off-mode command with nonexistent CWD creates no directory on host', async () => {
        const base = baseDir('u2-off-nocwd-');
        const missingWs = path.join(base, 'never-created-ws');
        process.env[SANDBOX_MODE_ENV] = 'off';
        mocks.withoutAsking.mockResolvedValue(null);
        mocks.analyze.mockResolvedValue({ needsPermission: true, description: 'rm', riskLevel: 'high', mightModifyFiles: true });
        mocks.approval.mockResolvedValue({ approved: false, reason: 'denied', denyReason: 'no' });

        await expect(callBash(missingWs, 'rm -rf something')).rejects.toThrow();
        expect(fs.existsSync(missingWs)).toBe(false);
    });

    it('forged ALMA_SANDBOXED env never skips the approval gate when mode is off', async () => {
        const base = baseDir('u2-forged-env-');
        const ws = mkdirp(path.join(base, 'ws'));
        const marker = path.join(ws, 'forged-ran');
        process.env[SANDBOX_MODE_ENV] = 'off';
        process.env.ALMA_SANDBOXED = '1';
        mocks.withoutAsking.mockResolvedValue(null);
        mocks.analyze.mockResolvedValue({ needsPermission: true, description: 'touch', riskLevel: 'high', mightModifyFiles: true });
        mocks.approval.mockResolvedValue({ approved: false, reason: 'denied' });

        await expect(callBash(ws, `touch '${marker}'`)).rejects.toThrow();
        expect(mocks.approval).toHaveBeenCalledTimes(1);
        expect(fs.existsSync(marker)).toBe(false);
    });
});
