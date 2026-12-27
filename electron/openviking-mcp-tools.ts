export const OPENVIKING_SERVER_NAME = 'openviking';

/** The only OpenViking v0.5.10 MCP tools exposed to models (matches Go memories.OpenVikingReadOnlyToolFilter). */
export const OPENVIKING_READ_ONLY_TOOLS: readonly string[] = ['read', 'find', 'search', 'grep', 'list', 'tree', 'glob', 'download', 'session_history'];

const ALLOWED: ReadonlySet<string> = new Set(OPENVIKING_READ_ONLY_TOOLS);

export function isOpenVikingMCPServer(serverName: string): boolean {
    return serverName === OPENVIKING_SERVER_NAME;
}

export function isOpenVikingReadOnlyTool(toolName: string): boolean {
    return ALLOWED.has(toolName);
}

/**
 * Discovery-time allowlist applied only to the OpenViking MCP server. Other
 * MCP servers' tool arrays pass through untouched by reference.
 */
export function filterOpenVikingMCPTools<T extends { name: string }>(serverName: string, tools: T[]): T[] {
    if (!isOpenVikingMCPServer(serverName)) return tools;
    return tools.filter(t => t && ALLOWED.has(t.name));
}
