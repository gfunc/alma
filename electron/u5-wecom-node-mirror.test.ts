import { afterEach, describe, expect, it, vi } from 'vitest';
import { createRequire } from 'node:module';
import { createServer, type Server } from 'node:http';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import type { AddressInfo } from 'node:net';
import { resolveChatSendPlatform, sendWecomForChatRoute, sendWecomToGo } from './wecom-send';
import { lookupTurnExternalUserIdSql, wecomMemoryUserId, wecomTurnMemoryUserId, type SqlPreparer } from './wecom-speaker';
import { runWecomTranscribe } from './wecom-transcribe';

type Row = Record<string, unknown>;
type SqlDb = {
    exec(sql: string): void;
    prepare(sql: string): { get(...params: unknown[]): unknown; run(...params: unknown[]): unknown };
    close(): void;
};
const { DatabaseSync } = createRequire(import.meta.url)('node:sqlite') as { DatabaseSync: new (path: string) => SqlDb };

describe('U5 Node wecom mirror helpers, real SQL speaker lookup and send transport', () => {
    afterEach(() => {
        vi.unstubAllEnvs();
    });

    it('resolveChatSendPlatform explicit wecom overrides telegram mapping and unknown explicit is invalid', () => {
        expect(resolveChatSendPlatform('wecom', 'telegram')).toBe('wecom');
        expect(resolveChatSendPlatform(' WECOM ', 'discord')).toBe('wecom');
        expect(resolveChatSendPlatform(undefined, 'wecom')).toBe('wecom');
        expect(resolveChatSendPlatform('', 'wecom')).toBe('wecom');
        expect(resolveChatSendPlatform('unknown-plat', 'wecom')).toBe('');
        expect(resolveChatSendPlatform('weocm', 'telegram')).toBe('');
        expect(resolveChatSendPlatform('wechat', 'telegram')).toBe('weixin');
        expect(resolveChatSendPlatform('discord', 'wecom')).toBe('discord');
        expect(resolveChatSendPlatform(undefined, 'telegram')).toBe('telegram');
    });

    it('wecomMemoryUserId uses turn row metadata externalUserId once and falls back cleanly', () => {
        expect(wecomMemoryUserId('wecom', 'wecom:u2', { externalUserId: 'u1' })).toBe('wecom:u1');
        expect(wecomMemoryUserId('wecom', 'wecom:u2', { externalUserId: 'wecom:u1' })).toBe('wecom:u1');
        expect(wecomMemoryUserId('wecom', 'wecom:u2', {})).toBe('wecom:u2');
        expect(wecomMemoryUserId('wecom', 'wecom:u2', { externalUserId: '   ' })).toBe('wecom:u2');
        expect(wecomMemoryUserId('wecom', undefined, { externalUserId: 'u1' })).toBe('wecom:u1');
        expect(wecomMemoryUserId('telegram', 'telegram:123', { externalUserId: 'u1' })).toBe('telegram:123');
        expect(wecomMemoryUserId('wecom', 'wecom:wecom:u9', undefined)).toBe('wecom:u9');
    });

    it('lookupTurnExternalUserIdSql queries row metadata column by storage/inner IDs with assistant boundary on real SQLite', () => {
        const db = new DatabaseSync(':memory:');
        try {
            db.exec(`CREATE TABLE chat_messages (
                id TEXT PRIMARY KEY, thread_id TEXT, parent_id TEXT, slot_id TEXT, depth INTEGER,
                message TEXT, timestamp TEXT, metadata TEXT DEFAULT '{}', created_at TEXT, updated_at TEXT
            )`);
            const rows = [
                { storage: 'thr1--u1store', inner: 'ui-user-u1', parent: null, role: 'user', ext: 'u1' },
                { storage: 'thr1--a1store', inner: 'ui-asst-a1', parent: 'thr1--u1store', role: 'assistant', ext: '' },
                { storage: 'thr1--u2store', inner: 'ui-user-u2', parent: 'thr1--a1store', role: 'user', ext: 'u2' },
                { storage: 'thr1--a2store', inner: 'ui-asst-a2', parent: 'thr1--u2store', role: 'assistant', ext: '' },
            ];
            rows.forEach((r, i) => {
                const innerMeta = i === 2 ? { externalUserId: 'inner-should-not-beat-row-col' } : {};
                db.prepare(
                    'INSERT INTO chat_messages (id, thread_id, parent_id, slot_id, depth, message, timestamp, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)'
                ).run(
                    r.storage,
                    't1',
                    r.parent,
                    'slot-' + r.storage,
                    i,
                    JSON.stringify({ id: r.inner, role: r.role, parts: [{ type: 'text', text: 't' }], metadata: innerMeta }),
                    `2026-12-27T03:00:0${i}.000Z`,
                    JSON.stringify(r.ext ? { externalUserId: r.ext } : {}),
                    `2026-12-27T03:00:0${i}.000Z`,
                    `2026-12-27T03:00:0${i}.000Z`
                );
            });
            const sq: SqlPreparer = db;
            expect(lookupTurnExternalUserIdSql(sq, 't1', 'thr1--a1store')).toBe('u1');
            expect(lookupTurnExternalUserIdSql(sq, 't1', 'ui-asst-a1')).toBe('u1');
            expect(lookupTurnExternalUserIdSql(sq, 't1', 'ui-user-u1')).toBe('u1');
            expect(lookupTurnExternalUserIdSql(sq, 't1', 'thr1--a2store')).toBe('u2');
            expect(lookupTurnExternalUserIdSql(sq, 't1', 'missing-anchor')).toBe('u2');
            expect(wecomTurnMemoryUserId(sq, 't1', 'wecom:u2', 'thr1--a1store')).toBe('wecom:u1');
            expect(wecomTurnMemoryUserId(sq, 't1', 'wecom:u1', 'thr1--a2store')).toBe('wecom:u2');

            db.prepare(
                "INSERT INTO chat_messages (id, thread_id, parent_id, message, timestamp, metadata) VALUES ('thr1--u3store', 't1', 'thr1--a2store', ?, ?, ?)"
            ).run(JSON.stringify({ id: 'ui-user-u3', role: 'user', parts: [] }), '2026-12-27T03:00:04.000Z', '{"externalUserId":"wecom:u7"}');
            expect(lookupTurnExternalUserIdSql(sq, 't1', 'ui-user-u3')).toBe('u7');
            expect(wecomTurnMemoryUserId(sq, 't1', 'wecom:u2', 'ui-user-u3')).toBe('wecom:u7');
        } finally {
            db.close();
        }
    });

    it('sendWecomForChatRoute posts raw chatId and payload to Go wecom route with captured secret and 400 on unknown explicit', async () => {
        type Seen = { url: string; body: Row; secret: string | null; hasSecretKey: boolean };
        const seen: Seen[] = [];
        const srv: Server = createServer((req, res) => {
            let raw = '';
            req.on('data', c => {
                raw += String(c);
            });
            req.on('end', () => {
                seen.push({
                    url: req.url || '',
                    body: raw ? (JSON.parse(raw) as Row) : {},
                    secret: (req.headers['x-alma-go-secret'] as string | undefined) ?? null,
                    hasSecretKey: 'x-alma-go-secret' in req.headers,
                });
                res.writeHead(200, { 'Content-Type': 'application/json' });
                res.end(JSON.stringify({ ok: true }));
            });
        });
        await new Promise<void>(r => srv.listen(0, '127.0.0.1', r));
        const port = (srv.address() as AddressInfo).port;
        vi.stubEnv('ALMA_PORT', String(port));
        try {
            const r1 = await sendWecomForChatRoute('wecom', 'telegram', 'A205820', { text: 'hello raw' }, 'secret-from-server-capture');
            expect(r1).toEqual({ ok: true });
            expect(seen[0].url).toBe('/api/wecom/chats/A205820/send');
            expect(seen[0].body).toEqual({ text: 'hello raw' });
            expect(seen[0].secret).toBe('secret-from-server-capture');

            const r2 = await sendWecomForChatRoute('WECOM', 'telegram', 'group/id+x', { filePath: '/tmp/a.pdf', caption: 'doc' }, '');
            expect(r2).toEqual({ ok: true });
            expect(seen[1].url).toBe('/api/wecom/chats/' + encodeURIComponent('group/id+x') + '/send');
            expect(seen[1].body).toEqual({ filePath: '/tmp/a.pdf', caption: 'doc' });
            expect(seen[1].hasSecretKey).toBe(false);

            const before = seen.length;
            const bad = await sendWecomForChatRoute('weocm', 'telegram', 'A205820', { text: 'should not go to telegram' }, 's');
            expect(bad).not.toBeNull();
            if (bad && 'status' in bad) expect(bad.status).toBe(400);
            expect(seen.length).toBe(before);

            const passthrough = await sendWecomForChatRoute(undefined, 'telegram', '12345', { text: 'tg' });
            expect(passthrough).toBeNull();
            expect(seen.length).toBe(before);

            const direct = await sendWecomToGo('A205820', { text: 'direct' }, undefined, 'k');
            expect(direct).toEqual({ ok: true });
        } finally {
            await new Promise<void>(r => srv.close(() => r()));
        }
    });

    it('runWecomTranscribe prefers cloud text then local whisper and returns empty string on empty result', async () => {
        const r1 = await runWecomTranscribe('/tmp/v.amr', {
            cloud: async () => ' cloud words ',
            local: async () => 'local words',
            whisper: () => ({ model: 'base', language: 'auto' }),
        });
        expect(r1).toBe('cloud words');

        const localCalls: Array<{ model: string; language: string }> = [];
        const r2 = await runWecomTranscribe('/tmp/v.amr', {
            cloud: async () => null,
            local: async (_p, model, language) => {
                localCalls.push({ model, language });
                return null;
            },
            whisper: () => ({ model: 'small', language: 'zh' }),
        });
        expect(r2).toBe('');
        expect(localCalls).toEqual([{ model: 'small', language: 'zh' }]);
    });

    it('server.ts delegates to tested send and speaker helpers (secondary wiring guard)', () => {
        const src = readFileSync(resolve('electron/server.ts'), 'utf8');
        expect(src).toContain('sendWecomForChatRoute(');
        expect(src).toContain('wecomTurnMemoryUserId(');
        expect(src).toContain('sendWecomCronText(target, text, GO_BRIDGE_SECRET)');
    });
});
