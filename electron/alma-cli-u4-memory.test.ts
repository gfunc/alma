import { execFile } from 'node:child_process';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { promisify } from 'node:util';
import { afterEach, describe, expect, it } from 'vitest';

const execFileAsync = promisify(execFile);
const REPO = path.resolve(__dirname, '..');
const CLI = path.join(REPO, 'bin', 'alma');

interface Recorded {
    method: string;
    url: string;
    body: Record<string, unknown> | null;
}

interface Harness {
    url: string;
    requests: Recorded[];
    home: string;
    dataDir: string;
    close: () => Promise<void>;
}

async function startHarness(): Promise<Harness> {
    const requests: Recorded[] = [];
    const home = fs.mkdtempSync(path.join(os.tmpdir(), 'u4-cli-home-'));
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'u4-cli-data-'));
    const server = http.createServer((req, res) => {
        const chunks: Buffer[] = [];
        req.on('data', c => chunks.push(c));
        req.on('end', () => {
            const raw = Buffer.concat(chunks).toString('utf8');
            let body: Record<string, unknown> | null = null;
            try {
                body = raw ? (JSON.parse(raw) as Record<string, unknown>) : null;
            } catch {
                body = null;
            }
            requests.push({ method: req.method || '', url: req.url || '', body });
            const u = new URL(req.url || '/', 'http://127.0.0.1');
            res.setHeader('Content-Type', 'application/json');
            const send = (code: number, obj: unknown) => {
                res.statusCode = code;
                res.end(JSON.stringify(obj));
            };
            if (req.method === 'GET' && u.pathname === '/api/memories/ov-user') {
                return send(200, { found: true, content: 'SERVER_USER_PROFILE\n', rel: 'USER.md', synced: true });
            }
            if (req.method === 'PUT' && u.pathname === '/api/memories/ov-user') {
                return send(200, { found: true, content: body?.content ?? '', rel: 'USER.md', synced: true });
            }
            if (req.method === 'POST' && u.pathname === '/api/memories/ov-user/append') {
                return send(200, { found: true, content: 'appended', rel: 'USER.md', synced: true });
            }
            if (req.method === 'GET' && u.pathname === '/api/people') {
                return send(200, [{ name: 'amy', content: 'line1\nline2', raw: 'line1\nline2\n', frontmatter: {}, hasAvatar: false }]);
            }
            if (u.pathname.startsWith('/api/people/')) {
                const name = decodeURIComponent(u.pathname.slice('/api/people/'.length).replace('/append', ''));
                if (req.method === 'GET') {
                    return send(200, { name, content: 'body', raw: 'RAW_PROFILE_MD\n', frontmatter: {}, hasAvatar: false });
                }
                if (req.method === 'POST' && u.pathname.endsWith('/append')) {
                    return send(200, { name, content: 'appended', raw: 'appended', frontmatter: {}, hasAvatar: false });
                }
                if (req.method === 'PUT') {
                    const rawVal = typeof body?.append === 'string' ? `appended:${String(body.append)}` : typeof body?.raw === 'string' ? body.raw : '';
                    return send(200, { name, content: rawVal, raw: rawVal, frontmatter: {}, hasAvatar: false });
                }
                if (req.method === 'DELETE') {
                    return send(200, { success: true });
                }
            }
            if (req.method === 'POST' && u.pathname === '/api/memories/ov-file-append') {
                return send(200, { ok: true, rel: body?.file || `memory/${body?.date || '2026-12-27'}.md`, content: body?.text || '', synced: true });
            }
            send(404, { error: 'unhandled fake route' });
        });
    });
    await new Promise<void>(resolve => server.listen(0, '127.0.0.1', () => resolve()));
    const addr = server.address();
    if (!addr || typeof addr === 'string') throw new Error('server listen failed');
    if (addr.port === 1933 || addr.port === 23001 || addr.port === 23011 || addr.port === 8088) {
        throw new Error(`refusing reserved port ${addr.port}`);
    }
    return {
        url: `http://127.0.0.1:${addr.port}`,
        requests,
        home,
        dataDir,
        close: () =>
            new Promise<void>(resolve => {
                server.close(() => {
                    fs.rmSync(home, { recursive: true, force: true });
                    fs.rmSync(dataDir, { recursive: true, force: true });
                    resolve();
                });
            }),
    };
}

async function runCLI(h: Harness, args: string[], extraEnv: Record<string, string> = {}): Promise<{ code: number | null; stdout: string; stderr: string }> {
    const env: NodeJS.ProcessEnv = {
        ...process.env,
        PATH: '/usr/bin:/bin',
        HOME: h.home,
        ALMA_DATA_DIR: h.dataDir,
        XDG_CONFIG_HOME: path.join(h.home, '.config'),
        XDG_DATA_HOME: path.join(h.home, '.local', 'share'),
        ALMA_API_URL: h.url,
        ...extraEnv,
    };
    try {
        const r = await execFileAsync('/usr/bin/node', [CLI, ...args], { cwd: h.home, env, timeout: 15000 });
        return { code: 0, stdout: r.stdout, stderr: r.stderr };
    } catch (err) {
        const e = err as { code?: unknown; stdout?: string; stderr?: string };
        return { code: typeof e.code === 'number' ? e.code : -1, stdout: String(e.stdout ?? ''), stderr: String(e.stderr ?? '') };
    }
}

describe('alma CLI user/people/memory file convergence over HTTP', () => {
    const cleanups: Array<() => Promise<void>> = [];
    afterEach(async () => {
        while (cleanups.length) {
            await cleanups.pop()!();
        }
    });

    const mk = async () => {
        const h = await startHarness();
        cleanups.push(h.close);
        return h;
    };

    it('alma user set goes over HTTP without writing local USER.md, honoring ALMA_BOT_ID', async () => {
        const h = await mk();
        const r1 = await runCLI(h, ['user', 'set', 'GLOBAL SET BODY']);
        expect(r1.code, r1.stderr).toBe(0);
        expect(r1.stdout).toContain('USER.md updated');
        const puts = h.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/memories/ov-user'));
        expect(puts.length).toBe(1);
        expect(puts[0].body?.content).toBe('GLOBAL SET BODY');
        expect(puts[0].body?.botId || '').toBe('');
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'USER.md'))).toBe(false);

        const r2 = await runCLI(h, ['user', 'set', 'BOT SET BODY'], { ALMA_BOT_ID: 'botCliU4' });
        expect(r2.code, r2.stderr).toBe(0);
        const puts2 = h.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/memories/ov-user'));
        expect(puts2.length).toBe(2);
        expect(puts2[1].body?.botId).toBe('botCliU4');
        expect(puts2[1].body?.content).toBe('BOT SET BODY');
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'USER.md'))).toBe(false);
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'bots'))).toBe(false);
    });

    it('alma user show reads HTTP API rather than local disk and honors ALMA_BOT_ID', async () => {
        const h = await mk();
        const r = await runCLI(h, ['user', 'show'], { ALMA_BOT_ID: 'botShowU4' });
        expect(r.code).toBe(0);
        expect(r.stdout).toContain('SERVER_USER_PROFILE');
        const gets = h.requests.filter(r => r.method === 'GET' && r.url.startsWith('/api/memories/ov-user'));
        expect(gets.length).toBe(1);
        expect(gets[0].url).toContain('botId=botShowU4');
    });

    it('alma user append posts text to server and user edit does not point to direct local file editing', async () => {
        const h = await mk();
        const r = await runCLI(h, ['user', 'append', 'new profile line']);
        expect(r.code, r.stderr).toBe(0);
        const posts = h.requests.filter(r => r.method === 'POST' && r.url.startsWith('/api/memories/ov-user/append'));
        expect(posts.length).toBe(1);
        expect(String(posts[0].body?.text ?? '')).toContain('new profile line');
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'USER.md'))).toBe(false);

        const e = await runCLI(h, ['user', 'edit']);
        expect(e.code).toBe(0);
        expect(e.stdout).toContain('alma user set');
        expect(e.stdout).not.toContain('Edit this file directly');
    });

    it('alma people add/append/show/list/delete converge over HTTP and never create local .md files', async () => {
        const h = await mk();

        const add = await runCLI(h, ['people', 'add', 'amy', 'hello amy'], { ALMA_BOT_ID: 'botPplU4' });
        expect(add.code, add.stderr).toBe(0);
        const addReqs = h.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/people/amy'));
        expect(addReqs.length).toBeGreaterThan(0);
        expect(JSON.stringify(addReqs[0].body)).toContain('hello amy');

        const app = await runCLI(h, ['people', 'append', 'bob', 'likes tea']);
        expect(app.code, app.stderr).toBe(0);
        const appReqs = h.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/people/bob') && r.body && 'append' in r.body);
        expect(appReqs.length).toBe(1);
        expect(String(appReqs[0].body?.append ?? '')).toBe('likes tea');

        const show = await runCLI(h, ['people', 'show', 'amy']);
        expect(show.code).toBe(0);
        expect(show.stdout).toContain('RAW_PROFILE_MD');
        expect(h.requests.some(r => r.method === 'GET' && r.url.startsWith('/api/people/amy'))).toBe(true);

        const list = await runCLI(h, ['people', 'list']);
        expect(list.code).toBe(0);
        expect(list.stdout).toContain('amy');

        const del = await runCLI(h, ['people', 'delete', 'bob']);
        expect(del.code).toBe(0);
        expect(h.requests.some(r => r.method === 'DELETE' && r.url.startsWith('/api/people/bob'))).toBe(true);

        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'people'))).toBe(false);
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'bots', 'botPplU4', 'people'))).toBe(false);
    });

    it('alma memory file-append posts to archive file endpoint with date and file flags', async () => {
        const h = await mk();
        const r1 = await runCLI(h, ['memory', 'file-append', 'note for today', '--date', '2026-12-27']);
        expect(r1.code, r1.stderr).toBe(0);
        const r2 = await runCLI(h, ['memory', 'file-append', 'into curated', '--file', 'MEMORY.md']);
        expect(r2.code, r2.stderr).toBe(0);
        const posts = h.requests.filter(r => r.method === 'POST' && r.url.startsWith('/api/memories/ov-file-append'));
        expect(posts.length).toBe(2);
        expect(posts[0].body?.text).toBe('note for today');
        expect(posts[0].body?.date).toBe('2026-12-27');
        expect(posts[1].body?.file).toBe('MEMORY.md');
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'memory'))).toBe(false);
        expect(fs.existsSync(path.join(h.home, '.config', 'alma', 'MEMORY.md'))).toBe(false);
    });
});
