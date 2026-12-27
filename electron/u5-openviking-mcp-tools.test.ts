import { afterEach, describe, expect, it, vi } from 'vitest';
import { createServer, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import type { MCPServerConfigData } from './database-schema';
import { OPENVIKING_READ_ONLY_TOOLS, filterOpenVikingMCPTools } from './openviking-mcp-tools';

vi.mock('./headless/electron-shim', () => ({
    app: { isPackaged: false, getPath: () => process.env.HOME || '/tmp' },
}));

vi.mock('./database-sqlite', () => ({
    databaseService: {
        getMCPOAuthTokenByServerId: () => null,
        getMCPOAuthToken: () => null,
        saveMCPOAuthToken: vi.fn(),
        upsertMCPOAuthToken: vi.fn(),
        deleteMCPOAuthToken: vi.fn(),
        getSettings: () => null,
        getSqlite: () => null,
    },
}));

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
        vi.unstubAllEnvs();
        vi.restoreAllMocks();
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

    it('real mcp-client discovery over local MCP HTTP server filters openviking to 9 tools only', async () => {
        const sockets = new Set<import('node:net').Socket>();
        const srv: Server = createServer((req, res) => {
            if (req.method === 'GET') {
                res.writeHead(405);
                res.end();
                return;
            }
            if (req.method === 'DELETE') {
                res.writeHead(200);
                res.end('{}');
                return;
            }
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(Buffer.from(c)));
            req.on('end', () => {
                let msg: Record<string, unknown> = {};
                try {
                    msg = JSON.parse(Buffer.concat(chunks).toString('utf-8')) as Record<string, unknown>;
                } catch {
                    res.writeHead(400);
                    res.end();
                    return;
                }
                const method = msg.method as string | undefined;
                if (msg.id === undefined || method?.startsWith('notifications/')) {
                    res.writeHead(202);
                    res.end();
                    return;
                }
                let result: Record<string, unknown> = {};
                if (method === 'initialize') {
                    const params = (msg.params ?? {}) as Record<string, unknown>;
                    result = {
                        protocolVersion: params.protocolVersion || '2024-11-05',
                        capabilities: { tools: { listChanged: true } },
                        serverInfo: { name: 'fake-ov-mcp', version: '1.0.0' },
                    };
                } else if (method === 'tools/list') {
                    result = {
                        tools: ALL18.map(n => ({ name: n, description: `tool ${n}`, inputSchema: { type: 'object', properties: {} } })),
                    };
                }
                const body = `event: message\ndata: ${JSON.stringify({ jsonrpc: '2.0', id: msg.id, result })}\n\n`;
                res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache' });
                res.end(body);
            });
        });
        srv.on('connection', s => {
            sockets.add(s);
            s.on('close', () => sockets.delete(s));
        });
        await new Promise<void>(r => srv.listen(0, '127.0.0.1', r));
        const url = `http://127.0.0.1:${(srv.address() as AddressInfo).port}/mcp`;

        const { mcpClientManager } = await import('./mcp-client');
        mcpClientManager.useGoServer('', '');
        const ovCfg: MCPServerConfigData = { url };
        try {
            await mcpClientManager['startServer']('openviking', ovCfg);
            await mcpClientManager['startServer']('other-srv', ovCfg);
            const ovNames = mcpClientManager
                .getServerTools('openviking')
                .map(t => t.name)
                .sort();
            expect(ovNames).toEqual([...EXPECTED9].sort());
            for (const banned of EXCLUDED) {
                expect(ovNames).not.toContain(banned);
            }
            const otherTools = mcpClientManager.getServerTools('other-srv');
            expect(otherTools.map(t => t.name).sort()).toEqual([...ALL18].sort());
        } finally {
            await mcpClientManager['stopServer']('openviking');
            await mcpClientManager['stopServer']('other-srv');
            for (const s of sockets) s.destroy();
            await new Promise<void>(r => srv.close(() => r()));
        }
    });

    it('mcp-client.ts filters instance.tools when state comes from Go', async () => {
        const { mcpClientManager } = await import('./mcp-client');
        mcpClientManager.useGoServer('http://127.0.0.1:9', 's');
        const tools = ALL18.map(n => ({ name: n, description: n, inputSchema: { type: 'object' } }));
        try {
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
        } finally {
            mcpClientManager.useGoServer('', '');
        }
    });

    it('filters to the canonical nine read-only tools in canonical order', () => {
        const input = [...EXPECTED9].reverse().map(n => ({ name: n }));
        const got = filterOpenVikingMCPTools('openviking', [...input, { name: 'remember' }]).sort((a, b) => a.name.localeCompare(b.name));
        const canonicalOrder = filterOpenVikingMCPTools(
            'openviking',
            EXPECTED9.map(n => ({ name: n }))
        );
        expect(canonicalOrder.map(t => t.name)).toEqual(['download', 'find', 'glob', 'grep', 'list', 'read', 'search', 'session_history', 'tree']);
        expect(got.map(t => t.name)).toEqual(EXPECTED9);
    });
});
