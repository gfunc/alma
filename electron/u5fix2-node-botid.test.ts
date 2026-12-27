import { describe, expect, it } from 'vitest';
import * as fs from 'node:fs';
import { fileURLToPath } from 'node:url';
import { lookupNodeBridgePeopleBotId } from './ov-owner-gate';

describe('U5 loop-2 Node bridge person create botId forwarding', () => {
    it('lookupNodeBridgePeopleBotId resolves custom Alma group bot and skips default/silent/empty', () => {
        const rows: Array<Record<string, unknown>> = [
            { bot_id: 'alma', mode: 'active' },
            { bot_id: 'botSilent', mode: 'silent' },
            { bot_id: 'botCustom', mode: 'on_mention' },
        ];
        let sawSql = '';
        const botId = lookupNodeBridgePeopleBotId(
            (_sql, ..._params) => {
                sawSql = _sql;
                return rows;
            },
            'discord',
            'chan-1'
        );
        expect(botId).toBe('botCustom');
        expect(sawSql).toContain('bot_group_memberships');
        expect(lookupNodeBridgePeopleBotId(() => [{ bot_id: 'alma' }], 'telegram', '-42')).toBeUndefined();
        expect(lookupNodeBridgePeopleBotId(() => [], 'discord', 'x')).toBeUndefined();
        expect(
            lookupNodeBridgePeopleBotId(
                () => {
                    throw new Error('no table');
                },
                'discord',
                'x'
            )
        ).toBeUndefined();
    });

    it('both Node forwardNodePersonCreate callers pass resolved botId option', () => {
        const dc = fs.readFileSync(fileURLToPath(new URL('./channels/discord-bridge.ts', import.meta.url)), 'utf-8');
        const tg = fs.readFileSync(fileURLToPath(new URL('./channels/telegram-bot.ts', import.meta.url)), 'utf-8');
        const slicesOf = (src: string): string[] => {
            const out: string[] = [];
            let p = 0;
            for (;;) {
                const i = src.indexOf('forwardNodePersonCreate(', p);
                if (i < 0) break;
                out.push(src.slice(i, i + 320));
                p = i + 1;
            }
            return out;
        };
        const dcCalls = slicesOf(dc);
        const tgCalls = slicesOf(tg);
        expect(dcCalls.length).toBeGreaterThan(0);
        expect(tgCalls.length).toBeGreaterThan(0);
        for (const c of dcCalls) expect(c).toContain('botId');
        for (const c of tgCalls) expect(c).toContain('botId');
    });
});
