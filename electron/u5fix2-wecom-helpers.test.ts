import { afterEach, describe, expect, it, vi } from 'vitest';
import { createHash } from 'node:crypto';
import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';
import { createServer, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import { execFile } from 'child_process';
import { promisify } from 'util';
import { forwardNodePersonCreate, nodeOwnerMirrorAllowed, openVikingCfgHashForNodeSettings } from './ov-owner-gate';
import { lookupTurnExternalUserIdSql, wecomTurnMemoryUserId, type SqlPreparer } from './wecom-speaker';
import * as sendMod from './wecom-send';

type Row = Record<string, unknown>;
type SqlDb = {
    exec(sql: string): void;
    prepare(sql: string): { get(...params: unknown[]): unknown; run(...params: unknown[]): unknown };
    close(): void;
};
const { DatabaseSync } = createRequire(import.meta.url)('node:sqlite') as { DatabaseSync: new (path: string) => SqlDb };

function sha(b: Buffer | string): string {
    return createHash('sha256').update(b).digest('hex');
}

function seedSpeakerDb(db: SqlDb): void {
    db.exec(`CREATE TABLE chat_messages (
        id TEXT PRIMARY KEY, thread_id TEXT, parent_id TEXT, message TEXT, metadata TEXT
    )`);
}

function insertRow(db: SqlDb, id: string, threadId: string, parent: string | null, innerId: string, role: string, metadata: string, innerExt?: string): void {
    const innerMeta = innerExt ? { externalUserId: innerExt } : {};
    const msg = JSON.stringify({ id: innerId, role, parts: [{ type: 'text', text: 'hello' }], metadata: innerMeta });
    db.prepare('INSERT INTO chat_messages (id, thread_id, parent_id, message, metadata) VALUES (?, ?, ?, ?, ?)').run(id, threadId, parent, msg, metadata);
}

describe('U5 loop-2 bounded residual regressions (helpers and CLI)', () => {
    afterEach(() => {
        vi.unstubAllEnvs();
    });

    it('wecom speaker resolves >1200-level metadata via JS parse with zero SQLite json_extract and never maps on error', () => {
        const db = new DatabaseSync(':memory:');
        try {
            seedSpeakerDb(db);
            let deep = '"leaf"';
            for (let i = 0; i < 1300; i++) deep = `{"n":${deep}}`;
            insertRow(db, 'rowA-store', 'ts2', null, 'ui-user-A', 'user', JSON.stringify({ externalUserId: 'uA', deep: JSON.parse(deep) }));
            insertRow(db, 'rowB-store', 'ts2', 'rowA-store', 'ui-user-B', 'user', JSON.stringify({ externalUserId: 'uB' }));
            insertRow(db, 'rowInner', 'ts2', 'rowB-store', 'ui-inner', 'user', '{}', 'uInner');
            insertRow(db, 'rowLegacy', 'ts2', 'rowInner', 'ui-legacy', 'user', '{}');
            insertRow(db, 'rowBadJSON', 'ts2', 'rowLegacy', 'ui-bad', 'user', '{"externalUserId": nope');

            const sqls: string[] = [];
            const spyDb: SqlPreparer = {
                prepare(sql: string) {
                    sqls.push(sql);
                    return db.prepare(sql);
                },
            };

            const gotDeep = wecomTurnMemoryUserId(spyDb, 'ts2', 'wecom:uB', 'rowA-store');
            expect(gotDeep).toBe('wecom:uA');
            expect(gotDeep).not.toBe('wecom:uB');
            expect(sqls.length).toBeGreaterThan(0);
            expect(sqls.every(q => !/json_extract/i.test(q))).toBe(true);

            expect(wecomTurnMemoryUserId(db as SqlPreparer, 'ts2', 'wecom:uB', 'rowInner')).toBe('wecom:uInner');
            expect(wecomTurnMemoryUserId(db as SqlPreparer, 'ts2', 'wecom:uB', 'rowLegacy')).toBe('wecom:uB');

            expect(() => wecomTurnMemoryUserId(db as SqlPreparer, 'ts2', 'wecom:uB', 'rowBadJSON')).toThrow();
            void lookupTurnExternalUserIdSql;
        } finally {
            db.close();
        }

        const closedDb = new DatabaseSync(':memory:');
        seedSpeakerDb(closedDb);
        insertRow(closedDb, 'rowA', 'ts2', null, 'uiA', 'user', '{"externalUserId":"uA"}');
        closedDb.close();
        expect(() => wecomTurnMemoryUserId(closedDb as unknown as SqlPreparer, 'ts2', 'wecom:uB', 'rowA')).toThrow();
    });

    it('Node speaker call sites pass savedUserMessageId for pre-turn and guard wecomTurnMemoryUserId errors', () => {
        const src = fs.readFileSync(fileURLToPath(new URL('./server.ts', import.meta.url)), 'utf-8');
        const callIdxs: number[] = [];
        let pos = 0;
        for (;;) {
            const i = src.indexOf('wecomTurnMemoryUserId(', pos);
            if (i < 0) break;
            callIdxs.push(i);
            pos = i + 1;
        }
        expect(callIdxs.length).toBeGreaterThanOrEqual(2);
        const lastIdx = callIdxs[callIdxs.length - 1] ?? 0;
        expect(src.slice(lastIdx, lastIdx + 360)).toContain('savedUserMessageId');
        expect(/try\s*\{[^}]*wecomTurnMemoryUserId/.test(src)).toBe(true);
    });

    it('nodeOwnerMirrorAllowed resolves default dataDir from XDG_DATA_HOME and HOME when ALMA_DATA_DIR and opts.dataDir unset', () => {
        const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'u5f2-gate-'));
        try {
            const fakeHome = path.join(tmp, 'home');
            const xdg = path.join(tmp, 'xdg');
            const mirrorPath = path.join(fakeHome, '.config', 'alma', 'USER.md');
            fs.mkdirSync(path.dirname(mirrorPath), { recursive: true });
            fs.writeFileSync(mirrorPath, 'owner profile body for default dataDir gate\n');

            vi.stubEnv('HOME', fakeHome);
            vi.stubEnv('ALMA_DATA_DIR', '');
            vi.stubEnv('XDG_DATA_HOME', xdg);

            const ov = { baseUrl: 'http://127.0.0.1:19555', apiKey: 'gate-key-1', account: '', user: '' };
            const settingsJson = JSON.stringify({ memory: { source: 'openviking', openviking: ov } });
            const cfgHash = openVikingCfgHashForNodeSettings(settingsJson);
            const key = path.resolve(mirrorPath);
            const entry = {
                sha256: sha(fs.readFileSync(mirrorPath)),
                uri: 'viking://user/u1/resources/alma/default/USER.md',
                cfgHash,
                rel: 'USER.md',
            };

            const xdgDataDir = path.join(xdg, 'alma');
            fs.mkdirSync(path.join(xdgDataDir, 'ov-cache'), { recursive: true });
            fs.writeFileSync(path.join(xdgDataDir, 'ov-cache', 'user_md_sync.json'), JSON.stringify({ entries: { [key]: entry } }));

            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson, dataDir: '' })).toBe(true);

            const fallbackDir = path.join(fakeHome, '.local', 'share', 'alma', 'ov-cache');
            fs.mkdirSync(fallbackDir, { recursive: true });
            fs.writeFileSync(path.join(fallbackDir, 'user_md_sync.json'), JSON.stringify({ entries: { [key]: entry } }));
            vi.stubEnv('XDG_DATA_HOME', '');
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson, dataDir: '' })).toBe(true);

            fs.writeFileSync(mirrorPath, 'tampered bytes different hash\n');
            expect(nodeOwnerMirrorAllowed({ mirrorPath, settingsJson, dataDir: '' })).toBe(false);
        } finally {
            fs.rmSync(tmp, { recursive: true, force: true });
        }
    });

    it('forwardNodePersonCreate sends one atomic ifAbsent PUT and treats 409 as already present without appending starter', async () => {
        const starter = '---\nusername: "casey"\n---\nSTARTER_PROFILE_BODY\n';
        const originalCurated = 'CURATED_CONTENT_WRITTEN_BY_RACER\n';
        let mode: 'race' | 'always409' | 'create' = 'race';
        let stored = '';
        const calls: Array<{ method: string; body: Row | null }> = [];

        const srv: Server = createServer((req, res) => {
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(Buffer.from(c)));
            req.on('end', () => {
                const raw = Buffer.concat(chunks).toString('utf-8');
                const body = raw ? (JSON.parse(raw) as Row) : null;
                calls.push({ method: req.method || '', body });
                res.setHeader('Content-Type', 'application/json');
                if (req.method === 'GET') {
                    res.statusCode = stored ? 200 : 404;
                    res.end(JSON.stringify(stored ? { raw: stored } : { error: 'Person not found' }));
                    return;
                }
                if (req.method === 'PUT' && body) {
                    if (mode === 'always409' || (body.ifAbsent === true && stored)) {
                        res.statusCode = 409;
                        res.end(JSON.stringify({ error: 'Person already exists' }));
                        return;
                    }
                    if (typeof body.append === 'string') {
                        stored = (stored || '') + String(body.append) + '\n';
                    } else if (typeof body.raw === 'string') {
                        stored = body.raw;
                    }
                    res.statusCode = 200;
                    res.end(JSON.stringify({ raw: stored }));
                    return;
                }
                res.statusCode = 400;
                res.end('{}');
            });
        });
        await new Promise<void>(r => srv.listen(0, '127.0.0.1', r));
        const port = (srv.address() as AddressInfo).port;

        try {
            stored = originalCurated;
            const okRace = await forwardNodePersonCreate({ name: 'Casey Race', content: starter, botId: 'bot-x', port });
            expect(okRace).toBe(true);
            expect(calls).toHaveLength(1);
            expect(calls[0]?.method).toBe('PUT');
            expect(calls[0]?.body?.ifAbsent).toBe(true);
            expect(calls[0]?.body?.append).toBeUndefined();
            expect(calls[0]?.body?.raw).toBe(starter);
            expect(stored).toBe(originalCurated);

            calls.length = 0;
            mode = 'always409';
            stored = originalCurated;
            const ok409 = await forwardNodePersonCreate({ name: 'Casey Already', content: starter, port });
            expect(ok409).toBe(true);
            expect(calls.filter(c => c.method === 'PUT')).toHaveLength(1);
            expect(calls).toHaveLength(1);
            expect(stored).toBe(originalCurated);

            calls.length = 0;
            mode = 'create';
            stored = '';
            const okNew = await forwardNodePersonCreate({ name: 'Casey New', content: starter, botId: 'bot-y', port });
            expect(okNew).toBe(true);
            expect(calls).toHaveLength(1);
            expect(calls[0]?.body).toMatchObject({ raw: starter, ifAbsent: true, botId: 'bot-y' });
        } finally {
            await new Promise<void>(r => srv.close(() => r()));
        }
    });

    it('notifyWecomSettingsResetSync broadcasts committed settings only after reset succeeded and Node reset handler calls it', () => {
        const fn = (sendMod as unknown as Record<string, unknown>)['notifyWecomSettingsResetSync'] as
            | ((resetOk: boolean, read: () => Row, broadcast: (type: string, data: unknown) => void) => boolean)
            | undefined;

        const broadcasts: Array<{ type: string; data: unknown }> = [];
        let reads = 0;
        const ok1 =
            typeof fn === 'function' &&
            fn(
                true,
                () => {
                    reads++;
                    return { memory: { source: 'builtin' }, marker: 'committed-after-reset' };
                },
                (type, data) => broadcasts.push({ type, data })
            );
        expect(ok1).toBe(true);
        expect(reads).toBe(1);
        expect(broadcasts).toEqual([{ type: 'settings_updated', data: { memory: { source: 'builtin' }, marker: 'committed-after-reset' } }]);

        if (fn) {
            const ok2 = fn(
                false,
                () => ({ bad: true }),
                (type, data) => broadcasts.push({ type, data })
            );
            expect(ok2).toBe(false);
            expect(broadcasts).toHaveLength(1);
        }

        const src = fs.readFileSync(fileURLToPath(new URL('./server.ts', import.meta.url)), 'utf-8');
        const start = src.indexOf('private resetSettings(');
        expect(start).toBeGreaterThan(0);
        const block = src.slice(start, start + 1400);
        const resetIdx = block.indexOf('databaseService.resetSettings()');
        const syncIdx = Math.max(block.indexOf('notifyWecomSettingsResetSync'), block.indexOf('broadcastSettingsSync'));
        expect(resetIdx).toBeGreaterThanOrEqual(0);
        expect(syncIdx).toBeGreaterThan(resetIdx);
    });

    it('wecomAudioUnsupported pure helper and Node send-audio route reject explicit wecom before Telegram send', () => {
        const fn = (sendMod as unknown as Record<string, unknown>)['wecomAudioUnsupported'] as ((p: unknown) => boolean) | undefined;
        const behaves =
            typeof fn === 'function' &&
            fn('wecom') === true &&
            fn(' WECOM ') === true &&
            fn('telegram') === false &&
            fn('') === false &&
            fn(undefined) === false &&
            fn(null) === false;
        expect(behaves).toBe(true);

        const src = fs.readFileSync(fileURLToPath(new URL('./server.ts', import.meta.url)), 'utf-8');
        const routeStart = src.indexOf("this.app.post('/api/chat/:chatId/send-audio'");
        expect(routeStart).toBeGreaterThan(0);
        const nextRoute = src.indexOf('this.app.post(', routeStart + 10);
        const block = src.slice(routeStart, nextRoute > 0 ? nextRoute : routeStart + 3000);
        const guardIdx = block.indexOf('wecomAudioUnsupported');
        const tgIdx = block.indexOf('sendGroupVoice');
        expect(guardIdx).toBeGreaterThanOrEqual(0);
        expect(tgIdx).toBeGreaterThan(guardIdx);
    });

    it('bin/alma rejects send audio, send music, audio, and music with --platform wecom and sends 0 /send-audio requests', async () => {
        const home = fs.mkdtempSync(path.join(os.tmpdir(), 'u5f2-cli-'));
        const clip = path.join(home, 'clip.ogg');
        fs.writeFileSync(clip, 'not-real-audio');
        const seen: Array<{ method: string; url: string }> = [];
        const srv: Server = createServer((req, res) => {
            seen.push({ method: req.method || '', url: req.url || '' });
            res.setHeader('Content-Type', 'application/json');
            res.end(JSON.stringify({ ok: true, messageId: 1 }));
        });
        await new Promise<void>(r => srv.listen(0, '127.0.0.1', r));
        const port = (srv.address() as AddressInfo).port;
        const repoRoot = fileURLToPath(new URL('..', import.meta.url));

        const execFileAsync = promisify(execFile);
        const runAlma = async (argv: string[]): Promise<{ rc: number; stderr: string }> => {
            const opts = {
                cwd: repoRoot,
                timeout: 15000,
                maxBuffer: 4 * 1024 * 1024,
                encoding: 'utf8' as const,
                env: {
                    ...process.env,
                    PATH: '/usr/bin:/bin',
                    HOME: home,
                    ALMA_DATA_DIR: path.join(home, 'data'),
                    XDG_CONFIG_HOME: path.join(home, '.config'),
                    XDG_DATA_HOME: path.join(home, '.local', 'share'),
                    ALMA_API_URL: `http://127.0.0.1:${port}`,
                    ALMA_PORT: String(port),
                },
            };
            try {
                const res = await execFileAsync('/usr/bin/node', ['bin/alma', ...argv], opts);
                return { rc: 0, stderr: String(res.stderr ?? '') };
            } catch (e) {
                const err = e as { code?: unknown; stderr?: unknown; killed?: boolean; signal?: unknown };
                if (err.killed && (err.signal === 'SIGTERM' || err.signal === 'SIGKILL')) {
                    throw new Error(`bin/alma killed by timeout/signal ${String(err.signal)}: ${argv.join(' ')} stderr=${String(err.stderr ?? '')}`);
                }
                const rc = typeof err.code === 'number' ? err.code : 1;
                return { rc, stderr: String(err.stderr ?? '') };
            }
        };

        try {
            const sendAudio = await runAlma(['send', 'audio', '--platform', 'wecom', '--chat', '12345', clip]);
            expect(sendAudio.rc).not.toBe(0);
            expect(sendAudio.stderr.toLowerCase()).toContain('wecom');
            expect(sendAudio.stderr).toContain('send file');

            const sendMusic = await runAlma(['send', 'music', '--platform', 'wecom', '--chat', '12345', clip]);
            expect(sendMusic.rc).not.toBe(0);
            expect(sendMusic.stderr.toLowerCase()).toContain('wecom');
            expect(sendMusic.stderr).toContain('send file');

            const topAudio = await runAlma(['audio', '--platform', 'wecom', clip]);
            expect(topAudio.rc).not.toBe(0);

            const topMusic = await runAlma(['music', '--platform', 'wecom', clip]);
            expect(topMusic.rc).not.toBe(0);

            const sendAudioPosts = seen.filter(r => r.method === 'POST' && r.url.includes('/send-audio'));
            expect(sendAudioPosts).toEqual([]);
            const anySendPosts = seen.filter(r => r.method === 'POST' && /send-(audio|voice|document|photo|video)/.test(r.url));
            expect(anySendPosts).toEqual([]);
        } finally {
            await new Promise<void>(r => srv.close(() => r()));
            fs.rmSync(home, { recursive: true, force: true });
        }
    });
});
