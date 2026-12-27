import { afterEach, describe, expect, it, vi } from 'vitest';
import { createHash } from 'crypto';
import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import { createServer, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import { forwardNodePersonCreate, nodeBridgeOvMode, nodeOwnerMirrorAllowed, openVikingCfgHashForNodeSettings } from './ov-owner-gate';

function sha(b: Buffer | string): string {
    return createHash('sha256').update(b).digest('hex');
}

function settingsJSON(ov: Record<string, unknown>, source = 'openviking'): string {
    return JSON.stringify({ memory: { source, openviking: ov } });
}

describe('U5fix Node fallback OV owner gate and profile forwarding (P2-4)', () => {
    afterEach(() => {
        vi.unstubAllEnvs();
    });

    it('cfgHash formula matches Go ConfigHashForSettings for defaults and explicit values', () => {
        const k = 'secret-key';
        const keyHash = sha(k);
        const expected = sha(`http://127.0.0.1:19999\nacc1\nusr1\n${keyHash}`);
        expect(openVikingCfgHashForNodeSettings(settingsJSON({ baseUrl: 'http://127.0.0.1:19999/', apiKey: k, account: 'acc1', user: 'usr1' }))).toBe(expected);
        const defaultExpected = sha(`http://127.0.0.1:1933\n\n\n${sha('')}`);
        expect(openVikingCfgHashForNodeSettings('{}')).toBe(defaultExpected);
    });

    it('owner mirror gate returns true in builtin and fails closed in OV unless sidecar hash/cfgHash and URI match', () => {
        const home = fs.mkdtempSync(path.join(os.tmpdir(), 'u5fix-ovgate-'));
        const dataDir = path.join(home, 'data');
        const mirrorDir = path.join(home, '.config', 'alma');
        fs.mkdirSync(path.join(dataDir, 'ov-cache'), { recursive: true });
        fs.mkdirSync(mirrorDir, { recursive: true });
        const mirrorPath = path.join(mirrorDir, 'USER.md');
        const body = '---\ndiscord_id: "42"\n---\nowner body\n';
        fs.writeFileSync(mirrorPath, body);

        try {
            const ovSet = settingsJSON({ baseUrl: 'http://127.0.0.1:19999', apiKey: 'k1', account: 'a', user: 'u' });
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson: settingsJSON({}, 'builtin'), dataDir })).toBe(true);
            expect(nodeBridgeOvMode(settingsJSON({}, 'builtin'))).toBe(false);
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson: ovSet, dataDir })).toBe(false);

            const cfgHash = openVikingCfgHashForNodeSettings(ovSet);
            const entry = { sha256: sha(Buffer.from(body)), uri: 'viking://user/u/resources/alma/default/USER.md', cfgHash, rel: 'USER.md' };
            fs.writeFileSync(path.join(dataDir, 'ov-cache', 'user_md_sync.json'), JSON.stringify({ entries: { [path.resolve(mirrorPath)]: entry } }));
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson: ovSet, dataDir })).toBe(true);

            fs.writeFileSync(mirrorPath, body + 'tampered');
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson: ovSet, dataDir })).toBe(false);
            fs.writeFileSync(mirrorPath, body);

            const otherKeySet = settingsJSON({ baseUrl: 'http://127.0.0.1:19999', apiKey: 'DIFFERENT', account: 'a', user: 'u' });
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson: otherKeySet, dataDir })).toBe(false);

            fs.writeFileSync(
                path.join(dataDir, 'ov-cache', 'user_md_sync.json'),
                JSON.stringify({ entries: { [path.resolve(mirrorPath)]: { ...entry, uri: 'viking://user/u/resources/alma/bots/b1/USER.md' } } })
            );
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson: ovSet, dataDir })).toBe(false);
        } finally {
            fs.rmSync(home, { recursive: true, force: true });
        }
    });

    it('forwardNodePersonCreate forwards OV create via loopback HTTP to Go people route with 0 local .md writes', async () => {
        const home = fs.mkdtempSync(path.join(os.tmpdir(), 'u5fix-fwd-'));
        const peopleDir = path.join(home, '.config', 'alma', 'people');
        fs.mkdirSync(peopleDir, { recursive: true });
        vi.stubEnv('HOME', home);

        const calls: Array<{ method: string; url: string; body: Record<string, unknown> | null }> = [];
        const existsState = { exists: false };
        const srv: Server = createServer((req, res) => {
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(Buffer.from(c)));
            req.on('end', () => {
                const raw = Buffer.concat(chunks).toString('utf-8');
                const parsed = raw ? JSON.parse(raw) : null;
                calls.push({ method: req.method || '', url: req.url || '', body: parsed });
                res.setHeader('Content-Type', 'application/json');
                if (req.method === 'GET') {
                    if (existsState.exists) {
                        res.statusCode = 200;
                        res.end(JSON.stringify({ raw: 'existing OV content' }));
                    } else {
                        res.statusCode = 404;
                        res.end(JSON.stringify({ error: 'Person not found' }));
                    }
                    return;
                }
                if (req.method === 'PUT') {
                    if (existsState.exists) {
                        res.statusCode = 409;
                        res.end(JSON.stringify({ error: 'Person already exists' }));
                        return;
                    }
                    existsState.exists = true;
                    res.end(JSON.stringify({ raw: parsed?.raw ?? '' }));
                    return;
                }
                res.statusCode = 405;
                res.end('{}');
            });
        });
        await new Promise<void>(r => srv.listen(0, '127.0.0.1', r));
        const port = (srv.address() as AddressInfo).port;
        const content = '---\ndiscord_id: "77"\n---\nDiscord user. First seen in Discord chat.\n';

        try {
            const ok1 = await forwardNodePersonCreate({ name: 'Alice Test', content, botId: 'bot-x', port });
            expect(ok1).toBe(true);
            expect(calls.map(c => c.method)).toEqual(['PUT']);
            expect(calls[0].url).toBe(`/api/people/${encodeURIComponent('Alice Test')}?botId=bot-x`);
            expect(calls[0].body).toEqual({ raw: content, ifAbsent: true, botId: 'bot-x' });
            expect(fs.readdirSync(peopleDir)).toEqual([]);

            calls.length = 0;
            const ok2 = await forwardNodePersonCreate({ name: 'Alice Test', content, botId: 'bot-x', port });
            expect(ok2).toBe(true);
            expect(calls.map(c => c.method)).toEqual(['PUT']);
            expect(fs.readdirSync(peopleDir)).toEqual([]);

            calls.length = 0;
            vi.stubEnv('ALMA_PORT', String(port));
            const okEnvPort = await forwardNodePersonCreate({ name: 'Bob', content });
            expect(okEnvPort).toBe(true);
            expect(calls[0].url).toBe('/api/people/Bob');
        } finally {
            await new Promise<void>(r => srv.close(() => r()));
            fs.rmSync(home, { recursive: true, force: true });
        }
    });
});
