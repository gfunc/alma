import { describe, expect, it } from 'vitest';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { resolveChatSendPlatform } from './wecom-send';
import { wecomMemoryUserId } from './wecom-speaker';
import { runWecomTranscribe } from './wecom-transcribe';

describe('U5 Node wecom mirror pure helpers and wiring', () => {
    it('resolveChatSendPlatform explicit wecom overrides telegram mapping and wecom mapping returns wecom', () => {
        expect(resolveChatSendPlatform('wecom', 'telegram')).toBe('wecom');
        expect(resolveChatSendPlatform(' WECOM ', 'discord')).toBe('wecom');
        expect(resolveChatSendPlatform(undefined, 'wecom')).toBe('wecom');
        expect(resolveChatSendPlatform('', 'wecom')).toBe('wecom');
        expect(resolveChatSendPlatform('unknown-plat', 'wecom')).toBe('wecom');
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

        let called = false;
        const r3 = await runWecomTranscribe('   ', {
            cloud: async () => {
                called = true;
                return 'x';
            },
            local: async () => 'y',
            whisper: () => ({ model: 'base', language: 'auto' }),
        });
        expect(r3).toBe('');
        expect(called).toBe(false);
    });

    it('server.ts send routes and speaker segments wire pure helpers without numeric WeCom chatId parse', () => {
        const src = readFileSync(resolve('electron/server.ts'), 'utf8');
        expect(src).toContain("if (row?.platform === 'wecom') return 'wecom';");
        expect(src).toContain("import { resolveChatSendPlatform, sendWecomToGo } from './wecom-send';");
        expect(src).toContain('memoryUserId = wecomMemoryUserId(memoryPlatform, memoryUserId, lastUserMsg?.metadata);');
        expect(src).toContain("memUserId = wecomMemoryUserId('wecom', memUserId, lastUserMessageForAnalysis?.metadata);");
        const idxWecom = src.indexOf("if (platform === 'wecom') {\n                    const r = await sendWecomToGo(rawChatId, { text });");
        expect(idxWecom).toBeGreaterThan(0);
    });
});
