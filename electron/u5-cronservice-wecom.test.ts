import { afterEach, describe, expect, it, vi } from 'vitest';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

vi.mock('./database-sqlite', () => ({
    databaseService: {
        getSqlite: () => null,
        getThreadById: () => null,
    },
}));

type DeliverFn = ((target: string, text: string) => Promise<void>) | null;

describe('U5 Node cronService wecom delivery', () => {
    afterEach(() => {
        vi.unstubAllEnvs();
        vi.unstubAllGlobals();
        vi.restoreAllMocks();
    });

    it('deliveryFn("wecom") posts to Go wecom send route with raw string target and no quiet send', async () => {
        const dataDir = mkdtempSync(join(tmpdir(), 'u5-cronsvc-'));
        vi.stubEnv('ALMA_DATA_DIR', dataDir);
        vi.stubEnv('ALMA_PORT', '43123');
        vi.stubEnv('ALMA_GO_BRIDGE_SECRET', 'u5-test-secret');

        const { CronService, isQuietRunReply } = await import('./services/cronService');
        const svc = new CronService(0) as unknown as { deliveryFn(platform: string): DeliverFn };
        const fn = svc.deliveryFn('wecom');
        expect(fn, 'deliveryFn("wecom") must return a WeCom delivery function instead of null/Telegram fallback').not.toBeNull();

        const calls: Array<{ url: string; body: unknown; headers: Record<string, string> }> = [];
        vi.stubGlobal('fetch', async (input: string | URL | Request, init?: RequestInit) => {
            const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
            const rawHeaders = (init?.headers ?? {}) as Record<string, string>;
            calls.push({ url, body: init?.body ? JSON.parse(String(init.body)) : null, headers: rawHeaders });
            return new Response(JSON.stringify({ ok: true }), { status: 200, headers: { 'Content-Type': 'application/json' } });
        });

        expect(isQuietRunReply('(no output)')).toBe(true);
        expect(isQuietRunReply('Morning briefing content')).toBe(false);

        if (fn) {
            await fn('A205820', 'Morning briefing content');
        }
        expect(calls).toHaveLength(1);
        expect(calls[0].url).toContain('/api/wecom/chats/A205820/send');
        expect(calls[0].body).toEqual({ text: 'Morning briefing content' });
        const secretHeader = calls[0].headers['X-Alma-Go-Secret'] ?? calls[0].headers['x-alma-go-secret'];
        expect(secretHeader).toBe('u5-test-secret');

        const quietText = '(no output)';
        if (!isQuietRunReply(quietText) && fn) {
            await fn('A205820', quietText);
        }
        expect(calls).toHaveLength(1);
        rmSync(dataDir, { recursive: true, force: true });
    });
});
