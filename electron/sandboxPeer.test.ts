import { afterEach, describe, expect, it, vi } from 'vitest';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import express from 'express';
import { WebSocketServer } from 'ws';

import {
    LOCAL_API_SANDBOX_ERROR,
    TERMINAL_SANDBOX_ERROR,
    allowLocalAPIUpgradeRequest,
    allowTerminalUpgradeRequest,
    isProtectedLocalApiPath,
    isTerminalSocketAllowed,
    localApiPeerGuard,
    rejectSandboxTerminalRequest,
    terminalPeerGuard,
} from './sandboxPeer';

const PY_PROBE = `
import base64, http.client, json, socket, sys

host = sys.argv[1]
port = int(sys.argv[2])

def req(label, method, path, body=None, ct=None):
    conn = http.client.HTTPConnection(host, port, timeout=8)
    headers = {}
    if ct:
        headers['Content-Type'] = ct
    conn.request(method, path, body=body, headers=headers)
    r = conn.getresponse()
    b = r.read()
    r.close()
    conn.close()
    print('R\\t%s\\t%d\\t%s' % (label, r.status, base64.b64encode(b).decode()))

req('ping', 'GET', '/ping')
req('exec', 'POST', '/api/terminal/exec', json.dumps({'command': 'echo hi', 'workspaceId': 'w1'}), 'application/json')
req('create', 'POST', '/api/terminal/create', json.dumps({'workspaceId': 'w1'}), 'application/json')
req('input', 'POST', '/api/terminal/t1/input', json.dumps({'data': 'x'}), 'application/json')
req('kill', 'DELETE', '/api/terminal/t1')
req('methodbody', 'POST', '/api/terminal/method-body', json.dumps({'x': 1}), 'application/json')
req('sessions', 'GET', '/api/terminal/sessions')

s = socket.socket(socket.AF_INET6 if ':' in host else socket.AF_INET, socket.SOCK_STREAM)
s.settimeout(8)
s.connect((host, port))
s.sendall(('GET /ws/terminal/t1 HTTP/1.1\\r\\nHost: %s\\r\\nUpgrade: websocket\\r\\nConnection: Upgrade\\r\\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\\r\\nSec-WebSocket-Version: 13\\r\\n\\r\\n' % host).encode())
line = s.recv(200).split(b'\\r\\n', 1)[0].decode(errors='replace')
s.close()
parts = line.split(' ')
print('WS\\t%s' % (parts[1] if len(parts) > 1 else '-1'))
`;

type ProbeResult = { http: Record<string, { status: number; body: string }>; ws: number };

function runCmd(file: string, args: string[], env: NodeJS.ProcessEnv): Promise<{ code: number; stdout: string; stderr: string }> {
    return new Promise((resolve, reject) => {
        const child = spawn(file, args, { env, stdio: ['ignore', 'pipe', 'pipe'] });
        let stdout = '';
        let stderr = '';
        const timer = setTimeout(() => {
            child.kill('SIGKILL');
            reject(new Error(`probe timed out: ${file} stdout=${stdout} stderr=${stderr}`));
        }, 30_000);
        child.stdout.setEncoding('utf8').on('data', (c: string) => (stdout += c));
        child.stderr.setEncoding('utf8').on('data', (c: string) => (stderr += c));
        child.once('error', err => {
            clearTimeout(timer);
            reject(err);
        });
        child.once('close', code => {
            clearTimeout(timer);
            resolve({ code: code ?? -1, stdout, stderr });
        });
    });
}

async function runProbe(insideBwrap: boolean, host: string, port: number): Promise<ProbeResult> {
    const args = ['-c', PY_PROBE, host, String(port)];
    const env: NodeJS.ProcessEnv = { PATH: '/usr/bin:/bin', HOME: '/tmp', APP_ROOT: '', VITE_PUBLIC: '' };
    const r = insideBwrap
        ? await runCmd('/usr/bin/bwrap', ['--unshare-pid', '--ro-bind', '/', '/', '--proc', '/proc', '--dev', '/dev', '--', '/usr/bin/python3', ...args], env)
        : await runCmd('/usr/bin/python3', args, env);
    if (r.code !== 0) throw new Error(`probe failed code=${r.code}\nstdout=${r.stdout}\nstderr=${r.stderr}`);
    const out = r.stdout;
    const httpOut: Record<string, { status: number; body: string }> = {};
    let ws = -2;
    for (const line of out.split('\n')) {
        if (!line) continue;
        const parts = line.split('\t');
        if (parts[0] === 'R' && parts.length === 4) {
            httpOut[parts[1]] = { status: Number(parts[2]), body: Buffer.from(parts[3], 'base64').toString('utf8') };
        } else if (parts[0] === 'WS') {
            ws = Number(parts[1]);
        } else {
            throw new Error(`unexpected probe output line ${line} in ${out}`);
        }
    }
    return { http: httpOut, ws };
}

interface Harness {
    server: http.Server;
    wss: WebSocketServer;
    port: number;
    host: string;
    markerFile: string;
    hits: { guarded: number; methodBody: number; ws: number };
    close: () => Promise<void>;
}

async function startHarness(host: string, baseDir: string): Promise<Harness> {
    const app = express();
    app.use(express.json());
    const hits = { guarded: 0, methodBody: 0, ws: 0 };
    const markerFile = path.join(baseDir, 'exec-handler-marker');

    app.get('/ping', (_req, res) => res.json({ pong: true }));
    app.get('/api/terminal/sessions', (_req, res) => res.json({ sessions: [] }));
    app.post('/api/terminal/exec', terminalPeerGuard, (_req, res) => {
        hits.guarded++;
        fs.writeFileSync(markerFile, 'handler-ran');
        res.json({ ok: true });
    });
    app.post('/api/terminal/create', terminalPeerGuard, (_req, res) => {
        hits.guarded++;
        res.json({ ok: true });
    });
    app.post('/api/terminal/:id/input', terminalPeerGuard, (_req, res) => {
        hits.guarded++;
        res.json({ ok: true });
    });
    app.delete('/api/terminal/:id', terminalPeerGuard, (_req, res) => {
        hits.guarded++;
        res.json({ ok: true });
    });
    app.post('/api/terminal/method-body', (req, res) => {
        if (rejectSandboxTerminalRequest(req, res)) return;
        hits.methodBody++;
        res.json({ ok: true });
    });

    const server = http.createServer(app);
    const wss = new WebSocketServer({
        server,
        verifyClient: ({ req }, done) => {
            if (!allowTerminalUpgradeRequest(req)) {
                done(false, 403, TERMINAL_SANDBOX_ERROR);
                return;
            }
            done(true);
        },
    });
    wss.on('connection', ws => {
        hits.ws++;
        ws.on('close', () => {});
    });

    await new Promise<void>((resolve, reject) => {
        server.once('error', reject);
        server.listen(0, host, () => resolve());
    });
    const addr = server.address();
    if (!addr || typeof addr === 'string') throw new Error('server did not bind TCP port');

    return {
        server,
        wss,
        port: addr.port,
        host,
        markerFile,
        hits,
        close: async () => {
            for (const c of wss.clients) c.terminate();
            await new Promise<void>(resolve => wss.close(() => resolve()));
            await new Promise<void>(resolve => server.close(() => resolve()));
        },
    };
}

const cleanups: Array<() => Promise<void>> = [];
const tempDirs: string[] = [];

afterEach(async () => {
    while (cleanups.length) await cleanups.pop()!();
    while (tempDirs.length) fs.rmSync(tempDirs.pop()!, { recursive: true, force: true });
});

describe.runIf(process.platform === 'linux')('P0-2 Node terminal peer namespace guard (real bwrap, real HTTP/WS)', () => {
    it('has bwrap and python3 on this machine', () => {
        fs.accessSync('/usr/bin/bwrap', fs.constants.X_OK);
        fs.accessSync('/usr/bin/python3', fs.constants.X_OK);
    });

    it('allows host HTTP and WS, rejects sandboxed HTTP/WS with 403 before handler runs, keeps reads and ping open', async () => {
        const base = fs.mkdtempSync('/var/tmp/u2-peer-ts-');
        tempDirs.push(base);
        const h = await startHarness('127.0.0.1', base);
        cleanups.push(h.close);

        const outside = await runProbe(false, '127.0.0.1', h.port);
        expect(outside.http.ping.status).toBe(200);
        expect(outside.http.sessions.status).toBe(200);
        for (const k of ['exec', 'create', 'input', 'kill', 'methodbody']) {
            expect(outside.http[k]?.status, `outside ${k} body ${outside.http[k]?.body}`).toBe(200);
        }
        expect(outside.ws).toBe(101);
        await new Promise(r => setTimeout(r, 150));
        expect(h.hits.guarded).toBe(4);
        expect(h.hits.methodBody).toBe(1);
        expect(h.hits.ws).toBe(1);
        expect(fs.existsSync(h.markerFile)).toBe(true);

        fs.rmSync(h.markerFile, { force: true });
        const beforeHits = { ...h.hits };

        const inside = await runProbe(true, '127.0.0.1', h.port);
        expect(inside.http.ping.status).toBe(200);
        expect(inside.http.sessions.status).toBe(200);
        for (const k of ['exec', 'create', 'input', 'kill', 'methodbody']) {
            const got = inside.http[k];
            expect(got?.status, `inside ${k} got ${got?.status} body ${got?.body}`).toBe(403);
            expect(got ? JSON.parse(got.body) : null).toEqual({ error: TERMINAL_SANDBOX_ERROR });
        }
        expect(inside.ws).toBe(403);
        await new Promise(r => setTimeout(r, 150));
        expect(h.hits).toEqual(beforeHits);
        expect(fs.existsSync(h.markerFile)).toBe(false);
    });

    it('guards IPv6 loopback peers as well', async () => {
        const base = fs.mkdtempSync('/var/tmp/u2-peer-ts6-');
        tempDirs.push(base);
        const h = await startHarness('::1', base);
        cleanups.push(h.close);

        const outside = await runProbe(false, '::1', h.port);
        expect(outside.http.exec.status).toBe(200);
        expect(outside.ws).toBe(101);

        fs.rmSync(h.markerFile, { force: true });
        const beforeHits = { ...h.hits };
        const inside = await runProbe(true, '::1', h.port);
        expect(inside.http.ping.status).toBe(200);
        expect(inside.http.exec.status).toBe(403);
        expect(inside.http.methodbody.status).toBe(403);
        expect(inside.ws).toBe(403);
        await new Promise(r => setTimeout(r, 100));
        expect(h.hits).toEqual(beforeHits);
        expect(fs.existsSync(h.markerFile)).toBe(false);
    });

    it('fails closed on loopback requests whose peer socket or ports cannot be resolved', () => {
        expect(isTerminalSocketAllowed({})).toBe(false);
        expect(isTerminalSocketAllowed({ remoteAddress: '127.0.0.1', localAddress: '127.0.0.1' })).toBe(false);
        expect(
            isTerminalSocketAllowed({
                remoteAddress: '127.0.0.1',
                remotePort: 1,
                localAddress: '127.0.0.1',
                localPort: 9,
            })
        ).toBe(false);
    });
});

describe('local API sandbox peer guard', () => {
    it('protects settings, providers, bun and models paths and leaves ordinary routes open', () => {
        expect(isProtectedLocalApiPath('GET', '/api/settings')).toBe(true);
        expect(isProtectedLocalApiPath('PUT', '/api/settings')).toBe(true);
        expect(isProtectedLocalApiPath('POST', '/api/settings/reset')).toBe(true);
        expect(isProtectedLocalApiPath('GET', '/api/providers')).toBe(true);
        expect(isProtectedLocalApiPath('PUT', '/api/providers/magpie')).toBe(true);
        expect(isProtectedLocalApiPath('POST', '/api/bun/execute')).toBe(true);
        expect(isProtectedLocalApiPath('GET', '/api/bun/status')).toBe(true);
        expect(isProtectedLocalApiPath('GET', '/api/models')).toBe(true);
        expect(isProtectedLocalApiPath('GET', '/api/settings-public')).toBe(false);
        expect(isProtectedLocalApiPath('GET', '/api/health')).toBe(false);
        expect(isProtectedLocalApiPath('POST', '/api/memories')).toBe(false);
    });

    it('passes non-protected requests through and fails closed on local namespace lookup failure for protected routes', () => {
        const next = vi.fn();
        type ReqArg = Parameters<typeof localApiPeerGuard>[0];
        type ResArg = Parameters<typeof localApiPeerGuard>[1];
        const res = { status: vi.fn().mockReturnThis(), json: vi.fn().mockReturnThis() } as unknown as ResArg;
        const sock = { remoteAddress: '127.0.0.1', remotePort: 1, localAddress: '127.0.0.1', localPort: 9 };
        const mkReq = (method: string, url: string) => ({ method, url, originalUrl: url, socket: sock }) as unknown as ReqArg;

        localApiPeerGuard(mkReq('POST', '/api/memories'), res, next);
        expect(next).toHaveBeenCalledTimes(1);
        expect(res.status).not.toHaveBeenCalled();

        next.mockClear();
        localApiPeerGuard(mkReq('GET', '/api/settings'), res, next);
        expect(next).not.toHaveBeenCalled();
        expect(res.status).toHaveBeenCalledWith(403);
        expect(res.json as unknown as ReturnType<typeof vi.fn>).toHaveBeenCalledWith({ error: LOCAL_API_SANDBOX_ERROR });

        expect(allowLocalAPIUpgradeRequest({ url: '/ws/settings', socket: sock })).toBe(false);
        expect(allowLocalAPIUpgradeRequest({ url: '/ws/providers', socket: sock })).toBe(false);
        expect(allowLocalAPIUpgradeRequest({ url: '/ws/bun/abc', socket: sock })).toBe(false);
        expect(allowLocalAPIUpgradeRequest({ url: '/ws/threads', socket: sock })).toBe(true);
    });
});
