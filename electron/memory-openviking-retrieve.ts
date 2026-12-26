import { createHash } from 'node:crypto';
import { isOpenVikingMemorySource } from './memory-service';

export interface OpenVikingRecallNodeOptions {
    message: string;
    threadId: string;
    botId?: string;
    botScoped?: boolean;
    settingsData?: string | null;
    fetchImpl?: typeof fetch;
}

export function buildOpenVikingSessionID(botId: string, threadId: string): string {
    return createHash('sha256')
        .update('alma' + botId + threadId)
        .digest('hex');
}

export function buildOpenVikingContextSearchBody(params: {
    query: string;
    sessionId: string;
    limit: number;
    maxTokens: number;
    peersRootURI: string;
}): Record<string, unknown> {
    return {
        query: params.query,
        mode: 'context',
        context_type: 'memory',
        query_expansion: 'off',
        limit: params.limit,
        max_tokens: params.maxTokens,
        session_id: params.sessionId,
        exclude_uris: [params.peersRootURI],
    };
}

export function formatOpenVikingRecallBlock(lines: string[]): string {
    return (
        '## Relevant Memories\nThe following are relevant memories from your long-term memory:\n\n' +
        lines.join('\n') +
        '\n\nThese are a small relevant slice of memory, not everything stored. For more run `alma memory search "<query>"`; to remember something run `alma memory add "<fact>"`.'
    );
}

function tagValue(tags: string[], key: string): string {
    let val = '';
    for (const t of tags) {
        const idx = t.indexOf('=');
        if (idx >= 0 && t.slice(0, idx) === key) val = t.slice(idx + 1);
    }
    return val;
}

function isExpiredTemporary(tags: string[], nowSec: number): boolean {
    if (tagValue(tags, 'durability') !== 'temporary') return false;
    const exp = tagValue(tags, 'expires_at');
    if (!exp || !/^-?\d+$/.test(exp)) return false;
    return Number(exp) <= nowSec;
}

function isMemoryFileURI(uri: unknown, detail: unknown): uri is string {
    if (typeof uri !== 'string' || !uri.endsWith('.md')) return false;
    if (detail === 'overview') return false;
    return !uri.endsWith('.overview.md') && !uri.endsWith('.abstract.md');
}

function botTagMatches(tags: string[], botId: string, botScoped: boolean): boolean {
    if (!botScoped) return true;
    let b = tagValue(tags, 'bot');
    if (b === 'alma') b = '';
    return b === botId;
}

export async function retrieveOpenVikingForContextNode(
    opts: OpenVikingRecallNodeOptions
): Promise<{ context: string; usedMemories: Array<{ id: string; content: string }> }> {
    const none = { context: '', usedMemories: [] as Array<{ id: string; content: string }> };
    let parsed: { memory?: unknown } | null = null;
    try {
        parsed = opts.settingsData ? (JSON.parse(opts.settingsData) as { memory?: unknown } | null) : null;
    } catch {
        return none;
    }
    if (!isOpenVikingMemorySource(parsed?.memory)) return none;
    const mem = parsed?.memory as Record<string, unknown>;
    const ovRaw = mem.openviking;
    const ov = ovRaw && typeof ovRaw === 'object' && !Array.isArray(ovRaw) ? (ovRaw as Record<string, unknown>) : {};
    const baseUrl = typeof ov.baseUrl === 'string' && ov.baseUrl.trim() ? ov.baseUrl.trim().replace(/\/+$/, '') : '';
    const apiKey = typeof ov.apiKey === 'string' ? ov.apiKey : '';
    if (!baseUrl || !apiKey) return none;

    const timeoutMs = typeof ov.recallTimeoutMs === 'number' && ov.recallTimeoutMs > 0 ? ov.recallTimeoutMs : 3000;
    const maxTokens = typeof ov.recallTokenBudget === 'number' && ov.recallTokenBudget > 0 ? ov.recallTokenBudget : 1600;
    const limit = typeof mem.maxRetrievedMemories === 'number' && mem.maxRetrievedMemories > 0 ? Math.floor(mem.maxRetrievedMemories) : 5;
    const account = typeof ov.account === 'string' ? ov.account : '';
    const userOverride = typeof ov.user === 'string' ? ov.user : '';

    const headers: Record<string, string> = { 'X-API-Key': apiKey, 'Content-Type': 'application/json' };
    if (account) headers['X-OpenViking-Account'] = account;
    if (userOverride) headers['X-OpenViking-User'] = userOverride;

    const fetchImpl = opts.fetchImpl ?? fetch;
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(), timeoutMs);
    try {
        let userID = userOverride;
        if (!userID) {
            const hr = await fetchImpl(baseUrl + '/health', { headers, signal: ac.signal });
            if (!hr.ok) return none;
            const hj = (await hr.json()) as { user_id?: unknown };
            userID = typeof hj.user_id === 'string' ? hj.user_id : '';
        }
        if (!userID) return none;

        const botIdRaw = (opts.botId ?? '').trim();
        const botId = botIdRaw === 'alma' ? '' : botIdRaw;
        const sessionId = buildOpenVikingSessionID(botId, opts.threadId);
        const sr = await fetchImpl(baseUrl + '/api/v1/search/search', {
            method: 'POST',
            headers,
            body: JSON.stringify(
                buildOpenVikingContextSearchBody({
                    query: opts.message,
                    sessionId,
                    limit,
                    maxTokens,
                    peersRootURI: `viking://user/${userID}/peers`,
                })
            ),
            signal: ac.signal,
        });
        if (!sr.ok) return none;
        const sj = (await sr.json()) as {
            result?: { entries?: Array<{ uri?: unknown; text?: unknown; origin?: unknown; detail?: unknown; tags?: unknown }> };
        };
        const entries = Array.isArray(sj.result?.entries) ? sj.result!.entries : [];

        type Kept = { uri: string; text: string; tags: string[] | null };
        const kept: Kept[] = [];
        const needTags: string[] = [];
        for (const e of entries) {
            if (e.origin === 'other_peer' || !isMemoryFileURI(e.uri, e.detail)) continue;
            if (typeof e.text !== 'string' || !e.text.trim()) continue;
            const hasTags = Array.isArray(e.tags);
            const tags = hasTags ? (e.tags as unknown[]).filter((t): t is string => typeof t === 'string') : null;
            const uri = e.uri;
            kept.push({ uri, text: e.text.trim(), tags });
            if (!tags) needTags.push(uri);
        }

        const tagMap = new Map<string, string[]>();
        if (needTags.length > 0) {
            try {
                const tr = await fetchImpl(baseUrl + '/api/v1/search/search', {
                    method: 'POST',
                    headers,
                    body: JSON.stringify({
                        query: '*',
                        mode: 'list',
                        context_type: 'memory',
                        target_uri: needTags,
                        level: [2],
                        limit: needTags.length * 2,
                    }),
                    signal: ac.signal,
                });
                if (tr.ok) {
                    const tj = (await tr.json()) as {
                        result?: {
                            memories?: Array<{ uri?: unknown; tags?: unknown }>;
                            resources?: Array<{ uri?: unknown; tags?: unknown }>;
                            skills?: Array<{ uri?: unknown; tags?: unknown }>;
                        };
                    };
                    for (const group of [tj.result?.memories, tj.result?.resources, tj.result?.skills]) {
                        if (!Array.isArray(group)) continue;
                        for (const row of group) {
                            if (typeof row.uri !== 'string') continue;
                            tagMap.set(row.uri, Array.isArray(row.tags) ? (row.tags as unknown[]).filter((t): t is string => typeof t === 'string') : []);
                        }
                    }
                }
            } catch {
                return none;
            }
        }

        const nowSec = Math.floor(Date.now() / 1000);
        const lines: string[] = [];
        const usedMemories: Array<{ id: string; content: string }> = [];
        for (const k of kept) {
            if (usedMemories.length >= limit) break;
            const tags = k.tags ?? tagMap.get(k.uri);
            if (!tags) continue;
            if (isExpiredTemporary(tags, nowSec) || !botTagMatches(tags, botId, opts.botScoped === true)) continue;
            lines.push(`${lines.length + 1}. ${k.text}`);
            usedMemories.push({ id: 'ov_' + Buffer.from(k.uri, 'utf8').toString('base64url'), content: k.text });
        }
        if (lines.length === 0) return none;
        return { context: formatOpenVikingRecallBlock(lines), usedMemories };
    } catch {
        return none;
    } finally {
        clearTimeout(timer);
    }
}
