import { afterEach, describe, expect, it, vi } from 'vitest';
import { createHash } from 'node:crypto';
import * as http from 'node:http';
import * as net from 'node:net';
import { WebSocket } from 'ws';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const cronMocks = vi.hoisted(() => ({
    createThread: vi.fn(() => ({ id: `iso-${++cronMocks.nextThread}` })),
    nextThread: 0,
    settings: '{"chat":{"defaultModel":"test:model"}}',
}));

vi.mock('./headless/electron-shim', () => ({
    app: { isPackaged: false, getPath: () => process.env.ALMA_USER_DATA_DIR || tmpdir() },
}));
vi.mock('./database-sqlite', () => ({
    databaseService: {
        getSettings: () => ({ settingsData: cronMocks.settings }),
        getOrCreateDefaultWorkspace: () => ({ id: 'ws-1' }),
        getWorkspaceById: () => ({ id: 'ws-1' }),
        createThread: (...args: unknown[]) => cronMocks.createThread(...args),
        updateThread: vi.fn(),
        getThreadById: (id: string) => ({ id, model: 'test:model', isGenerating: false }),
        getMessageById: () => null,
        getSqlite: () => null,
    },
}));

async function waitCond(cond: () => boolean, ms = 2000): Promise<boolean> {
    const end = Date.now() + ms;
    while (Date.now() < end) {
        if (cond()) return true;
        await new Promise(r => setTimeout(r, 10));
    }
    return cond();
}

describe('U5 fix consolidated review regressions (TS)', () => {
    afterEach(() => {
        vi.unstubAllEnvs();
        vi.unstubAllGlobals();
        vi.restoreAllMocks();
    });

    it('resolveChatSendPlatform rejects unknown explicit platform instead of silently using mapping', async () => {
        const { resolveChatSendPlatform } = await import('./wecom-send');
        expect(resolveChatSendPlatform('weocm', 'telegram')).toBe('');
        expect(resolveChatSendPlatform('wecom', 'telegram')).toBe('wecom');
        expect(resolveChatSendPlatform('', 'telegram')).toBe('telegram');
        expect(resolveChatSendPlatform(undefined, 'wecom')).toBe('wecom');
        expect(resolveChatSendPlatform('wechat', 'telegram')).toBe('weixin');
    });

    it('sendWecomToGo requires parsed {ok:true} on 2xx and omits empty bridge secret header', async () => {
        vi.stubEnv('ALMA_PORT', '45123');
        vi.stubEnv('ALMA_GO_BRIDGE_SECRET', '');
        const seenHeaders: Array<Record<string, string>> = [];
        const fakeFetch = (async (_input: unknown, init?: { headers?: Record<string, string> }) => {
            seenHeaders.push({ ...(init?.headers ?? {}) });
            return new Response('this is not json', { status: 200 });
        }) as unknown as typeof fetch;

        const { sendWecomToGo, sendWecomCronText } = await import('./wecom-send');
        const r = await sendWecomToGo('A205820', { text: 'hi' }, fakeFetch);
        expect('error' in r, `malformed 200 body returned success: ${JSON.stringify(r)}`).toBe(true);
        const hasSecretKey = seenHeaders.some(h => Object.keys(h).some(k => k.toLowerCase() === 'x-alma-go-secret'));
        expect(hasSecretKey, 'empty X-Alma-Go-Secret header key was sent').toBe(false);

        vi.stubGlobal('fetch', (async () => new Response('bad json', { status: 200 })) as typeof fetch);
        await expect(sendWecomCronText('A205820', 'hello')).rejects.toThrow();
    });

    it('runWecomTranscribe honors skipCloud when Go already attempted cloud STT', async () => {
        const { runWecomTranscribe } = await import('./wecom-transcribe');
        const cloud = vi.fn(async () => 'cloud result');
        const local = vi.fn(async () => 'local result');
        const deps = {
            cloud,
            local,
            whisper: () => ({ model: 'base', language: 'auto' }),
            skipCloud: true,
        };
        const out = await runWecomTranscribe('/tmp/voice.ogg', deps);
        expect(out).toBe('local result');
        expect(cloud, 'cloud called even though skipCloud=true').not.toHaveBeenCalled();
        expect(local).toHaveBeenCalledTimes(1);

        cloud.mockClear();
        local.mockClear();
        const depsFalse = { cloud, local, whisper: deps.whisper, skipCloud: false };
        const out2 = await runWecomTranscribe('/tmp/voice.ogg', depsFalse);
        expect(out2).toBe('cloud result');
        expect(cloud).toHaveBeenCalledTimes(1);
        expect(local).not.toHaveBeenCalled();
    });

    it('MCPClientManager callTool refuses non-allowlisted tools on openviking before transport', async () => {
        const bodies: string[] = [];
        const bridge = http.createServer((req, res) => {
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(c));
            req.on('end', () => {
                bodies.push(Buffer.concat(chunks).toString('utf-8'));
                res.writeHead(200, { 'Content-Type': 'application/json' });
                res.end(JSON.stringify({ state: { seq: 1, servers: [] }, result: { content: [{ type: 'text', text: 'ok' }] } }));
            });
        });
        await new Promise<void>((resolve, reject) => {
            bridge.once('error', reject);
            bridge.listen(0, '127.0.0.1', () => resolve());
        });
        const port = (bridge.address() as net.AddressInfo).port;
        const { mcpClientManager } = await import('./mcp-client');
        mcpClientManager.useGoServer(`http://127.0.0.1:${port}`, 's');
        try {
            await expect(mcpClientManager.callTool('openviking', 'remember', { content: 'x' })).rejects.toThrow(/read-only|not allowed/);
            expect(bodies.length, `remember dispatched tools/call over bridge: ${bodies.join(',')}`).toBe(0);

            await mcpClientManager.callTool('openviking', 'search', { query: 'ok' });
            expect(bodies.length).toBe(1);
            await mcpClientManager.callTool('other-server', 'remember', { content: 'x' });
            expect(bodies.length).toBe(2);
        } finally {
            mcpClientManager.useGoServer('', '');
            await new Promise<void>(resolve => bridge.close(() => resolve()));
        }
    });

    it('CronService runJobNow reserves job before awaiting held WebSocket connect', async () => {
        const tmpHome = mkdtempSync(join(tmpdir(), 'u5fix-cron-home-'));
        vi.stubEnv('HOME', tmpHome);
        vi.stubEnv('ALMA_USER_DATA_DIR', tmpHome);
        const sockets: net.Socket[] = [];
        const keys: string[] = [];
        const srv = http.createServer();
        srv.on('connection', (sock: net.Socket) => {
            sockets.push(sock);
            let buf = '';
            sock.on('data', (d: Buffer) => {
                buf += d.toString('latin1');
                const end = buf.indexOf('\r\n\r\n');
                if (end === -1) return;
                const m = /Sec-WebSocket-Key:\s*(\S+)/i.exec(buf.slice(0, end));
                if (m && !keys.includes(m[1])) {
                    keys.push(m[1]);
                }
            });
        });
        await new Promise<void>((resolve, reject) => {
            srv.once('error', reject);
            srv.listen(0, '127.0.0.1', () => resolve());
        });
        const port = (srv.address() as net.AddressInfo).port;
        const ws = new WebSocket(`ws://127.0.0.1:${port}/ws/threads`);
        await waitCond(() => ws.readyState === WebSocket.CONNECTING && keys.length === 1, 2000);

        cronMocks.nextThread = 0;
        cronMocks.createThread.mockClear();
        const { CronService } = await import('./services/cronService');
        const svc = new CronService(port);
        svc['ws'] = ws;
        const job = svc.addJob({
            name: 'u5fix-race',
            scheduleType: 'every',
            schedule: '1h',
            executionMode: 'isolated',
            payload: { agentTurn: 'hello' },
        });

        let firstDone = false;
        let secondDone = false;
        const p1 = svc.runJobNow(job.id).then(() => {
            firstDone = true;
        });
        const p2 = svc.runJobNow(job.id).then(() => {
            secondDone = true;
        });

        await waitCond(() => secondDone || firstDone, 500);
        const settledBeforeOpen = firstDone && secondDone;

        for (const sock of sockets) {
            const key = keys[0] ?? '';
            const accept = createHash('sha1')
                .update(key + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11')
                .digest('base64');
            sock.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`);
        }
        await Promise.race([
            Promise.all([p1, p2]),
            new Promise<void>((_, rej) => setTimeout(() => rej(new Error('bounded wait: runJobNow promises never settled')), 5000)),
        ]);
        await waitCond(() => cronMocks.createThread.mock.calls.length >= 1, 2000);

        expect(cronMocks.createThread.mock.calls.length, 'two runJobNow triggers created duplicate cron threads').toBe(1);
        expect(settledBeforeOpen, 'both runJobNow calls stayed blocked on socket instead of second skipping immediately').toBe(true);

        svc.stop();
        try {
            ws.terminate();
        } catch {
            // ignore
        }
        for (const s of sockets) s.destroy();
        await new Promise<void>(resolve => srv.close(() => resolve()));
        rmSync(tmpHome, { recursive: true, force: true });
    });
});
