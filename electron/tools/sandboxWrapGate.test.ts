import { afterEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => ({
    sandboxed: vi.fn<() => boolean>(),
    runFg: vi.fn(async () => ({ stdout: '', stderr: '', exitCode: 0, durationMs: 1, timedOut: false })),
    startBg: vi.fn(async () => ({ id: 'bg1', command: 'rm -rf x', description: '', startedAt: 'now' })),
    withoutAsking: vi.fn(),
    approval: vi.fn(),
    analyze: vi.fn(async () => ({ needsPermission: false, description: 'does nothing', riskLevel: 'safe', mightModifyFiles: false })),
}));

vi.mock('./shellManager', () => ({
    bashCommandIsSandboxed: mocks.sandboxed,
    runForegroundCommand: mocks.runFg,
    startBackgroundCommand: mocks.startBg,
}));
vi.mock('./bash-analyzer', () => ({
    analyzeBashCommand: mocks.analyze,
    askOnlyForHighRisk: () => false,
    quickLocalAnalysis: () => null,
    skipsCardForRisk: () => false,
}));
vi.mock('../tool-approval', () => ({ requestToolApproval: mocks.approval, decideWithoutAsking: mocks.withoutAsking }));
vi.mock('../channels/channel-mapping', () => ({
    channelMappingService: { getMappingByThreadId: () => undefined, getAnyMappingByThreadId: () => undefined },
}));

import { bashTool } from './bash';
import { toolHooksContext } from './toolHooks';

// The Bash tool's approval gate (spec 4.10): a command the shell manager
// will run inside the sandbox asks nobody; a command that runs bare asks,
// whatever the environment says; and when the sandbox is on but cannot
// wrap, nothing runs at all.

const run = (command: string, runInBackground = false) =>
    toolHooksContext.runWithContext({ threadId: 'thread1', messageId: 'm1' }, () =>
        bashTool.execute!({ command, description: 'd', run_in_background: runInBackground }, { toolCallId: 'c1', messages: [] } as never)
    ) as Promise<{ stdout: string; background: boolean }>;

afterEach(() => {
    vi.resetAllMocks();
    mocks.sandboxed.mockReturnValue(false);
    mocks.runFg.mockImplementation(async () => ({ stdout: '', stderr: '', exitCode: 0, durationMs: 1, timedOut: false }));
    mocks.startBg.mockImplementation(async () => ({ id: 'bg1', command: 'rm -rf x', description: '', startedAt: 'now' }));
    mocks.analyze.mockImplementation(async () => ({ needsPermission: false, description: 'does nothing', riskLevel: 'safe', mightModifyFiles: false }));
    delete process.env.ALM_SANDBOXED;
});

describe('Bash approval gate and the sandbox', () => {
    it('does not ask for a command the shell manager runs in the sandbox', async () => {
        mocks.sandboxed.mockReturnValue(true);
        const out = await run('rm -rf x');
        expect(out.background).toBe(false);
        expect(mocks.runFg).toHaveBeenCalledTimes(1);
        expect(mocks.runFg.mock.calls[0][0]).toBe('rm -rf x');
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
        expect(mocks.analyze).not.toHaveBeenCalled();
        expect(mocks.approval).not.toHaveBeenCalled();
    });

    it('asks for a command that runs bare, whatever the environment says', async () => {
        mocks.sandboxed.mockReturnValue(false);
        process.env.ALM_SANDBOXED = '1';
        await run('rm -rf x');
        expect(mocks.withoutAsking).toHaveBeenCalledTimes(1);
        expect(mocks.withoutAsking.mock.calls[0][0]).toMatchObject({ source: 'bash', metadata: { command: 'rm -rf x', toolCallId: 'c1' } });
        expect(mocks.runFg).toHaveBeenCalledTimes(1);
    });

    it('runs nothing and asks nobody when the sandbox cannot wrap the command', async () => {
        mocks.sandboxed.mockImplementation(() => {
            throw new Error('The sandbox is on: bwrap is not executable at /nonexistent/bwrap');
        });
        await expect(run('rm -rf x')).rejects.toThrow('bwrap is not executable');
        expect(mocks.runFg).not.toHaveBeenCalled();
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
    });

    it('gives a background command in the sandbox the same pass', async () => {
        mocks.sandboxed.mockReturnValue(true);
        const out = await run('rm -rf x', true);
        expect(out.background).toBe(true);
        expect(mocks.startBg).toHaveBeenCalledTimes(1);
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
    });
});
