import os from 'os';
import path from 'path';

export const OV_PEOPLE_GO_SERVED_MSG = 'OpenViking people profiles are served by the Go people backend';
export const OV_PEOPLE_FORWARD_HEADER = 'x-alma-ov-people-forward';

export type OpenVikingPeopleGuardMode = 'builtin' | 'forward' | 'refuse';

export function openVikingPeopleNodeGuard(ovActive: boolean, alreadyForwarded: boolean): OpenVikingPeopleGuardMode {
    if (!ovActive) return 'builtin';
    return alreadyForwarded ? 'refuse' : 'forward';
}

export interface ForwardOpenVikingPeopleOptions {
    goBaseUrl: string;
    path: string;
    method: string;
    body?: unknown;
    secret?: string;
    timeoutMs?: number;
    signal?: AbortSignal;
    maxBytes?: number;
    reqHeaders?: Record<string, string | string[] | undefined>;
    fetchImpl?: typeof fetch;
}

function isLoopbackBridgeBase(base: string): boolean {
    try {
        const u = new URL(base);
        if (u.protocol !== 'http:' && u.protocol !== 'https:') return false;
        if (u.username || u.password) return false;
        const h = u.hostname.toLowerCase();
        return h === '127.0.0.1' || h === 'localhost' || h === '[::1]' || h === '::1';
    } catch {
        return false;
    }
}

function pickHeader(headers: Record<string, string | string[] | undefined> | undefined, lowerName: string): string {
    if (!headers) return '';
    for (const [k, v] of Object.entries(headers)) {
        if (k.toLowerCase() !== lowerName) continue;
        if (typeof v === 'string' && v !== '') return v;
        if (Array.isArray(v)) {
            for (const item of v) {
                if (typeof item === 'string' && item !== '') return item;
            }
        }
    }
    return '';
}

function tooLargeBody(): { status: number; body: unknown } {
    return { status: 502, body: { error: 'Upstream response too large' } };
}

export async function forwardOpenVikingPeopleToGo(opts: ForwardOpenVikingPeopleOptions): Promise<{ status: number; body: unknown }> {
    const base = (opts.goBaseUrl || '').trim().replace(/\/+$/, '');
    if (!base || !opts.path.startsWith('/api/people') || !isLoopbackBridgeBase(base)) {
        return { status: 503, body: { error: OV_PEOPLE_GO_SERVED_MSG } };
    }
    const headers: Record<string, string> = {
        'Content-Type': 'application/json',
        [OV_PEOPLE_FORWARD_HEADER]: '1',
    };
    if (opts.secret) headers['X-Alma-Go-Secret'] = opts.secret;
    const botId = pickHeader(opts.reqHeaders, 'x-alma-bot-id');
    const turnToken = pickHeader(opts.reqHeaders, 'x-alma-turn-token');
    const toolCallId = pickHeader(opts.reqHeaders, 'x-alma-tool-call-id');
    const threadId = pickHeader(opts.reqHeaders, 'x-alma-thread-id');
    if (botId) headers['X-Alma-Bot-Id'] = botId;
    if (turnToken) headers['X-Alma-Turn-Token'] = turnToken;
    if (toolCallId) headers['X-Alma-Tool-Call-Id'] = toolCallId;
    if (threadId) headers['X-Alma-Thread-Id'] = threadId;

    const method = (opts.method || 'GET').toUpperCase();
    const init: RequestInit = {
        method,
        headers,
        redirect: 'manual',
        signal: opts.signal ?? AbortSignal.timeout(opts.timeoutMs && opts.timeoutMs > 0 ? opts.timeoutMs : 30000),
    };
    if (bodyAllowed(method, opts.body)) {
        init.body = typeof opts.body === 'string' ? opts.body : JSON.stringify(opts.body);
    }
    const maxBytes = opts.maxBytes && opts.maxBytes > 0 ? Math.floor(opts.maxBytes) : 8 * 1024 * 1024;
    try {
        const res = await (opts.fetchImpl ?? fetch)(base + opts.path, init);
        if ((res.status >= 300 && res.status < 400) || res.type === 'opaqueredirect') {
            await res.body?.cancel().catch(() => undefined);
            return { status: 502, body: { error: 'Upstream redirect refused' } };
        }
        const contentLength = Number(res.headers.get('content-length') || '');
        if (Number.isFinite(contentLength) && contentLength > maxBytes) {
            await res.body?.cancel().catch(() => undefined);
            return tooLargeBody();
        }
        let text: string;
        if (res.body && typeof res.body.getReader === 'function') {
            const reader = res.body.getReader();
            const chunks: Buffer[] = [];
            let total = 0;
            try {
                for (;;) {
                    const { done, value } = await reader.read();
                    if (done) break;
                    if (value && value.byteLength > 0) {
                        total += value.byteLength;
                        if (total > maxBytes) {
                            await reader.cancel().catch(() => undefined);
                            return tooLargeBody();
                        }
                        chunks.push(Buffer.from(value));
                    }
                }
            } finally {
                reader.releaseLock();
            }
            text = Buffer.concat(chunks, total).toString('utf8');
        } else {
            text = await res.text();
            if (Buffer.byteLength(text, 'utf8') > maxBytes) return tooLargeBody();
        }
        let parsed: unknown = text;
        try {
            parsed = text ? JSON.parse(text) : {};
        } catch {
            parsed = { error: text || OV_PEOPLE_GO_SERVED_MSG };
        }
        return { status: res.status, body: parsed };
    } catch (err) {
        return {
            status: 503,
            body: { error: err instanceof Error ? err.message : String(err) },
        };
    }
}

export function nodePeopleDirForRequest(getDefaultDir: () => string, botIdRaw: unknown, home?: string): string {
    if (botIdRaw === undefined || botIdRaw === '' || botIdRaw === 'alma') {
        return getDefaultDir();
    }
    if (typeof botIdRaw !== 'string' || !/^[A-Za-z0-9_-]{1,64}$/.test(botIdRaw) || botIdRaw === '..') {
        const err = new Error('Invalid botId') as Error & { status?: number };
        err.status = 400;
        throw err;
    }
    return path.join(home ?? os.homedir(), '.config', 'alma', 'bots', botIdRaw, 'people');
}

export function isPeopleBadRequestError(err: unknown): boolean {
    return Boolean(err && typeof err === 'object' && (err as { status?: unknown }).status === 400);
}

export function applyPeoplePutBody(existingRaw: string | null, body: unknown, buildFrontmatter: (fm: Record<string, string>) => string): string {
    const b = (body && typeof body === 'object' ? body : {}) as Record<string, unknown>;
    if (typeof b.append === 'string' && b.append !== '') {
        const cur = existingRaw ?? '';
        const sep = cur !== '' && !cur.endsWith('\n') ? '\n' : '';
        return `${cur}${sep}${b.append}\n`;
    }
    if (typeof b.raw === 'string') return b.raw;
    const fm: Record<string, string> = {};
    const rawFm = b.frontmatter;
    if (rawFm && typeof rawFm === 'object' && !Array.isArray(rawFm)) {
        for (const [k, v] of Object.entries(rawFm as Record<string, unknown>)) {
            if (typeof v === 'string') fm[k] = v;
            else if (typeof v === 'number' || typeof v === 'boolean') fm[k] = String(v);
        }
    }
    const content = typeof b.content === 'string' ? b.content : '';
    return buildFrontmatter(fm) + content;
}

function bodyAllowed(method: string, body: unknown): boolean {
    return method !== 'GET' && method !== 'HEAD' && body !== undefined;
}
