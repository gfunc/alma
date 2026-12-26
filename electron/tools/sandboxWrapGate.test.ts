import { afterEach, describe, expect, it, vi } from 'vitest';

import type { ShellSpawnPlan } from './shellManager';

const mocks = vi.hoisted(() => ({
    prepare: vi.fn(),
    planFor: vi.fn(),
    runFg: vi.fn(async (_command: string, _timeoutMs?: number, _onStream?: unknown, _options?: { plan?: ShellSpawnPlan }) => ({
        stdout: '',
        stderr: '',
        exitCode: 0,
        durationMs: 1,
        timedOut: false,
    })),
    startBg: vi.fn(
        async (
            _command: string,
            _description?: string,
            _timeoutMs?: number,
            _originThreadId?: string,
            _extraEnv?: Record<string, string>,
            _plan?: ShellSpawnPlan
        ) => ({ id: 'bg1', command: 'rm -rf x', description: '', startedAt: 'now' })
    ),
    withoutAsking: vi.fn(),
    approval: vi.fn(),
    analyze: vi.fn(async () => ({ needsPermission: false, description: 'does nothing', riskLevel: 'safe', mightModifyFiles: false })),
}));

vi.mock('./shellManager', () => ({
    prepareBashCommand: mocks.prepare,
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

type GateOut = { stdout: string; background: boolean };
type ExecOpts = Parameters<NonNullable<typeof bashTool.execute>>[1];

function shellPlan(command: string): ShellSpawnPlan {
    return { file: '/usr/bin/bwrap', args: ['--', '/bin/bash', '-c', command], cwd: '/tmp', env: { ...process.env }, label: 'sandbox', sandboxed: true };
}

function run(command: string, runInBackground = false): Promise<GateOut> {
    const opts: ExecOpts = { toolCallId: 'c1', messages: [], context: {} };
    return toolHooksContext.runWithContext({ threadId: 'thread1', messageId: 'm1' }, async () => {
        const r = await bashTool.execute!({ command, description: 'd', run_in_background: runInBackground }, opts);
        return r as GateOut;
    });
}

function usePlan(sandboxed: boolean): void {
    mocks.prepare.mockReturnValue({ sandboxed, planFor: mocks.planFor });
    mocks.planFor.mockImplementation((command: string) => shellPlan(command));
}

afterEach(() => {
    vi.resetAllMocks();
    usePlan(false);
    mocks.withoutAsking.mockResolvedValue(undefined);
    delete process.env.ALMA_SANDBOXED;
});

describe('Bash approval gate and the sandbox', () => {
    it('does not ask for a command whose prepared plan runs in the sandbox and passes that plan to the foreground spawn', async () => {
        usePlan(true);
        const out = await run('rm -rf x');
        expect(out.background).toBe(false);
        expect(mocks.prepare).toHaveBeenCalledTimes(1);
        expect(mocks.runFg).toHaveBeenCalledTimes(1);
        const opts = mocks.runFg.mock.calls[0]?.[3];
        expect(opts?.plan?.sandboxed).toBe(true);
        expect(opts?.plan?.file).toBe('/usr/bin/bwrap');
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
        expect(mocks.analyze).not.toHaveBeenCalled();
        expect(mocks.approval).not.toHaveBeenCalled();
    });

    it('asks for a command that runs bare, whatever ALMA_SANDBOXED says', async () => {
        usePlan(false);
        process.env.ALMA_SANDBOXED = '1';
        mocks.withoutAsking.mockResolvedValue(undefined);
        mocks.analyze.mockResolvedValue({ needsPermission: true, description: 'rm', riskLevel: 'high', mightModifyFiles: true });
        mocks.approval.mockResolvedValue({ approved: false, reason: 'denied' });
        await expect(run('rm -rf x')).rejects.toThrow();
        expect(mocks.withoutAsking).toHaveBeenCalledTimes(1);
        expect(mocks.approval).toHaveBeenCalledTimes(1);
        expect(mocks.runFg).not.toHaveBeenCalled();
    });

    it('runs nothing and asks nobody when preparing the sandbox plan throws', async () => {
        mocks.prepare.mockImplementation(() => {
            throw new Error('The sandbox is on: bwrap is not executable at /nonexistent/bwrap');
        });
        await expect(run('rm -rf x')).rejects.toThrow('bwrap is not executable');
        expect(mocks.runFg).not.toHaveBeenCalled();
        expect(mocks.startBg).not.toHaveBeenCalled();
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
    });

    it('gives a background command in the sandbox the same plan', async () => {
        usePlan(true);
        const out = await run('rm -rf x', true);
        expect(out.background).toBe(true);
        expect(mocks.startBg).toHaveBeenCalledTimes(1);
        const bgPlan = mocks.startBg.mock.calls[0]?.[5];
        expect(bgPlan?.sandboxed).toBe(true);
        expect(bgPlan?.file).toBe('/usr/bin/bwrap');
        expect(mocks.withoutAsking).not.toHaveBeenCalled();
    });
});
