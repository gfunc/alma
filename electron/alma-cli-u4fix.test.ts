import { execFile } from 'node:child_process';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';

const REPO = path.resolve(__dirname, '..');
const CLI = path.join(REPO, 'bin', 'alma');

interface Recorded {
    method: string;
    url: string;
    body: Record<string, unknown> | null;
    headers: http.IncomingHttpHeaders;
}

interface CliResult {
    code: number;
    stdout: string;
    stderr: string;
}

interface CliHarness {
    url: string;
    home: string;
    dataDir: string;
    requests: Recorded[];
    close: () => Promise<void>;
}

async function startCliHarness(unsyncedUser = false): Promise<CliHarness> {
    const requests: Recorded[] = [];
    const home = fs.mkdtempSync(path.join(os.tmpdir(), 'u4fix-cli-home-'));
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'u4fix-cli-data-'));
    const server = http.createServer((req, res) => {
        const chunks: Buffer[] = [];
        req.on('data', c => chunks.push(c as Buffer));
        req.on('end', () => {
            const raw = Buffer.concat(chunks).toString('utf8');
            let body: Record<string, unknown> | null = null;
            try {
                body = raw ? (JSON.parse(raw) as Record<string, unknown>) : null;
            } catch {
                body = null;
            }
            requests.push({ method: req.method || '', url: req.url || '', body, headers: req.headers });
            const u = new URL(req.url || '/', 'http://127.0.0.1');
            res.setHeader('Content-Type', 'application/json');
            const send = (code: number, obj: unknown) => {
                res.statusCode = code;
                res.end(JSON.stringify(obj));
            };
            if (req.method === 'GET' && u.pathname === '/api/memories/ov-user') {
                if (unsyncedUser) return send(200, { found: false, localUnsynced: true, content: 'LOCAL_UNSYNCED_CLI_USER\n', synced: false });
                const botId = u.searchParams.get('botId');
                if (botId && botId !== 'alma') return send(200, { found: true, content: 'BOT_PARTNER_PROFILE\n', rel: 'USER.md', synced: true });
                return send(200, { found: true, content: 'GLOBAL_OWNER_PROFILE\n', rel: 'USER.md', synced: true });
            }
            if (req.method === 'PUT' && u.pathname === '/api/memories/ov-user') {
                return send(200, { found: true, content: body?.content ?? '', rel: 'USER.md', synced: true });
            }
            if (req.method === 'POST' && u.pathname === '/api/memories/ov-user/append') {
                return send(200, { found: true, content: String(body?.text ?? ''), rel: 'USER.md', synced: true });
            }
            if (req.method === 'GET' && u.pathname === '/api/people') {
                return send(200, []);
            }
            if (u.pathname.startsWith('/api/people/')) {
                const name = decodeURIComponent(u.pathname.slice('/api/people/'.length).replace('/append', ''));
                if (req.method === 'GET') return send(200, { name, content: 'body', raw: 'RAW_MD\n', frontmatter: {}, hasAvatar: false });
                if (req.method === 'PUT') {
                    const rawOut = typeof body?.append === 'string' ? `appended:${String(body.append)}` : typeof body?.raw === 'string' ? body.raw : '';
                    return send(200, { name, content: rawOut, raw: rawOut, frontmatter: {}, hasAvatar: false });
                }
                if (req.method === 'POST' && u.pathname.endsWith('/append')) {
                    return send(200, { name, content: 'appended', raw: 'appended', frontmatter: {}, hasAvatar: false });
                }
                if (req.method === 'DELETE') return send(200, { success: true });
            }
            if (req.method === 'POST' && u.pathname === '/api/memories/ov-file-append') {
                return send(200, { ok: true, rel: body?.file || 'MEMORY.md', content: body?.text || '', synced: true });
            }
            send(404, { error: 'unhandled fake route' });
        });
    });
    await new Promise<void>(resolve => server.listen(0, '127.0.0.1', () => resolve()));
    const addr = server.address();
    if (!addr || typeof addr === 'string') throw new Error('harness server address missing');
    return {
        url: `http://127.0.0.1:${addr.port}`,
        home,
        dataDir,
        requests,
        close: async () => {
            await new Promise<void>(resolve => server.close(() => resolve()));
            fs.rmSync(home, { recursive: true, force: true });
            fs.rmSync(dataDir, { recursive: true, force: true });
        },
    };
}

function runCli(h: CliHarness, args: string[], extraEnv: Record<string, string> = {}): Promise<CliResult> {
    const env: NodeJS.ProcessEnv = {
        PATH: '/usr/bin:/bin',
        HOME: h.home,
        ALMA_DATA_DIR: h.dataDir,
        XDG_CONFIG_HOME: path.join(h.home, '.config'),
        XDG_DATA_HOME: path.join(h.home, '.local', 'share'),
        ALMA_API_URL: h.url,
        ...extraEnv,
    } as unknown as NodeJS.ProcessEnv;
    return new Promise(resolve => {
        execFile(
            '/usr/bin/node',
            [CLI, ...args],
            { env, timeout: 15000, maxBuffer: 8 * 1024 * 1024, cwd: REPO },
            (err: (Error & { code?: string | number | null }) | null, stdout: string, stderr: string) => {
                const code = err ? (typeof err.code === 'number' ? err.code : 1) : 0;
                resolve({ code, stdout: String(stdout), stderr: String(stderr) });
            }
        );
    });
}

describe('U4 fix bin/alma contracts', () => {
    const harnesses: CliHarness[] = [];
    afterEach(async () => {
        while (harnesses.length) {
            await harnesses.pop()!.close();
        }
    });

    it('alma user show --global omits botId even when ALMA_BOT_ID is set and prints global owner', async () => {
        const h = await startCliHarness();
        harnesses.push(h);
        const r = await runCli(h, ['user', 'show', '--global'], { ALMA_BOT_ID: 'botPartner' });
        expect(r.code).toBe(0);
        expect(r.stdout).toContain('GLOBAL_OWNER_PROFILE');
        expect(r.stdout).not.toContain('BOT_PARTNER_PROFILE');
        const getReq = h.requests.find(x => x.method === 'GET' && x.url.startsWith('/api/memories/ov-user'));
        expect(getReq).toBeDefined();
        const botParam = new URL(getReq!.url, 'http://127.0.0.1').searchParams.get('botId');
        expect(botParam === null || botParam === '' || botParam === 'alma').toBe(true);
    });

    it('plain alma user show with ALMA_BOT_ID still shows partner profile', async () => {
        const h = await startCliHarness();
        harnesses.push(h);
        const r = await runCli(h, ['user', 'show'], { ALMA_BOT_ID: 'botPartner' });
        expect(r.code).toBe(0);
        expect(r.stdout).toContain('BOT_PARTNER_PROFILE');
    });

    it('alma user show prints unsynced local content instead of empty-data-loss notice', async () => {
        const h = await startCliHarness(true);
        harnesses.push(h);
        const r = await runCli(h, ['user', 'show'], {});
        expect(r.code).toBe(0);
        expect(r.stdout).toContain('LOCAL_UNSYNCED_CLI_USER');
        expect(r.stdout).not.toContain('No USER.md found');
    });

    it('alma people append uses PUT /api/people/:name with append field and turn token headers', async () => {
        const h = await startCliHarness();
        harnesses.push(h);
        const r = await runCli(h, ['people', 'append', 'Amy', 'hello world'], {
            ALMA_BOT_ID: 'botA',
            ALMA_TURN_TOKEN: 'tok-cli-a',
            ALMA_TOOL_CALL_ID: 'tc-cli-1',
        });
        expect(r.code).toBe(0);
        const writes = h.requests.filter(x => x.url.startsWith('/api/people/amy') && x.method !== 'GET');
        expect(writes).toHaveLength(1);
        expect(writes[0].method).toBe('PUT');
        expect(new URL(writes[0].url, 'http://127.0.0.1').pathname).toBe('/api/people/amy');
        expect(writes[0].body?.append).toBe('hello world');
        expect(writes[0].body?.botId).toBe('botA');
        expect(writes[0].headers['x-alma-turn-token']).toBe('tok-cli-a');
        expect(writes[0].headers['x-alma-tool-call-id']).toBe('tc-cli-1');
    });

    it('invalid ALMA_BOT_ID fails before any HTTP request on user, people, and memory file-append', async () => {
        const h = await startCliHarness();
        harnesses.push(h);
        for (const args of [
            ['user', 'show'],
            ['people', 'list'],
            ['memory', 'file-append', 'note text'],
        ]) {
            h.requests.length = 0;
            const r = await runCli(h, args, { ALMA_BOT_ID: '../evil' });
            expect(r.code, `args=${args.join(' ')}`).not.toBe(0);
            expect(h.requests, `requests for ${args.join(' ')}`).toHaveLength(0);
        }
    });
});
