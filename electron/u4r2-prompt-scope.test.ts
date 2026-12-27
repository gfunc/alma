import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const dbMocks = vi.hoisted(() => ({
    getSettings: vi.fn(),
    getSqlite: vi.fn(),
    getRemoteHostById: vi.fn(),
}));

vi.mock('./database-sqlite', () => ({ databaseService: dbMocks }));
vi.mock('./mood-context', () => ({
    loadMoodContext: vi.fn(async () => ({ parentThreadPrompt: '', emotionPrompt: '', fatiguePrompt: '' })),
}));

import { useGoPersona } from './persona-context';
import { buildBasePrompt, gatherBasePromptFacts, useGoTurnPrompt } from './turn-prompt';

async function listenServer(srv: http.Server): Promise<string> {
    await new Promise<void>(resolve => srv.listen(0, '127.0.0.1', () => resolve()));
    const addr = srv.address();
    if (!addr || typeof addr === 'string') throw new Error('server address missing');
    return `http://127.0.0.1:${addr.port}`;
}

describe('U4R2 prompt bot scope and isolated bridge fallback', () => {
    const servers: http.Server[] = [];
    let home = '';
    let settingsObj: Record<string, unknown> = { memory: { source: 'openviking' } };

    beforeEach(() => {
        home = fs.mkdtempSync(path.join(os.tmpdir(), 'u4r2-prompt-home-'));
        vi.stubEnv('HOME', home);
        const cfg = path.join(home, '.config', 'alma');
        fs.mkdirSync(path.join(cfg, 'memory'), { recursive: true });
        fs.writeFileSync(path.join(cfg, 'USER.md'), '---\nname: "OwnerGlobal"\n---\nGLOBAL_USER_SECRET_ISOLATED_U4R2\n');
        fs.writeFileSync(path.join(cfg, 'MEMORY.md'), 'GLOBAL_MEMORY_SECRET_ISOLATED_U4R2 long term memory\n');
        fs.writeFileSync(path.join(cfg, 'SOUL.md'), 'GLOBAL_SOUL_U4R2\n');
        fs.writeFileSync(path.join(cfg, 'SECURITY.md'), 'LOCAL_SECURITY_U4R2\n');

        settingsObj = { memory: { source: 'openviking' } };
        dbMocks.getSettings.mockReset();
        dbMocks.getSqlite.mockReset();
        dbMocks.getRemoteHostById.mockReset();
        dbMocks.getSettings.mockImplementation(() => ({ settingsData: JSON.stringify(settingsObj) }));
        dbMocks.getRemoteHostById.mockReturnValue(null);
        dbMocks.getSqlite.mockImplementation(() => ({
            prepare: (sql: string) => ({
                get: () => {
                    if (sql.includes('chat_threads') && sql.toLowerCase().includes('metadata')) {
                        return { metadata: JSON.stringify({ botChat: { botId: 'botBranched' } }) };
                    }
                    return undefined;
                },
            }),
        }));
    });

    afterEach(async () => {
        useGoPersona('', '');
        useGoTurnPrompt('', '');
        while (servers.length) {
            const s = servers.pop()!;
            await new Promise<void>(r => s.close(() => r()));
        }
        fs.rmSync(home, { recursive: true, force: true });
    });

    it('passes metadata.botChat.botId to persona bridge and keeps isolated fallback off OV', async () => {
        const personaBodies: Array<Record<string, unknown>> = [];
        const bridgeSrv = http.createServer((req, res) => {
            let raw = '';
            req.on('data', c => {
                raw += c.toString('utf8');
            });
            req.on('end', () => {
                res.setHeader('Content-Type', 'application/json');
                if (req.url === '/__alma_go/turn/persona') {
                    personaBodies.push(JSON.parse(raw) as Record<string, unknown>);
                    res.end(
                        JSON.stringify({
                            result: {
                                userContext: 'BRIDGE_BOT_USER_CTX',
                                ownerName: 'the owner',
                                userMdMissing: false,
                                soulContext: '',
                                securityContext: 'sec',
                                fileMemoryContext: 'BRIDGE_BOT_MEM_CTX',
                                selfiePrompt: '',
                                activeTasksPrompt: '',
                                travelPrompt: '',
                            },
                        })
                    );
                    return;
                }
                res.end(JSON.stringify({ fallback: 'forced prompt bridge fallback for u4r2' }));
            });
        });
        servers.push(bridgeSrv);
        const bridgeBase = await listenServer(bridgeSrv);
        useGoPersona(bridgeBase, 'secret');

        const facts = await gatherBasePromptFacts({
            threadId: 'th_branched_botchat_u4r2',
            now: new Date('2026-12-27T10:00:00Z'),
            crewCatalog: null,
        });
        expect(personaBodies.length).toBeGreaterThanOrEqual(1);
        expect(personaBodies[personaBodies.length - 1].botId).toBe('botBranched');
        expect(facts.persona.userContext).toContain('BRIDGE_BOT_USER_CTX');

        useGoPersona('', '');
        const fallbackFacts = await gatherBasePromptFacts({
            threadId: 'th_branched_botchat_u4r2',
            now: new Date('2026-12-27T10:00:00Z'),
            crewCatalog: null,
        });
        expect(fallbackFacts.persona.userContext).toBe('');
        expect(fallbackFacts.persona.fileMemoryContext).toBe('');

        // Isolated buildBasePrompt with configured bridges returning fallback must cause 0 OV HTTP requests.
        let ovHits = 0;
        const ovSrv = http.createServer((_req, res) => {
            ovHits++;
            res.statusCode = 500;
            res.end('unexpected OV request');
        });
        servers.push(ovSrv);
        const ovBase = await listenServer(ovSrv);
        settingsObj = { memory: { source: 'openviking', openviking: { baseUrl: ovBase, apiKey: 'k' } } };

        useGoTurnPrompt(bridgeBase, 'secret');
        useGoPersona(bridgeBase, 'secret');
        const prompt = await buildBasePrompt({
            threadId: 'th_isolated_u4r2',
            now: new Date('2026-12-27T10:00:00Z'),
            crewCatalog: null,
            isolated: true,
        });
        expect(ovHits).toBe(0);
        const allText = `${prompt.systemPrompt}\n${prompt.dynamicContext}\n${prompt.fileMemoryContext}`;
        expect(allText).not.toContain('GLOBAL_USER_SECRET_ISOLATED_U4R2');
        expect(allText).not.toContain('GLOBAL_MEMORY_SECRET_ISOLATED_U4R2');
    });
});
