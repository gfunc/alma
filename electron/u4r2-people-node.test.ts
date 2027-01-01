import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import ts from 'typescript';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { isSafePathSegment } from './pathContainment';
import {
    OV_PEOPLE_FORWARD_HEADER,
    OV_PEOPLE_GO_SERVED_MSG,
    applyPeoplePutBody,
    forwardOpenVikingPeopleToGo,
    isPeopleBadRequestError,
    nodePeopleDirForRequest,
    openVikingPeopleNodeGuard,
} from './people-openviking';

type HandlerRes = {
    statusCode: number;
    body: unknown;
    status(c: number): HandlerRes;
    json(o: unknown): HandlerRes;
};

function makeRes(): HandlerRes {
    const r: HandlerRes = {
        statusCode: 200,
        body: undefined,
        status(c: number) {
            r.statusCode = c;
            return r;
        },
        json(o: unknown) {
            r.body = o;
            return r;
        },
    };
    return r;
}

function sliceMethod(src: string, sig: string): string {
    const start = src.indexOf(sig);
    if (start < 0) throw new Error(`method not found in server.ts: ${sig}`);
    const rest = src.slice(start);
    const nextRel = rest.slice(1).search(/\n {4}private /);
    if (nextRel < 0) throw new Error(`end of method not found: ${sig}`);
    return rest.slice(0, nextRel + 1).trim();
}

type PeopleHarness = Record<string, (...args: unknown[]) => unknown>;

function buildPeopleHarness(opts: { home: string; ovMode: () => boolean; fetchImpl: typeof fetch }): PeopleHarness {
    const src = fs.readFileSync(path.join(__dirname, 'server.ts'), 'utf8');
    const sigs = [
        'private parseFrontmatter(',
        'private buildFrontmatter(',
        'private getPeopleDir(',
        'private personNameParam(',
        'private findPersonAvatarPath(',
        'private readPersonFile(',
        'private async getPeople(',
        'private async getPerson(',
        'private async putPerson(',
        'private async createPersonFromTeamMember(',
        'private async deletePerson(',
    ];
    const parts = sigs.map(s => {
        const body = sliceMethod(src, s).replace(/^private\s+/, '');
        return body.endsWith(',') ? body : body + ',';
    });
    const tsCode = `const obj = {\n${parts.join('\n')}\n};\nmodule.exports = obj;`;
    const js = ts.transpileModule(tsCode, {
        compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    }).outputText;

    const osShim = { ...os, homedir: () => opts.home };
    const goBridgeBase = 'http://127.0.0.1:39019';
    const forwarder = (fo: Parameters<typeof forwardOpenVikingPeopleToGo>[0]) => forwardOpenVikingPeopleToGo({ ...fo, fetchImpl: opts.fetchImpl });
    const bridgeBaseFn = () => goBridgeBase;

    const fn = new Function(
        'module',
        'exports',
        'fs',
        'path',
        'os',
        'isSafePathSegment',
        'isPeopleBadRequestError',
        'nodePeopleDirForRequest',
        'openVikingPeopleNodeGuard',
        'forwardOpenVikingPeopleToGo',
        'applyPeoplePutBody',
        'OV_PEOPLE_FORWARD_HEADER',
        'OV_PEOPLE_GO_SERVED_MSG',
        'GO_MEMORY_RETRIEVAL_URL',
        'GO_BRIDGE_SECRET',
        'openVikingGoBridgeBaseUrl',
        'fetch',
        js
    );
    const mod: { exports?: PeopleHarness } = {};
    fn(
        mod,
        mod,
        fs,
        path,
        osShim,
        isSafePathSegment,
        isPeopleBadRequestError,
        nodePeopleDirForRequest,
        openVikingPeopleNodeGuard,
        forwarder,
        applyPeoplePutBody,
        OV_PEOPLE_FORWARD_HEADER,
        OV_PEOPLE_GO_SERVED_MSG,
        '',
        'u4r2-secret',
        bridgeBaseFn,
        opts.fetchImpl
    );
    const obj = mod.exports!;
    obj.isOpenVikingMemory = () => opts.ovMode();
    return obj;
}

describe('U4R2 Node people scope, query forward, and headers', () => {
    let home = '';
    let globalPeopleDir = '';

    beforeEach(() => {
        home = fs.mkdtempSync(path.join(os.tmpdir(), 'u4r2-people-home-'));
        vi.stubEnv('HOME', home);
        globalPeopleDir = path.join(home, '.config', 'alma', 'people');
        fs.mkdirSync(globalPeopleDir, { recursive: true });
        fs.writeFileSync(path.join(globalPeopleDir, 'bob.md'), 'GLOBAL_BOB_ORIGINAL_R2');
        fs.writeFileSync(path.join(globalPeopleDir, 'alice.md'), 'GLOBAL_ALICE_ONLY_R2');
    });

    afterEach(() => {
        fs.rmSync(home, { recursive: true, force: true });
    });

    it('scopes builtin people handlers by botId and rejects invalid botId with 400 before FS', async () => {
        const h = buildPeopleHarness({ home, ovMode: () => false, fetchImpl: (async () => new Response('{}')) as typeof fetch });

        const putRes = makeRes();
        await h.putPerson({ params: { name: 'bob' }, query: { botId: 'botB' }, body: { append: 'BOT_B_APPEND_NOTE_R2' }, headers: {} }, putRes);
        const botBobPath = path.join(home, '.config', 'alma', 'bots', 'botB', 'people', 'bob.md');
        expect(fs.existsSync(botBobPath), 'bot-scoped bob.md must be written in bot people dir').toBe(true);
        const globalBobBytes = fs.readFileSync(path.join(globalPeopleDir, 'bob.md'), 'utf-8');
        expect(globalBobBytes, 'global bob.md must remain byte-untouched by bot-scoped append').toBe('GLOBAL_BOB_ORIGINAL_R2');
        expect(fs.readFileSync(botBobPath, 'utf-8')).toContain('BOT_B_APPEND_NOTE_R2');

        const listRes = makeRes();
        await h.getPeople({ params: {}, query: { botId: 'botB' }, headers: {} }, listRes);
        const listNames = Array.isArray(listRes.body) ? (listRes.body as Array<{ name: string }>).map(x => x.name) : [];
        expect(listNames).toContain('bob');
        expect(listNames).not.toContain('alice');

        const getAliceRes = makeRes();
        await h.getPerson({ params: { name: 'alice' }, query: { botId: 'botB' }, headers: {} }, getAliceRes);
        expect(getAliceRes.statusCode).toBe(404);

        const delRes = makeRes();
        await h.deletePerson({ params: { name: 'bob' }, query: { botId: 'botB' }, headers: {} }, delRes);
        expect(delRes.statusCode).toBe(200);
        expect(fs.existsSync(botBobPath)).toBe(false);
        expect(fs.readFileSync(path.join(globalPeopleDir, 'bob.md'), 'utf-8')).toBe('GLOBAL_BOB_ORIGINAL_R2');

        const badRes = makeRes();
        await h.putPerson({ params: { name: 'escape' }, query: { botId: '../../x' }, body: { append: 'ESCAPE' }, headers: {} }, badRes);
        expect(badRes.statusCode).toBe(400);
        expect(fs.existsSync(path.join(home, '.config', 'x'))).toBe(false);
        expect(fs.existsSync(path.join(globalPeopleDir, 'escape.md'))).toBe(false);
    });

    it('forwards X-Alma-Thread-Id alongside bot, token, and tool-call headers', async () => {
        const seen: Array<Record<string, string>> = [];
        const stubFetch = (async (_url: unknown, init?: RequestInit) => {
            seen.push((init?.headers ?? {}) as Record<string, string>);
            return new Response(JSON.stringify({ ok: true }), {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
            });
        }) as typeof fetch;

        const out = await forwardOpenVikingPeopleToGo({
            goBaseUrl: 'http://127.0.0.1:39019',
            path: '/api/people/bob',
            method: 'GET',
            reqHeaders: {
                'x-alma-bot-id': 'botB',
                'x-alma-turn-token': 'tok-abc',
                'x-alma-tool-call-id': 'tc-1',
                'x-alma-thread-id': 'th-r2-123',
            },
            fetchImpl: stubFetch,
        });
        expect(out.status).toBe(200);
        expect(seen).toHaveLength(1);
        expect(seen[0]['X-Alma-Bot-Id']).toBe('botB');
        expect(seen[0]['X-Alma-Turn-Token']).toBe('tok-abc');
        expect(seen[0]['X-Alma-Tool-Call-Id']).toBe('tc-1');
        expect(seen[0]['X-Alma-Thread-Id']).toBe('th-r2-123');
    });

    it('createPersonFromTeamMember OV forward preserves botId query param', async () => {
        const urls: string[] = [];
        const stubFetch = (async (url: unknown) => {
            urls.push(String(url));
            return new Response(JSON.stringify({ person: null, created: true }), {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
            });
        }) as typeof fetch;

        const h = buildPeopleHarness({ home, ovMode: () => true, fetchImpl: stubFetch });
        const res = makeRes();
        await h.createPersonFromTeamMember(
            {
                params: {},
                query: { botId: 'botBranchedR2' },
                body: { memberId: 'm1' },
                headers: {},
                originalUrl: '/api/people/from-team?botId=botBranchedR2',
                url: '/api/people/from-team?botId=botBranchedR2',
            },
            res
        );
        expect(res.statusCode).toBe(200);
        expect(urls).toHaveLength(1);
        expect(new URL(urls[0]).pathname).toBe('/api/people/from-team');
        expect(new URL(urls[0]).searchParams.get('botId')).toBe('botBranchedR2');
    });
});
