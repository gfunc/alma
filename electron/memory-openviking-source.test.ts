import { describe, expect, it, vi } from 'vitest';
import { isOpenVikingMemorySource, MemoryService, openVikingMemorySourceEnabled } from './memory-service';

describe('openviking memory source pure guards', () => {
    it('isOpenVikingMemorySource matches only object source === openviking', () => {
        expect(isOpenVikingMemorySource({ source: 'openviking' })).toBe(true);
        for (const bad of [
            undefined,
            null,
            {},
            { source: 'builtin' },
            { source: 'mcp' },
            { source: 'OpenViking' },
            { source: 'openviking ' },
            { source: 1 },
            'openviking',
            ['openviking'],
        ]) {
            expect(isOpenVikingMemorySource(bad)).toBe(false);
        }
    });

    it('openVikingMemorySourceEnabled parses settingsData safely across source matrix', () => {
        expect(openVikingMemorySourceEnabled(JSON.stringify({ memory: { source: 'openviking' } }))).toBe(true);
        for (const settings of [
            undefined,
            null,
            '',
            'not json {',
            '{}',
            '{"memory":null}',
            JSON.stringify({ memory: { source: 'builtin' } }),
            JSON.stringify({ memory: { source: 'mcp', mcpServer: 'magpie' } }),
            JSON.stringify({ memory: { source: 42 } }),
        ]) {
            expect(openVikingMemorySourceEnabled(settings)).toBe(false);
        }
    });
});

function makeMockSqlite(settings: unknown) {
    const exec = vi.fn();
    const run = vi.fn();
    const vecAll = vi.fn((): unknown[] => []);
    const prepare = vi.fn((sql: string) => {
        if (sql.includes('app_settings')) {
            return {
                get: () => (settings === undefined ? undefined : { settings_data: JSON.stringify(settings) }),
            };
        }
        if (sql.includes('memory_embeddings') && sql.trim().toUpperCase().startsWith('SELECT')) {
            return { run, get: () => ({ cnt: 1 }), all: vecAll };
        }
        return { run, get: () => ({ cnt: 1 }), all: () => [] };
    });
    return { exec, run, prepare, vecAll };
}

type GuardedMethods = Pick<MemoryService, 'addMemory' | 'clearAllMemories' | 'deleteMemoriesByThreadId' | 'searchMemories'>;

function makeServiceWithSettings(settings: unknown): { svc: GuardedMethods; sqlite: ReturnType<typeof makeMockSqlite> } {
    const sqlite = makeMockSqlite(settings);
    const raw = new MemoryService() as unknown as { sqlite: unknown; db: unknown };
    raw.sqlite = sqlite;
    raw.db = {
        insert: () => ({
            values: () => ({
                returning: () => ({
                    get: () => ({ id: 'local-id', content: 'x' }),
                }),
            }),
        }),
        delete: () => ({ run: vi.fn(), where: () => ({ run: vi.fn() }) }),
        select: () => ({ from: () => ({ where: () => ({ all: () => [] }) }) }),
    };
    return { svc: raw as unknown as GuardedMethods, sqlite };
}

describe('MemoryService Node fallback guards when source is openviking', () => {
    it('addMemory refuses local SQLite insert instead of writing local memories', async () => {
        const { svc, sqlite } = makeServiceWithSettings({ memory: { source: 'openviking' } });
        await expect(svc.addMemory('should not be stored locally', [0.1, 0.2, 0.3, 0.4])).rejects.toThrow(/openviking/i);
        const insertCalls = sqlite.prepare.mock.calls.filter(([sql]) => String(sql).includes('INSERT INTO memory_embeddings'));
        expect(insertCalls.length).toBe(0);
    });

    it('clearAllMemories and deleteMemoriesByThreadId refuse to wipe local tables in openviking mode', () => {
        const { svc, sqlite } = makeServiceWithSettings({ memory: { source: 'openviking' } });
        expect(() => svc.clearAllMemories()).toThrow(/openviking/i);
        expect(() => svc.deleteMemoriesByThreadId('t1')).toThrow(/openviking/i);
        expect(sqlite.exec.mock.calls.filter(([sql]) => String(sql).includes('DELETE'))).toHaveLength(0);
    });

    it('searchMemories returns empty local vector results without querying sqlite-vec in openviking mode', async () => {
        const { svc, sqlite } = makeServiceWithSettings({ memory: { source: 'openviking' } });
        await expect(svc.searchMemories([0.1, 0.2, 0.3, 0.4], { limit: 5 })).resolves.toEqual([]);
        expect(sqlite.vecAll).not.toHaveBeenCalled();
    });

    it('builtin, mcp, and unset source keep local MemoryService behavior unchanged (no openviking refusal)', () => {
        for (const settings of [undefined, { memory: {} }, { memory: { source: 'builtin' } }, { memory: { source: 'mcp' } }]) {
            const { svc, sqlite } = makeServiceWithSettings(settings);
            expect(() => svc.clearAllMemories()).not.toThrow();
            expect(sqlite.exec).toHaveBeenCalled();
            sqlite.exec.mockClear();
        }
    });
});
