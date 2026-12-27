import { afterEach, describe, expect, it, vi } from 'vitest';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { OPENVIKING_READ_ONLY_TOOLS, filterOpenVikingMCPTools } from './openviking-mcp-tools';

const ALL18 = [
    'read',
    'find',
    'search',
    'grep',
    'list',
    'tree',
    'glob',
    'download',
    'session_history',
    'remember',
    'write',
    'edit',
    'rm',
    'mv',
    'add_resource',
    'add_skill',
    'find_mcp_tools',
    'invoke_mcp_tool',
];
const EXPECTED9 = ['download', 'find', 'glob', 'grep', 'list', 'read', 'search', 'session_history', 'tree'];
const EXCLUDED = ['remember', 'write', 'edit', 'rm', 'mv', 'add_resource', 'add_skill', 'find_mcp_tools', 'invoke_mcp_tool'];

describe('U5 OpenViking read-only MCP discovery filter (TS)', () => {
    afterEach(() => {
        vi.resetModules();
        vi.unstubAllEnvs();
    });

    it('pure filter keeps only the canonical 9 read-only tools on openviking and leaves other servers untouched', () => {
        const tools = [...ALL18, 'ls', 'mkdir', 'call_tool', 'tool_search'].map(n => ({ name: n, description: n, inputSchema: { type: 'object' } }));
        const got = filterOpenVikingMCPTools('openviking', tools);
        const names = got.map(t => t.name).sort();
        expect(names).toEqual([...EXPECTED9].sort());
        for (const banned of EXCLUDED) {
            expect(names).not.toContain(banned);
        }
        expect([...OPENVIKING_READ_ONLY_TOOLS].sort()).toEqual([...EXPECTED9].sort());

        const other = filterOpenVikingMCPTools('other-mcp', tools);
        expect(other).toBe(tools);
        expect(filterOpenVikingMCPTools('openviking-extra', tools)).toBe(tools);
    });

    it('mcp-client.ts filters instance.tools both from Go state and its own discovery map', async () => {
        const home = mkdtempSync(join(tmpdir(), 'u5-mcp-ts-home-'));
        vi.stubEnv('HOME', home);
        try {
            const { mcpClientManager } = await import('./mcp-client');
            mcpClientManager.useGoServer('http://127.0.0.1:9', 's');
            const tools = ALL18.map(n => ({ name: n, description: n, inputSchema: { type: 'object' } }));
            mcpClientManager.applyGoState({
                seq: 1,
                servers: [
                    { name: 'openviking', initialized: true, tools, resources: [], resourceTemplates: [] },
                    { name: 'other-srv', initialized: true, tools, resources: [], resourceTemplates: [] },
                ],
            });
            const all = mcpClientManager.getAllTools();
            const ovNames = all
                .filter(x => x.serverName === 'openviking')
                .map(x => x.tool.name)
                .sort();
            const otherNames = all.filter(x => x.serverName === 'other-srv').map(x => x.tool.name);
            expect(ovNames).toEqual([...EXPECTED9].sort());
            expect(otherNames).toHaveLength(ALL18.length);
            mcpClientManager.useGoServer('', '');

            const src = readFileSync(resolve('electron/mcp-client.ts'), 'utf8');
            expect(src).toMatch(/filterOpenVikingMCPTools\(\s*name,/);
            expect(src).toContain('filterOpenVikingMCPTools(s.name, s.tools ?? [])');
        } finally {
            rmSync(home, { recursive: true, force: true });
        }
    });

    it('Go and TS allowlists match canonical 9 names', () => {
        const goSrc = readFileSync(resolve('server-go/internal/memories/ov_mcp_tools.go'), 'utf8');
        for (const n of EXPECTED9) {
            expect(goSrc).toContain(`"${n}":`);
        }
        expect(EXPECTED9).toHaveLength(9);
    });
});
