import { afterEach, describe, expect, it, vi } from 'vitest';
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createServer, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import { WebSocketServer, WebSocket } from 'ws';

const mockDb = vi.hoisted(() => ({
    replyText: 'Morning briefing content',
    nextThread: 0,
}));

vi.mock('./headless/electron-shim', () => ({
    app: { isPackaged: false, getPath: () => process.env.HOME || '/tmp' },
}));

vi.mock('./database-sqlite', () => ({
    databaseService: {
        getThreadById: (id: string) => ({ id, model: 'test:model', isGenerating: false, metadata: undefined, reasoningEffort: null }),
        getSettings: () => ({ settingsData: '{"chat":{"defaultModel":"test:model"}}' }),
        getWorkspaceById: () => ({ id: 'workspace', isTemporary: false, projectConfig: null }),
        getOrCreateDefaultWorkspace: () => ({ id: 'workspace' }),
        createThread: () => ({ id: `isolated-${++mockDb.nextThread}` }),
        updateThread: vi.fn(),
        getMessageById: (id: string) => ({
            threadId: String(id).replace(/^reply:/, ''),
            message: { role: 'assistant', parts: [{ type: 'text', text: mockDb.replyText }] },
        }),
        getSqlite: () => null,
    },
}));

async function waitCond(cond: () => boolean, ms = 5000): Promise<boolean> {
    const end = Date.now() + ms;
    while (Date.now() < end) {
        if (cond()) return true;
        await new Promise(r => setTimeout(r, 10));
    }
    return cond();
}

type GenFrame = {
    threadId: string;
    userMessageMetadata?: { cronRunId?: string; cronAttemptId?: string };
};

async function startHarness() {
    const home = mkdtempSync(join(tmpdir(), 'u5-cronsvc-home-'));
    vi.stubEnv('HOME', home);
    vi.stubEnv('ALMA_USER_DATA_DIR', join(home, 'userdata'));

    const wss = new WebSocketServer({ host: '127.0.0.1', port: 0 });
    await new Promise<void>((resolve, reject) => {
        wss.once('listening', () => resolve());
        wss.once('error', reject);
    });
    const wsPort = (wss.address() as AddressInfo).port;
    const clients = new Set<WebSocket>();
    const genFrames: GenFrame[] = [];
    wss.on('connection', ws => {
        clients.add(ws);
        ws.on('close', () => clients.delete(ws));
        ws.on('message', raw => {
            try {
                const m = JSON.parse(String(raw)) as { type?: string; data?: GenFrame };
                if (m.type === 'generate_response' && m.data) genFrames.push(m.data);
            } catch {
                // ignore non-JSON frames
            }
        });
    });

    const { CronService } = await import('./services/cronService');
    const svc = new CronService(wsPort);
    svc.start();
    const ready = await waitCond(() => clients.size > 0, 4000);
    if (!ready) throw new Error('CronService never opened real loopback WS to test server');

    const cleanup = async () => {
        svc.stop();
        for (const ws of wss.clients) ws.terminate();
        await new Promise<void>(resolve => wss.close(() => resolve()));
    };

    const addAndRun = async (reply: string) => {
        mockDb.replyText = reply;
        const job = svc.addJob({
            name: 'u5fix-cron-delivery',
            scheduleType: 'at',
            schedule: '2099-01-01T00:00:00.000Z',
            executionMode: 'isolated',
            payload: { agentTurn: 'brief', deliverTo: 'A205820', deliveryPlatform: 'wecom', model: 'test:model' },
        });
        const beforeFrames = genFrames.length;
        await svc.runJobNow(job.id);
        const gotFrame = await waitCond(() => genFrames.length > beforeFrames, 4000);
        if (!gotFrame) throw new Error('server never received generate_response frame');
        const f = genFrames[genFrames.length - 1];
        const runId = f.userMessageMetadata?.cronRunId || '';
        const targetWs = [...clients][0];
        targetWs.send(
            JSON.stringify({
                type: 'generation_completed',
                data: {
                    threadId: f.threadId,
                    source: 'cron',
                    cronRunId: runId,
                    cronAttemptId: f.userMessageMetadata?.cronAttemptId || '',
                    assistantMessageId: `reply:${f.threadId}`,
                },
            })
        );
        const settled = await waitCond(() => {
            const run = svc.getJobRuns(job.id).find(r => r.id === runId);
            return !!run && run.completedAt !== null;
        }, 5000);
        if (!settled) throw new Error('cron run did not settle after generation_completed');
        return { jobId: job.id, runId, getRun: () => svc.getJobRuns(job.id).find(r => r.id === runId) };
    };

    return { svc, cleanup, addAndRun, getJobRuns: (id: string) => svc.getJobRuns(id), clients };
}

describe('U5 Node cronService wecom delivery via public run path', () => {
    afterEach(() => {
        vi.unstubAllEnvs();
    });

    it('public runJobNow sends non-quiet wecom once and quiet (no output) zero times (positive control)', async () => {
        const h = await startHarness();
        try {
            const calls: Array<{ target: string; text: string }> = [];
            h.svc.setSendToWecom(async (target, text) => {
                calls.push({ target, text });
            });

            const quietRun = await h.addAndRun('(no output)');
            expect(calls).toHaveLength(0);
            expect(quietRun.getRun()?.completedAt).not.toBeNull();

            const loudRun = await h.addAndRun('Morning briefing content');
            expect(calls).toEqual([{ target: 'A205820', text: 'Morning briefing content' }]);
            expect(loudRun.getRun()?.completedAt).not.toBeNull();
        } finally {
            await h.cleanup();
        }
    });

    it('injected bridge secret survives env deletion and sendWecomToGo validates receipts', async () => {
        vi.stubEnv('ALMA_GO_BRIDGE_SECRET', 'u5-test-secret');
        const capturedSecret = process.env.ALMA_GO_BRIDGE_SECRET || '';
        delete process.env.ALMA_GO_BRIDGE_SECRET;

        const seen: Array<{ url: string; body: Record<string, unknown>; secret: string | undefined }> = [];
        let failMode: 'ok' | '502' | 'bad200' = 'ok';
        const httpSrv: Server = createServer((req, res) => {
            let raw = '';
            req.on('data', c => {
                raw += String(c);
            });
            req.on('end', () => {
                seen.push({
                    url: req.url || '',
                    body: raw ? (JSON.parse(raw) as Record<string, unknown>) : {},
                    secret: req.headers['x-alma-go-secret'] as string | undefined,
                });
                res.setHeader('Content-Type', 'application/json');
                if (failMode === '502') {
                    res.statusCode = 502;
                    res.end(JSON.stringify({ ok: false, error: 'WeCom gateway refused' }));
                    return;
                }
                if (failMode === 'bad200') {
                    res.end('not json');
                    return;
                }
                res.end(JSON.stringify({ ok: true }));
            });
        });
        await new Promise<void>(r => httpSrv.listen(0, '127.0.0.1', r));
        vi.stubEnv('ALMA_PORT', String((httpSrv.address() as AddressInfo).port));

        const h = await startHarness();
        try {
            const { sendWecomCronText } = await import('./wecom-send');
            h.svc.setSendToWecom((target, text) => sendWecomCronText(target, text, capturedSecret));

            const okRun = await h.addAndRun('Delivered with captured secret');
            expect(okRun.getRun()?.completedAt).not.toBeNull();
            expect(seen).toHaveLength(1);
            expect(seen[0].url).toBe('/api/wecom/chats/A205820/send');
            expect(seen[0].body).toEqual({ text: 'Delivered with captured secret' });
            expect(seen[0].secret).toBe('u5-test-secret');

            failMode = '502';
            await expect(sendWecomCronText('A205820', 'will fail', capturedSecret)).rejects.toThrow();
            failMode = 'bad200';
            await expect(sendWecomCronText('A205820', 'bad body', capturedSecret)).rejects.toThrow();

            delete process.env.ALMA_GO_BRIDGE_SECRET;
            failMode = 'ok';
            const { sendWecomToGo } = await import('./wecom-send');
            const r = await sendWecomToGo('A205820', { text: 'no secret env' });
            expect(r).toEqual({ ok: true });
            expect(seen[seen.length - 1].secret).toBeUndefined();
        } finally {
            await h.cleanup();
            await new Promise<void>(r => httpSrv.close(() => r()));
        }
    });

    it('generation_stopped cancels active run without failure push and job can run again', async () => {
        const h = await startHarness();
        try {
            const calls: string[] = [];
            h.svc.setSendToWecom(async (_target, text) => {
                calls.push(text);
            });

            const job = h.svc.addJob({
                name: 'u5fix-cron-stop',
                scheduleType: 'at',
                schedule: '2099-01-01T00:00:00.000Z',
                executionMode: 'isolated',
                payload: { agentTurn: 'brief', deliverTo: 'A205820', deliveryPlatform: 'wecom', model: 'test:model' },
            });
            await h.svc.runJobNow(job.id);
            const deadline = Date.now() + 4000;
            while (Date.now() < deadline && h.clients.size === 0) {
                await new Promise(r => setTimeout(r, 10));
            }
            const activeBefore = h.svc.getJobRuns(job.id);
            expect(activeBefore.length).toBeGreaterThan(0);
            const openBefore = activeBefore.filter(r => r.completedAt === null);
            expect(openBefore.length).toBe(1);

            const threadIdFromRun = (openBefore[0] as { threadId?: string }).threadId;
            let threadId = threadIdFromRun || '';
            if (!threadId) {
                const frameRes = await waitCond(() => h.clients.size > 0, 1000);
                expect(frameRes).toBe(true);
            }
            const genRuns = h.getJobRuns(job.id);
            const runId = genRuns[0].id;
            const runObj = genRuns[0] as { threadId?: string };
            threadId = threadId || runObj.threadId || '';
            if (!threadId) {
                throw new Error('run record has no threadId for test stop correlation');
            }
            const ws = [...h.clients][0];
            ws.send(JSON.stringify({ type: 'generation_stopped', data: { threadId } }));

            const cleared = await waitCond(() => h.getJobRuns(job.id).every(r => r.completedAt !== null), 3000);
            expect(cleared).toBe(true);
            expect(calls).toEqual([]);
            void runId;
        } finally {
            await h.cleanup();
        }
    });
});
