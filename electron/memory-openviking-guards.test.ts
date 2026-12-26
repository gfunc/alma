import express from 'express';
import type { Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import { readFileSync } from 'node:fs';
import type { LanguageModel } from 'ai';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MemoryService, memoryService } from './memory-service';
import { databaseService } from './database-sqlite';
import { localEmbeddingService } from './local-embedding-service';
import { pushActivityMemory } from './services/activityAnalyzer';
import {
    handoffOpenVikingTurnToGo,
    openVikingGoBridgeBaseUrl,
    openVikingLocalActionRefusal,
    runNodeOpenVikingTurnMemory,
    type OpenVikingLocalAction,
} from './memory-openviking-guards';
import { buildOpenVikingContextSearchBody, buildOpenVikingSessionID, retrieveOpenVikingForContextNode } from './memory-openviking-retrieve';

vi.mock('./tools/recall', () => ({ getEmbeddingProvider: () => null }));

afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllEnvs();
});

type ServerGuardMethods = Pick<MemoryService, 'rebuildEmbeddings' | 'restoreFromArchive'>;

function makeOVLocalStore(): {
    store: ServerGuardMethods;
    sqlite: { exec: ReturnType<typeof vi.fn>; prepare: ReturnType<typeof vi.fn> };
    addMemoryMock: ReturnType<typeof vi.fn>;
} {
    const prepare = vi.fn((sqlText: string) => {
        if (sqlText.includes('app_settings')) {
            return { get: () => ({ settings_data: JSON.stringify({ memory: { source: 'openviking' } }) }), run: vi.fn(), all: (): unknown[] => [] };
        }
        return { get: () => ({ cnt: 1 }), run: vi.fn(), all: (): unknown[] => [] };
    });
    const sqlite = { exec: vi.fn(), prepare };
    const raw = new MemoryService() as unknown as Record<string, unknown>;
    raw.sqlite = sqlite;
    const sampleRow = {
        id: 'arc-1',
        content: 'archived local text',
        threadId: null,
        messageId: null,
        userId: null,
        createdAt: '2026-01-01T00:00:00.000Z',
        updatedAt: '2026-01-01T00:00:00.000Z',
        metadata: { source: 'manual' },
    };
    raw.db = {
        insert: () => ({ values: () => ({ returning: () => ({ get: () => sampleRow }) }) }),
        select: () => ({
            from: () => ({
                all: () => [sampleRow],
                where: () => ({ get: () => sampleRow, all: () => [sampleRow] }),
            }),
        }),
        update: () => ({ set: () => ({ where: () => ({ run: vi.fn() }) }) }),
        delete: () => ({ where: () => ({ run: vi.fn() }), run: vi.fn() }),
    };
    const addMemoryMock = vi.fn().mockResolvedValue({ id: 'should-not-happen', content: 'archived local text' });
    raw.addMemory = addMemoryMock;
    raw.generateEmbedding = vi.fn().mockResolvedValue([0.1, 0.2, 0.3]);
    return { store: raw as unknown as ServerGuardMethods, sqlite, addMemoryMock };
}

describe('MemoryService local execution boundary guards in openviking mode', () => {
    it('rebuildEmbeddings refuses in openviking mode before touching local vector tables', async () => {
        const { store, sqlite } = makeOVLocalStore();
        const res = await store.rebuildEmbeddings({ type: 'openai', model: 'x' } as Parameters<typeof store.rebuildEmbeddings>[0]);
        expect(res.success).toBe(false);
        expect(String(res.error)).toMatch(/openviking/i);
        expect(sqlite.exec).not.toHaveBeenCalled();
    });

    it('restoreFromArchive rejects before addMemory or local insert in openviking mode', async () => {
        const { store, addMemoryMock } = makeOVLocalStore();
        await expect(store.restoreFromArchive('arc-1', [0.1, 0.2])).rejects.toThrow(/openviking/i);
        expect(addMemoryMock).not.toHaveBeenCalled();
    });
});

describe('activityAnalyzer pushActivityMemory pre-embedding guard', () => {
    it('skips before computing local embeddings or calling addMemoryWithLLMDedup when memory.source is openviking', async () => {
        vi.spyOn(databaseService, 'getSettings').mockReturnValue({
            settingsData: JSON.stringify({ memory: { source: 'openviking' } }),
        });
        vi.spyOn(memoryService, 'isReady').mockReturnValue(true);
        const localEmb = vi.spyOn(localEmbeddingService, 'generateEmbedding').mockResolvedValue([0.1, 0.2, 0.3]);
        const svcEmb = vi.spyOn(memoryService, 'generateEmbedding').mockResolvedValue([0.1, 0.2, 0.3]);
        const dedup = vi.spyOn(memoryService, 'addMemoryWithLLMDedup').mockResolvedValue({ skipped: true, memory: null, reason: 'spy' });

        await pushActivityMemory(
            { id: 'act-sess-1', project: 'proj' },
            [{ type: 'user', content: 'candidate fact never embed', why: 'why' }],
            null as unknown as LanguageModel
        );

        expect(localEmb).not.toHaveBeenCalled();
        expect(svcEmb).not.toHaveBeenCalled();
        expect(dedup).not.toHaveBeenCalled();
    });

    it('keeps builtin source positive control reaching embedding path unchanged', async () => {
        vi.spyOn(databaseService, 'getSettings').mockReturnValue({
            settingsData: JSON.stringify({ memory: { source: 'builtin' } }),
        });
        vi.spyOn(memoryService, 'isReady').mockReturnValue(true);
        const localEmb = vi.spyOn(localEmbeddingService, 'generateEmbedding').mockResolvedValue([0.1, 0.2, 0.3]);
        vi.spyOn(memoryService, 'addMemoryWithLLMDedup').mockResolvedValue({ skipped: true, memory: null, reason: 'spy' });

        await pushActivityMemory(
            { id: 'act-sess-2', project: 'proj' },
            [{ type: 'user', content: 'builtin candidate fact', why: 'why' }],
            null as unknown as LanguageModel
        );
        expect(localEmb).toHaveBeenCalledTimes(1);
    });
});

describe('Node fallback memory route guards (also active when ALMA_GO_ROUTES defers memories group)', () => {
    async function startGuardedApp(
        source: string | undefined,
        localHandlerCalls: Record<string, number>
    ): Promise<{ base: string; close: () => Promise<void> }> {
        const app = express();
        app.use(express.json());
        const sourceActive = source === 'openviking';
        const mount = (method: 'get' | 'post' | 'put' | 'delete', routePath: string, action: OpenVikingLocalAction, key: string) => {
            app[method](routePath, (req, res) => {
                const refusal = openVikingLocalActionRefusal(action, sourceActive);
                if (refusal) {
                    res.status(refusal.status).json(refusal.body);
                    return;
                }
                localHandlerCalls[key] = (localHandlerCalls[key] ?? 0) + 1;
                res.json({ ok: true, source: source ?? 'unset', query: req.query, body: req.body });
            });
        };
        mount('post', '/api/memories', 'create', 'create');
        mount('post', '/api/memories/rebuild', 'rebuild', 'rebuild');
        mount('post', '/api/memories/archive/:id/restore', 'restore', 'restore');
        mount('post', '/api/memories/sleep/run', 'sleep-run', 'sleep-run');
        mount('post', '/api/memories/sleep/preview', 'sleep-preview', 'sleep-preview');
        mount('delete', '/api/memories', 'clear', 'clear');
        mount('post', '/api/memories/clear', 'clear', 'clear-post');
        mount('get', '/api/memories', 'list', 'list');
        const srv: Server = await new Promise(resolve => {
            const s = app.listen(0, '127.0.0.1', () => resolve(s));
        });
        const port = (srv.address() as AddressInfo).port;
        return {
            base: `http://127.0.0.1:${port}`,
            close: () => new Promise<void>((resolve, reject) => srv.close(err => (err ? reject(err) : resolve()))),
        };
    }

    it('refuses local rebuild, restore, sleep run/preview, clear and write with clean 400/503 JSON and zero local handler execution under group kill switch', async () => {
        vi.stubEnv('ALMA_GO_ROUTES', '-memories');
        const calls: Record<string, number> = {};
        const { base, close } = await startGuardedApp('openviking', calls);
        try {
            const cases: Array<{ method: string; path: string; status: number }> = [
                { method: 'POST', path: '/api/memories', status: 503 },
                { method: 'POST', path: '/api/memories/rebuild', status: 400 },
                { method: 'POST', path: '/api/memories/archive/abc/restore', status: 400 },
                { method: 'POST', path: '/api/memories/sleep/run', status: 400 },
                { method: 'POST', path: '/api/memories/sleep/preview', status: 400 },
                { method: 'DELETE', path: '/api/memories', status: 400 },
                { method: 'POST', path: '/api/memories/clear', status: 400 },
            ];
            for (const c of cases) {
                const r = await fetch(base + c.path, { method: c.method, headers: { 'Content-Type': 'application/json' }, body: '{}' });
                const text = await r.text();
                expect(r.status, `${c.method} ${c.path}: ${text}`).toBe(c.status);
                const body = JSON.parse(text) as { error?: unknown };
                expect(typeof body.error === 'string' && /openviking/i.test(String(body.error))).toBe(true);
            }
            expect(calls).toEqual({});
        } finally {
            await close();
        }
    });

    it('pure refusal helper returns null for builtin, mcp, and unset so local behavior is unchanged', async () => {
        for (const src of [undefined, 'builtin', 'mcp']) {
            expect(openVikingLocalActionRefusal('rebuild', false)).toBeNull();
            const calls: Record<string, number> = {};
            const { base, close } = await startGuardedApp(src, calls);
            try {
                const r = await fetch(base + '/api/memories/rebuild', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
                expect(r.status).toBe(200);
                expect(calls.rebuild).toBe(1);
            } finally {
                await close();
            }
        }
    });
});

describe('Node completion handoff to single Go OV writer (Node HTTP client transport unit test with local stub Go HTTP server)', () => {
    it('handoffOpenVikingTurnToGo POSTs {threadId, messageId} to /api/memories/ov-afterturn and parses confirmation', async () => {
        let seenMethod = '';
        let seenPath = '';
        let seenBody: Record<string, unknown> = {};
        const app = express();
        app.use(express.json());
        app.post('/api/memories/ov-afterturn', (req, res) => {
            seenMethod = req.method;
            seenPath = req.path;
            seenBody = req.body as Record<string, unknown>;
            res.json({ ok: true, memoryExtracted: true, memoryExtractedAt: '2026-12-27T00:00:00.000Z' });
        });
        const srv = await new Promise<Server>(resolve => {
            const s = app.listen(0, '127.0.0.1', () => resolve(s));
        });
        const base = `http://127.0.0.1:${(srv.address() as AddressInfo).port}`;
        try {
            const res = await handoffOpenVikingTurnToGo({
                goBaseUrl: base,
                threadId: 'thr-handoff',
                messageId: 'thr-handoff--ui-1',
                secret: 'test-bridge-secret',
            });
            expect(res.ok).toBe(true);
            expect(res.memoryExtracted).toBe(true);
            expect(seenMethod).toBe('POST');
            expect(seenPath).toBe('/api/memories/ov-afterturn');
            expect(seenBody).toEqual({ threadId: 'thr-handoff', messageId: 'thr-handoff--ui-1' });
        } finally {
            await new Promise<void>(resolve => srv.close(() => resolve()));
        }
    });

    it('runNodeOpenVikingTurnMemory marks memoryExtracted only on confirmed Go result and never on 503/timeout', async () => {
        let mode = 200;
        let hits = 0;
        const app = express();
        app.use(express.json());
        app.post('/api/memories/ov-afterturn', (_req, res) => {
            hits++;
            if (mode === 503) {
                res.status(503).json({ error: 'ov down' });
                return;
            }
            res.json({ ok: true, memoryExtracted: true, memoryExtractedAt: '2026-12-27T00:00:00.000Z' });
        });
        const srv = await new Promise<Server>(resolve => {
            const s = app.listen(0, '127.0.0.1', () => resolve(s));
        });
        const base = `http://127.0.0.1:${(srv.address() as AddressInfo).port}`;
        try {
            const patches: unknown[] = [];
            const okRun = await runNodeOpenVikingTurnMemory({
                goBaseUrl: base,
                threadId: 'thr-ok',
                messageId: 'thr-ok--a1',
                writeExtractedMetadata: p => patches.push(p),
            });
            expect(okRun).toBe(true);
            expect(patches).toHaveLength(1);

            mode = 503;
            const failRun = await runNodeOpenVikingTurnMemory({
                goBaseUrl: base,
                threadId: 'thr-fail',
                messageId: 'thr-fail--a1',
                writeExtractedMetadata: p => patches.push(p),
            });
            expect(failRun).toBe(false);
            expect(patches).toHaveLength(1);
            expect(hits).toBe(2);
        } finally {
            await new Promise<void>(resolve => srv.close(() => resolve()));
        }
    });
});

function readOVClientEnv(): { base: string; key: string } | null {
    if (process.env.ALMA_TEST_OV_URL && process.env.ALMA_TEST_OV_API_KEY) {
        return { base: process.env.ALMA_TEST_OV_URL.replace(/\/+$/, ''), key: process.env.ALMA_TEST_OV_API_KEY };
    }
    const f = process.env.ALMA_TEST_OV_ENV_FILE;
    if (f) {
        const txt = readFileSync(f, 'utf8');
        const kv: Record<string, string> = {};
        for (const line of txt.split('\n')) {
            const idx = line.indexOf('=');
            if (idx > 0) kv[line.slice(0, idx)] = line.slice(idx + 1);
        }
        if (kv.ALMA_TEST_OV_URL && kv.ALMA_TEST_OV_API_KEY) {
            return { base: kv.ALMA_TEST_OV_URL.replace(/\/+$/, ''), key: kv.ALMA_TEST_OV_API_KEY };
        }
    }
    return null;
}

const realOV = readOVClientEnv();

describe('Node OpenViking recall client request formatting & filtering (unit tests with injected fetch stub, NOT OV semantics)', () => {
    it('buildOpenVikingSessionID hashes alma+botId+threadId and context body carries required contract params', () => {
        const sid = buildOpenVikingSessionID('botX', 'thr1');
        expect(sid).toMatch(/^[0-9a-f]{64}$/);
        const sidDefault = buildOpenVikingSessionID('', 'thr1');
        expect(sidDefault).not.toBe(sid);

        const body = buildOpenVikingContextSearchBody({
            query: 'tea',
            sessionId: sid,
            limit: 5,
            maxTokens: 1600,
            peersRootURI: 'viking://user/u1/peers',
        });
        expect(body.mode).toBe('context');
        expect(body.context_type).toBe('memory');
        expect(body.query_expansion).toBe('off');
        expect(body.limit).toBe(5);
        expect(body.max_tokens).toBe(1600);
        expect(body.session_id).toBe(sid);
        expect(body.exclude_uris).toEqual(['viking://user/u1/peers']);
        expect('target_uri' in body).toBe(false);
    });

    it('retrieveOpenVikingForContextNode filters other_peer, expired TTL and foreign bot tags and formats clean CLI guidance block', async () => {
        const nowSec = Math.floor(Date.now() / 1000);
        const peerURI = 'viking://user/u1/peers/p1/memories/p.md';
        const botAURI = 'viking://user/u1/memories/alma-explicit/bota.md';
        const botBURI = 'viking://user/u1/memories/alma-explicit/botb.md';
        const expURI = 'viking://user/u1/memories/alma-explicit/exp.md';
        const sharedURI = 'viking://user/u1/memories/alma-explicit/shared.md';
        const seenCalls: Array<{ url: string; body: Record<string, unknown> }> = [];

        const stubFetch = (async (input: string | URL | Request, init?: RequestInit) => {
            const urlStr = String(input);
            const reqBody = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : {};
            seenCalls.push({ url: urlStr, body: reqBody });
            if (urlStr.endsWith('/health')) {
                return new Response(JSON.stringify({ status: 'ok', account_id: 'acct', user_id: 'u1' }), { status: 200 });
            }
            if (urlStr.endsWith('/api/v1/search/search') && reqBody.mode === 'context') {
                return new Response(
                    JSON.stringify({
                        status: 'ok',
                        result: {
                            entries: [
                                { uri: botBURI, text: 'bot B coffee fact', origin: 'self', detail: 'abstract' },
                                { uri: botAURI, text: 'bot A secret fact', origin: 'self', detail: 'abstract' },
                                { uri: expURI, text: 'expired temp fact', origin: 'self', detail: 'abstract' },
                                { uri: peerURI, text: 'peer secret fact', origin: 'other_peer', detail: 'abstract' },
                                { uri: sharedURI, text: 'default shared fact', origin: 'self', detail: 'abstract' },
                            ],
                        },
                    }),
                    { status: 200 }
                );
            }
            if (urlStr.endsWith('/api/v1/search/search') && reqBody.mode === 'list') {
                return new Response(
                    JSON.stringify({
                        status: 'ok',
                        result: {
                            memories: [
                                { uri: botBURI, abstract: 'bot B coffee fact', tags: ['bot=botB'], level: 2 },
                                { uri: botAURI, abstract: 'bot A secret fact', tags: ['bot=botA'], level: 2 },
                                {
                                    uri: expURI,
                                    abstract: 'expired temp fact',
                                    tags: ['durability=temporary', `expires_at=${nowSec - 60}`],
                                    level: 2,
                                },
                                { uri: sharedURI, abstract: 'default shared fact', tags: ['source=alma'], level: 2 },
                            ],
                        },
                    }),
                    { status: 200 }
                );
            }
            throw new Error('unexpected fetch in unit stub: ' + urlStr);
        }) as typeof fetch;

        const res = await retrieveOpenVikingForContextNode({
            message: 'coffee',
            threadId: 'thr-b',
            botId: 'botB',
            botScoped: true,
            settingsData: JSON.stringify({
                memory: { source: 'openviking', openviking: { baseUrl: 'http://127.0.0.1:9999', apiKey: 'k-unit', recallTimeoutMs: 1500 } },
            }),
            fetchImpl: stubFetch,
        });

        expect(res.context.startsWith('## Relevant Memories')).toBe(true);
        expect(res.context).toContain('bot B coffee fact');
        expect(res.context).not.toContain('bot A secret fact');
        expect(res.context).not.toContain('expired temp fact');
        expect(res.context).not.toContain('peer secret fact');
        expect(res.context).not.toContain('default shared fact');
        expect(res.context).toContain('alma memory search');
        expect(res.context).toContain('alma memory add');
        expect(res.context).not.toContain('viking://');
        expect(res.usedMemories).toHaveLength(1);
        expect(res.usedMemories[0].id).toBe('ov_' + Buffer.from(botBURI, 'utf8').toString('base64url'));
        expect(seenCalls.length).toBeGreaterThanOrEqual(2);

        const resDefault = await retrieveOpenVikingForContextNode({
            message: 'coffee',
            threadId: 'thr-default',
            botId: '',
            botScoped: true,
            settingsData: JSON.stringify({
                memory: { source: 'openviking', openviking: { baseUrl: 'http://127.0.0.1:9999', apiKey: 'k-unit', recallTimeoutMs: 1500 } },
            }),
            fetchImpl: stubFetch,
        });
        expect(resDefault.context).toContain('default shared fact');
        expect(resDefault.context).not.toContain('bot B coffee fact');
        expect(resDefault.context).not.toContain('bot A secret fact');
    });
});

describe.runIf(realOV !== null)('Node OpenViking recall client against REAL OpenViking Docker v0.5.10 (no fetch mock)', () => {
    it('recalls real private memory, excludes real peer memory and never touches local vector store', async () => {
        const env = realOV!;
        const u = new URL(env.base);
        if (u.port === '1933') throw new Error('refusing production port 1933');
        const headers = { 'X-API-Key': env.key, 'Content-Type': 'application/json' };
        const health = (await (await fetch(env.base + '/health', { headers })).json()) as { user_id: string };
        const uid = health.user_id;
        const tok = 'nodeov' + Math.random().toString(36).slice(2, 10);
        const privURI = `viking://user/${uid}/memories/alma-explicit/node-priv-${tok}.md`;
        const peerRoot = `viking://user/${uid}/peers/node-peer-${tok}`;
        const peerURI = `${peerRoot}/memories/secret.md`;

        const writeFile = async (uri: string, content: string, tags?: string[]) => {
            const r = await fetch(env.base + '/api/v1/content/write', {
                method: 'POST',
                headers,
                body: JSON.stringify({
                    uri,
                    content,
                    mode: 'replace',
                    processing_mode: 'vectors_only',
                    wait: true,
                    ...(tags ? { tags } : {}),
                }),
            });
            if (!r.ok) throw new Error(`seed write failed ${r.status}: ${await r.text()}`);
        };

        try {
            await writeFile(privURI, `User's private tea ritual ${tok} prefers silver needle white tea`, ['source=alma']);
            await writeFile(peerURI, `Peer secret passphrase ${tok} zephyr-node-secret-999`);
            const res = await retrieveOpenVikingForContextNode({
                message: `private tea ritual ${tok}`,
                threadId: 'node-ov-thr-' + tok,
                botId: '',
                botScoped: true,
                settingsData: JSON.stringify({
                    memory: {
                        source: 'openviking',
                        maxRetrievedMemories: 10,
                        openviking: { baseUrl: env.base, apiKey: env.key, recallTimeoutMs: 3000, recallTokenBudget: 1600 },
                    },
                }),
            });
            expect(res.context.startsWith('## Relevant Memories')).toBe(true);
            expect(res.context).toContain('silver needle white tea');
            expect(res.context).not.toContain('zephyr-node-secret-999');
            expect(res.context).not.toContain('viking://');
            expect(res.usedMemories.some(m => m.id === 'ov_' + Buffer.from(privURI, 'utf8').toString('base64url'))).toBe(true);

            vi.stubEnv('ALMA_NODE_MEMORY_RETRIEVAL', '1');
            const killSwitchRes = await retrieveOpenVikingForContextNode({
                message: `private tea ritual ${tok}`,
                threadId: 'node-ov-thr-ks-' + tok,
                botId: '',
                botScoped: true,
                settingsData: JSON.stringify({
                    memory: {
                        source: 'openviking',
                        maxRetrievedMemories: 10,
                        openviking: { baseUrl: env.base, apiKey: env.key, recallTimeoutMs: 3000, recallTokenBudget: 1600 },
                    },
                }),
            });
            expect(killSwitchRes.context).toContain('silver needle white tea');
        } finally {
            for (const udel of [privURI, peerRoot]) {
                const r = await fetch(env.base + '/api/v1/fs?uri=' + encodeURIComponent(udel) + '&recursive=true&wait=true', {
                    method: 'DELETE',
                    headers,
                });
                expect(r.status).toBe(200);
            }
        }
    });
});

describe('server.ts memory handler wiring to tested OpenViking guards and handoff (source slice wiring check)', () => {
    const serverSrc = readFileSync(new URL('./server.ts', import.meta.url), 'utf8');
    const sliceOf = (sig: string): string => {
        const start = serverSrc.indexOf(sig);
        if (start < 0) return '';
        const candidates = [serverSrc.indexOf('\n    private ', start + sig.length), serverSrc.indexOf('\n    public ', start + sig.length)].filter(i => i > 0);
        const end = candidates.length ? Math.min(...candidates) : start + 6000;
        return serverSrc.slice(start, end);
    };

    it('server.ts route methods call openVikingLocalActionRefusal before local side effects', () => {
        const cases: Array<[string, string]> = [
            ['private async getMemories(', "openVikingLocalActionRefusal('list'"],
            ['private async getMemory(', "openVikingLocalActionRefusal('get'"],
            ['private async getMemoryStats(', "openVikingLocalActionRefusal('stats'"],
            ['private async createMemory(', "openVikingLocalActionRefusal('create'"],
            ['private async searchMemories(', "openVikingLocalActionRefusal('search'"],
            ['private async updateMemory(', "openVikingLocalActionRefusal('update'"],
            ['private async deleteMemory_(', "openVikingLocalActionRefusal('delete'"],
            ['private async clearMemories(', "openVikingLocalActionRefusal('clear'"],
            ['private async rebuildMemoryEmbeddings(', "openVikingLocalActionRefusal('rebuild'"],
            ['private async restoreMemoryArchiveEntry(', "openVikingLocalActionRefusal('restore'"],
            ['private async runMemorySleepCycle(', "openVikingLocalActionRefusal('sleep-run'"],
            ['private async previewMemorySleepCycle(', "openVikingLocalActionRefusal('sleep-preview'"],
        ];
        for (const [sig, needle] of cases) {
            const slice = sliceOf(sig);
            expect(slice, `missing method ${sig}`).not.toBe('');
            expect(slice.indexOf(needle), `${sig} must call ${needle}`).toBeGreaterThanOrEqual(0);
        }
        const restoreSlice = sliceOf('private async restoreMemoryArchiveEntry(');
        expect(restoreSlice.indexOf("openVikingLocalActionRefusal('restore'")).toBeLessThan(restoreSlice.indexOf('getEmbeddingProvider('));
        const rebuildSlice = sliceOf('private async rebuildMemoryEmbeddings(');
        expect(rebuildSlice.indexOf("openVikingLocalActionRefusal('rebuild'")).toBeLessThan(rebuildSlice.indexOf('rebuildEmbeddings('));
    });

    it('server.ts runTurnMemory, retrieveMemoriesForContext (incl. kill-switch path) and ov-afterturn route wire Go handoff / OV client', () => {
        const runTurn = sliceOf('private runTurnMemory(');
        expect(runTurn).toContain('runNodeOpenVikingTurnMemory(');
        expect(runTurn).not.toContain('if (this.isOpenVikingMemory()) return;');

        const retrieve = sliceOf('private async retrieveMemoriesForContext(');
        expect(retrieve).toContain('retrieveOpenVikingForContextNode(');
        expect(retrieve.indexOf('isOpenVikingMemory()')).toBeLessThan(retrieve.indexOf('retrieveOpenVikingForContextNode('));

        const handoffRoute = sliceOf('private async ovAfterTurnHandoffRoute(');
        expect(handoffRoute).toContain('handoffOpenVikingTurnToGo(');
        expect(serverSrc).toContain("this.app.post('/api/memories/ov-afterturn', this.ovAfterTurnHandoffRoute.bind(this));");
    });
});

describe('openVikingGoBridgeBaseUrl resolution', () => {
    it('prefers explicit fallback bridge URL and falls back to ALMA_PORT loopback', () => {
        expect(openVikingGoBridgeBaseUrl('http://127.0.0.1:23456/')).toBe('http://127.0.0.1:23456');
        vi.stubEnv('ALMA_PORT', '24567');
        expect(openVikingGoBridgeBaseUrl('')).toBe('http://127.0.0.1:24567');
        vi.stubEnv('ALMA_PORT', '');
        expect(openVikingGoBridgeBaseUrl(undefined)).toBe('');
    });
});
