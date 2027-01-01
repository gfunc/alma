import http from 'node:http';
import fs from 'node:fs';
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

import { loadPersonaContext, personaDays, useGoPersona, type PersonaContext } from './persona-context';
import { assembleBasePrompt, gatherBasePromptFacts, type BasePromptRequest } from './turn-prompt';
import { buildTurnChannel, turnChannel, useGoTurnChannel } from './turn-channel';
import * as pov from './people-openviking';

type LoadPCWithOpts = (
    now: Date,
    workspacePath?: string | null,
    memorySource?: string,
    opts?: { botId?: string | null; memoryDir?: string | null; soulPath?: string | null; isolated?: boolean }
) => Promise<PersonaContext>;

type FwdOpts = Parameters<typeof pov.forwardOpenVikingPeopleToGo>[0] & {
    maxBytes?: number;
    reqHeaders?: Record<string, string | string[] | undefined>;
};

const forwardToGo = (opts: FwdOpts) => pov.forwardOpenVikingPeopleToGo(opts);

async function listenServer(srv: http.Server): Promise<string> {
    await new Promise<void>(resolve => srv.listen(0, '127.0.0.1', () => resolve()));
    const addr = srv.address();
    if (!addr || typeof addr === 'string') throw new Error('server address missing');
    return `http://127.0.0.1:${addr.port}`;
}

describe('U4 fix Node persona, channel, and people forwarder contracts', () => {
    const servers: http.Server[] = [];
    const tempDirs: string[] = [];
    let home = '';
    let securityMarker = '';

    beforeEach(() => {
        home = fs.mkdtempSync(path.join(os.tmpdir(), 'u4fix-ts-home-'));
        tempDirs.push(home);
        vi.stubEnv('HOME', home);
        const cfg = path.join(home, '.config', 'alma');
        fs.mkdirSync(path.join(cfg, 'memory'), { recursive: true });
        securityMarker = `ISOLATED_LOCAL_SECURITY_RULE_${Date.now()}`;
        fs.writeFileSync(path.join(cfg, 'SECURITY.md'), securityMarker + '\n');
        fs.writeFileSync(path.join(cfg, 'USER.md'), '---\nname: GlobalSecret\n---\nGLOBAL_USER_SECRET_MARKER\n');
        fs.writeFileSync(path.join(cfg, 'MEMORY.md'), 'GLOBAL_MEM_SECRET_MARKER\n');
        fs.writeFileSync(path.join(cfg, 'SOUL.md'), 'GLOBAL_SOUL_MARKER\n');
        const { today } = personaDays(new Date());
        fs.writeFileSync(path.join(cfg, 'memory', `${today}.md`), 'GLOBAL_DAILY_NOTE_MARKER\n');

        dbMocks.getSettings.mockReset();
        dbMocks.getSqlite.mockReset();
        dbMocks.getRemoteHostById.mockReset();
        dbMocks.getSettings.mockReturnValue({ settingsData: JSON.stringify({ memory: { source: 'openviking' } }) });
        dbMocks.getSqlite.mockReturnValue({
            prepare: () => ({
                get: () => undefined,
            }),
        });
        dbMocks.getRemoteHostById.mockReturnValue(null);
        useGoPersona('', '');
        useGoTurnChannel('', '');
    });

    afterEach(async () => {
        useGoPersona('', '');
        useGoTurnChannel('', '');
        vi.unstubAllEnvs();
        while (servers.length) {
            const s = servers.pop()!;
            await new Promise<void>(resolve => s.close(() => resolve()));
        }
        while (tempDirs.length) {
            fs.rmSync(tempDirs.pop()!, { recursive: true, force: true });
        }
    });

    it('isolated loadPersonaContext and gatherBasePromptFacts make 0 bridge HTTP calls and omit global fields', async () => {
        let hits = 0;
        const stub = http.createServer((_req, res) => {
            hits++;
            res.setHeader('Content-Type', 'application/json');
            res.end(
                JSON.stringify({
                    result: {
                        userContext: 'STUB_GLOBAL_USER',
                        ownerName: 'StubOwner',
                        userMdMissing: false,
                        soulContext: 'STUB_SOUL',
                        securityContext: 'STUB_SEC',
                        fileMemoryContext: 'STUB_GLOBAL_MEM',
                        selfiePrompt: '',
                        activeTasksPrompt: '',
                        travelPrompt: '',
                    },
                })
            );
        });
        servers.push(stub);
        const base = await listenServer(stub);
        useGoPersona(base, 'sec');

        const loadPC = loadPersonaContext as unknown as LoadPCWithOpts;
        const iso = await loadPC(new Date(), null, 'openviking', { isolated: true });
        expect(iso.userContext).toBe('');
        expect(iso.fileMemoryContext).toBe('');
        expect(iso.soulContext).toBe('');
        expect(iso.securityContext).toContain(securityMarker);
        expect(hits).toBe(0);

        const req: BasePromptRequest = { threadId: 't-iso-1', now: new Date(), crewCatalog: null, isolated: true };
        const facts = await gatherBasePromptFacts(req);
        expect(facts.persona.userContext).toBe('');
        expect(facts.persona.fileMemoryContext).toBe('');
        expect(facts.persona.soulContext).toBe('');
        expect(facts.persona.securityContext).toContain(securityMarker);
        expect(hits).toBe(0);
        const assembled = assembleBasePrompt(facts);
        const all = assembled.systemPrompt + assembled.dynamicContext + assembled.fileMemoryContext;
        expect(all).not.toContain('GLOBAL_USER_SECRET_MARKER');
        expect(all).not.toContain('GLOBAL_MEM_SECRET_MARKER');
        expect(all).not.toContain('STUB_GLOBAL_USER');
        expect(all).not.toContain('STUB_GLOBAL_MEM');
    });

    it('non-isolated loadPersonaContext sends botId and OV fallback withholds global USER.md and MEMORY.md', async () => {
        const bodies: Array<Record<string, unknown>> = [];
        const stub = http.createServer((req, res) => {
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(c as Buffer));
            req.on('end', () => {
                bodies.push(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}') as Record<string, unknown>);
                res.setHeader('Content-Type', 'application/json');
                res.statusCode = 200;
                res.end(JSON.stringify({ fallback: 'forced bridge fallback for test' }));
            });
        });
        servers.push(stub);
        const base = await listenServer(stub);
        useGoPersona(base, 'sec');

        const loadPC = loadPersonaContext as unknown as LoadPCWithOpts;
        const ctx = await loadPC(new Date(), null, 'openviking', { botId: 'botCustomB' });
        expect(bodies).toHaveLength(1);
        expect(bodies[0].botId).toBe('botCustomB');
        expect(ctx.userContext).toBe('');
        expect(ctx.fileMemoryContext).toBe('');
        expect(ctx.userContext).not.toContain('GLOBAL_USER_SECRET_MARKER');
        expect(ctx.fileMemoryContext).not.toContain('GLOBAL_MEM_SECRET_MARKER');
    });

    it('gatherBasePromptFacts resolves thread botId from bot DM thread into persona bridge body', async () => {
        const bodies: Array<Record<string, unknown>> = [];
        const stub = http.createServer((req, res) => {
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(c as Buffer));
            req.on('end', () => {
                bodies.push(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}') as Record<string, unknown>);
                res.setHeader('Content-Type', 'application/json');
                res.statusCode = 200;
                res.end(
                    JSON.stringify({
                        result: {
                            userContext: '',
                            ownerName: 'the owner',
                            userMdMissing: true,
                            soulContext: '',
                            securityContext: '',
                            fileMemoryContext: '',
                            selfiePrompt: '',
                            activeTasksPrompt: '',
                            travelPrompt: '',
                        },
                    })
                );
            });
        });
        servers.push(stub);
        const base = await listenServer(stub);
        useGoPersona(base, 'sec');
        dbMocks.getSqlite.mockReturnValue({
            prepare: (sql: string) => ({
                get: () => (sql.includes('dm_thread_id') ? { id: 'botThreadDM' } : undefined),
            }),
        });

        const req: BasePromptRequest = { threadId: 'th-bot-dm', now: new Date(), crewCatalog: null };
        await gatherBasePromptFacts(req);
        expect(bodies.length).toBeGreaterThan(0);
        expect(bodies[0].botId).toBe('botThreadDM');
    });

    it('OV telegram-group prompt uses alma user show --global for global owner', () => {
        const sys = turnChannel('telegram-group', home, 'openviking').system;
        expect(sys).toContain('alma user show --global');
        expect(sys.toLowerCase()).toContain('partner');
        const bi = turnChannel('telegram-group', home, 'builtin').system;
        expect(bi).toContain('~/.config/alma/USER.md');
        expect(bi).not.toContain('alma user show --global');
    });

    it('nodeMemorySourceForChannel catch returns safe openviking text not builtin shell cat guidance', async () => {
        dbMocks.getSettings.mockImplementation(() => {
            throw new Error('settings read failure');
        });
        const a = await buildTurnChannel('telegram', { fallback: 'force local' });
        expect(a.system).not.toContain('cat ~/.config/alma/people');
        expect(a.system).not.toContain('cat >');
        expect(a.system).toContain('alma people');

        dbMocks.getSettings.mockReturnValue({ settingsData: '{broken json' });
        const b = await buildTurnChannel('telegram', { fallback: 'force local' });
        expect(b.system).not.toContain('cat ~/.config/alma/people');
        expect(b.system).toContain('alma people');

        dbMocks.getSettings.mockReturnValue({ settingsData: JSON.stringify({ memory: { source: 'builtin' } }) });
        const bi = await buildTurnChannel('telegram', { fallback: 'force local' });
        expect(bi.system).toContain('cat ~/.config/alma/people');
    });

    it('people forwarder refuses non-loopback destinations without sending secret or fetch', async () => {
        const spy = vi.fn(async () => new Response('{}', { status: 200 }));
        for (const badBase of ['http://example.com:8080', 'http://192.0.2.1:12345', 'ftp://127.0.0.1:9999', 'http://127.0.0.1.evil.invalid']) {
            const out = await forwardToGo({
                goBaseUrl: badBase,
                path: '/api/people',
                method: 'GET',
                secret: 'bridge-secret',
                fetchImpl: spy as unknown as typeof fetch,
            });
            expect(out.status, badBase).toBe(503);
        }
        expect(spy).not.toHaveBeenCalled();

        const srv = http.createServer((_req, res) => {
            res.setHeader('Content-Type', 'application/json');
            res.end(JSON.stringify({ ok: true }));
        });
        servers.push(srv);
        const okBase = await listenServer(srv);
        const okOut = await forwardToGo({ goBaseUrl: okBase, path: '/api/people', method: 'GET' });
        expect(okOut.status).toBe(200);
    });

    it('people forwarder never follows 302 redirect to target server', async () => {
        let targetHits = 0;
        const target = http.createServer((_req, res) => {
            targetHits++;
            res.setHeader('Content-Type', 'application/json');
            res.end(JSON.stringify({ ok: true }));
        });
        servers.push(target);
        const targetBase = await listenServer(target);

        const redirector = http.createServer((_req, res) => {
            res.statusCode = 302;
            res.setHeader('Location', `${targetBase}/api/people`);
            res.end();
        });
        servers.push(redirector);
        const redirBase = await listenServer(redirector);

        const out = await forwardToGo({ goBaseUrl: redirBase, path: '/api/people', method: 'GET' });
        expect(out.status).toBe(502);
        expect(targetHits).toBe(0);
    });

    it('people forwarder caps response bytes with configured and default limits', async () => {
        const big = 'a'.repeat(20 * 1024);
        const huge = 'b'.repeat(9 * 1024 * 1024);
        const srv = http.createServer((req, res) => {
            res.setHeader('Content-Type', 'application/json');
            if (req.url?.includes('default')) {
                res.end(huge);
            } else {
                res.end(big);
            }
        });
        servers.push(srv);
        const base = await listenServer(srv);

        const capped = await forwardToGo({ goBaseUrl: base, path: '/api/people?x=1', method: 'GET', maxBytes: 1024 });
        expect(capped.status).toBe(502);
        expect(JSON.stringify(capped.body)).toContain('too large');

        const defCapped = await forwardToGo({ goBaseUrl: base, path: '/api/people?x=default', method: 'GET' });
        expect(defCapped.status).toBe(502);
    });

    it('people forwarder forwards bot and turn token headers and propagates status codes', async () => {
        const seenHeaders: http.IncomingHttpHeaders[] = [];
        const srv = http.createServer((req, res) => {
            seenHeaders.push(req.headers);
            const u = new URL(req.url || '/', 'http://127.0.0.1');
            const code = Number(u.searchParams.get('code') || '200');
            res.setHeader('Content-Type', 'application/json');
            res.statusCode = code;
            res.end(JSON.stringify(code === 200 ? { ok: true } : { error: `status-${code}` }));
        });
        servers.push(srv);
        const base = await listenServer(srv);

        const out = await forwardToGo({
            goBaseUrl: base,
            path: '/api/people/bob',
            method: 'GET',
            secret: 'bridge-secret',
            reqHeaders: {
                'x-alma-turn-token': 'tok-abc',
                'x-alma-tool-call-id': 'tc-abc',
                'x-alma-bot-id': 'botHdr',
                'x-private-other': 'must-not-forward',
            },
        });
        expect(out.status).toBe(200);
        expect(seenHeaders[0]['x-alma-turn-token']).toBe('tok-abc');
        expect(seenHeaders[0]['x-alma-tool-call-id']).toBe('tc-abc');
        expect(seenHeaders[0]['x-alma-bot-id']).toBe('botHdr');
        expect(seenHeaders[0]['x-private-other']).toBeUndefined();
        expect(seenHeaders[0]['x-alma-go-secret']).toBe('bridge-secret');
        expect(seenHeaders[0][pov.OV_PEOPLE_FORWARD_HEADER]).toBe('1');

        for (const code of [401, 403, 409, 503]) {
            const r = await forwardToGo({ goBaseUrl: base, path: `/api/people/bob?code=${code}`, method: 'GET' });
            expect(r.status).toBe(code);
            expect((r.body as { error?: string }).error).toBe(`status-${code}`);
        }
    });

    it('applyPeoplePutBody handles raw, append precedence, and frontmatter body cleanly', () => {
        const povNew = pov as unknown as {
            applyPeoplePutBody?: (existingRaw: string | null, body: unknown, buildFrontmatter: (fm: Record<string, string>) => string) => string;
        };
        expect(povNew.applyPeoplePutBody).toBeTypeOf('function');
        if (typeof povNew.applyPeoplePutBody !== 'function') return;
        const apply = povNew.applyPeoplePutBody;
        const fm = (obj: Record<string, string>) => {
            const lines = Object.keys(obj).map(k => `${k}: ${obj[k]}`);
            return lines.length ? lines.join('\n') + '\n' : '';
        };

        expect(apply(null, { raw: 'EXACT_RAW_BYTES\n' }, fm)).toBe('EXACT_RAW_BYTES\n');
        expect(apply('---\nrole: dev\n---\nline1', { append: 'line2', raw: 'IGNORE_ME' }, fm)).toBe('---\nrole: dev\n---\nline1\nline2\n');
        expect(apply('line1\n', { append: 'line2' }, fm)).toBe('line1\nline2\n');
        expect(apply(null, { content: 'body', frontmatter: { name: 'Bob' } }, fm)).toBe('name: Bob\nbody');
    });

    it('server.ts people handlers keep guard before local file writes with non-vacuous method slices', () => {
        const src = fs.readFileSync(path.join(__dirname, 'server.ts'), 'utf8');
        const extract = (sig: string): string => {
            const i = src.indexOf(sig);
            expect(i, sig).toBeGreaterThan(0);
            const rest = src.slice(i);
            const next = rest.slice(1).search(/\n {4}private /);
            expect(next).toBeGreaterThan(0);
            return rest.slice(0, next + 1);
        };
        const guardBeforeLocalWrite = (bodyText: string): boolean => {
            const gi = bodyText.indexOf('openVikingPeopleNodeGuard');
            if (gi < 0) return false;
            for (const token of ['writeFileSync', 'unlinkSync']) {
                let idx = bodyText.indexOf(token);
                while (idx !== -1) {
                    if (idx < gi) return false;
                    idx = bodyText.indexOf(token, idx + 1);
                }
            }
            return true;
        };

        for (const sig of ['private async getPeople(', 'private async getPerson(', 'private async putPerson(', 'private async deletePerson(']) {
            const bodyText = extract(sig);
            expect(guardBeforeLocalWrite(bodyText), sig).toBe(true);
            const withoutGuard = bodyText.replace('openVikingPeopleNodeGuard', 'removedGuardSymbol');
            expect(guardBeforeLocalWrite(withoutGuard), `negative control ${sig}`).toBe(false);
        }
    });
});
