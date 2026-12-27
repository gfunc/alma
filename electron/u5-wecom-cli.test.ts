import { describe, expect, it, beforeAll, afterAll } from 'vitest';
import { createServer, type Server } from 'node:http';
import { spawn } from 'node:child_process';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

type JsonObj = Record<string, unknown>;
type SeenReq = { method: string; url: string; body: JsonObj };

function asObj(v: unknown): JsonObj {
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as JsonObj) : {};
}

function runAlma(home: string, base: string, args: string[]): Promise<{ code: number | null; stdout: string; stderr: string }> {
    return new Promise(resolvePromise => {
        const child = spawn('/usr/bin/node', [resolve('bin/alma'), ...args], {
            cwd: resolve('.'),
            env: {
                APP_ROOT: '',
                VITE_PUBLIC: '',
                PATH: '/usr/bin:/bin',
                HOME: home,
                XDG_CONFIG_HOME: join(home, '.config'),
                XDG_DATA_HOME: join(home, '.local', 'share'),
                ALMA_DATA_DIR: join(home, 'data'),
                ALMA_API_URL: base,
            },
        });
        let stdout = '';
        let stderr = '';
        child.stdout.on('data', d => {
            stdout += String(d);
        });
        child.stderr.on('data', d => {
            stderr += String(d);
        });
        child.on('close', code => resolvePromise({ code, stdout, stderr }));
    });
}

describe('U5 alma CLI wecom send and cron delivery flags', () => {
    let server: Server;
    let base = '';
    let home = '';
    const reqs: SeenReq[] = [];

    beforeAll(async () => {
        home = mkdtempSync(join(tmpdir(), 'u5-cli-home-'));
        server = createServer((req, res) => {
            let raw = '';
            req.on('data', c => {
                raw += String(c);
            });
            req.on('end', () => {
                let parsed: JsonObj = {};
                try {
                    parsed = asObj(raw ? JSON.parse(raw) : {});
                } catch {
                    parsed = { _raw: raw };
                }
                reqs.push({ method: req.method || '', url: req.url || '', body: parsed });
                res.setHeader('Content-Type', 'application/json');
                if (req.url?.startsWith('/api/threads/')) {
                    res.statusCode = 404;
                    res.end('{}');
                    return;
                }
                if (req.url === '/api/cron/jobs' && req.method === 'POST') {
                    res.end(JSON.stringify({ id: 'job-u5-1', ...parsed }));
                    return;
                }
                res.end(JSON.stringify({ ok: true }));
            });
        });
        await new Promise<void>(r => server.listen(0, '127.0.0.1', r));
        const addr = server.address();
        if (!addr || typeof addr === 'string') throw new Error('no port');
        base = `http://127.0.0.1:${addr.port}`;
    });

    afterAll(async () => {
        await new Promise<void>(r => server.close(() => r()));
        rmSync(home, { recursive: true, force: true });
    });

    it('send text --platform wecom --chat A205820 posts platform and raw string chatId', async () => {
        reqs.length = 0;
        const r = await runAlma(home, base, ['send', 'text', '--platform', 'wecom', '--chat', 'A205820', 'hi from u5']);
        expect(r.code, `stderr=${r.stderr}`).toBe(0);
        expect(reqs).toHaveLength(1);
        expect(reqs[0].method).toBe('POST');
        expect(reqs[0].url).toBe('/api/chat/A205820/send-text');
        expect(reqs[0].body).toEqual({ text: 'hi from u5', platform: 'wecom' });
    });

    it('send text --platform wecom --file reads file text and keeps wecom platform', async () => {
        const txt = join(home, 'msg.txt');
        writeFileSync(txt, 'file body line 1\nline 2\n');
        reqs.length = 0;
        const r = await runAlma(home, base, ['send', 'text', '--platform', 'wecom', '--chat', 'A205820', '--file', txt]);
        expect(r.code, `stderr=${r.stderr}`).toBe(0);
        expect(reqs).toHaveLength(1);
        expect(reqs[0].url).toBe('/api/chat/A205820/send-text');
        expect(reqs[0].body.platform).toBe('wecom');
        expect(reqs[0].body.text).toBe('file body line 1\nline 2\n');
    });

    it('send file --platform wecom --chat A205820 sends document with platform in body', async () => {
        const pdf = join(home, 'u5-brief.pdf');
        writeFileSync(pdf, '%PDF-1.4\n% u5 fake test pdf content\n');
        reqs.length = 0;
        const r = await runAlma(home, base, ['send', 'file', '--platform', 'wecom', '--chat', 'A205820', pdf]);
        expect(r.code, `stderr=${r.stderr}`).toBe(0);
        expect(reqs.length).toBeGreaterThanOrEqual(1);
        const sendReqs = reqs.filter(q => q.url.startsWith('/api/chat/A205820/send-'));
        expect(sendReqs).toHaveLength(1);
        expect(sendReqs[0].url).toBe('/api/chat/A205820/send-document');
        expect(sendReqs[0].body.platform).toBe('wecom');
        expect(sendReqs[0].body.filePath).toBe(pdf);
    });

    it('cron add --delivery-platform wecom --deliver-to A205820 builds isolated job payload', async () => {
        reqs.length = 0;
        const r = await runAlma(home, base, [
            'cron',
            'add',
            'u5morning',
            'cron',
            '48 8 * * *',
            '--mode',
            'isolated',
            '--prompt',
            'brief me',
            '--delivery-platform',
            'wecom',
            '--deliver-to',
            'A205820',
            '--timezone',
            'Asia/Shanghai',
        ]);
        expect(r.code, `stderr=${r.stderr}`).toBe(0);
        const post = reqs.find(q => q.url === '/api/cron/jobs' && q.method === 'POST');
        expect(post, `no POST /api/cron/jobs, got ${JSON.stringify(reqs)} stderr=${r.stderr}`).toBeTruthy();
        expect(post!.body.executionMode).toBe('isolated');
        const payload = asObj(post!.body.payload);
        expect(payload.deliveryPlatform).toBe('wecom');
        expect(payload.deliverTo).toBe('A205820');
    });

    it('cron add --disabled passes enabled:false in create body', async () => {
        reqs.length = 0;
        const r = await runAlma(home, base, ['cron', 'add', 'u6disabled', 'cron', '0 6 * * *', '--prompt', 'harvest later', '--disabled']);
        expect(r.code, `stderr=${r.stderr}`).toBe(0);
        const post = reqs.find(q => q.url === '/api/cron/jobs' && q.method === 'POST');
        expect(post, `no POST /api/cron/jobs, got ${JSON.stringify(reqs)}`).toBeTruthy();
        expect(post!.body.enabled).toBe(false);
    });

    it('send and cron usage strings list wecom', async () => {
        const t = await runAlma(home, base, ['send', 'text', '--help']);
        expect(`${t.stdout}\n${t.stderr}`).toContain('wecom');
        const c = await runAlma(home, base, ['cron', 'add']);
        expect(`${c.stdout}\n${c.stderr}`).toContain('wecom');
    });
});
