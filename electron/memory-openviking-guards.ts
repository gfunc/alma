export const OV_CLEAR_REFUSED_MSG = 'Clearing memories is disabled when memory.source is openviking';
export const OV_GO_SERVED_MSG = 'OpenViking memory source is served by the Go memory backend';
export const OV_REBUILD_REFUSED_MSG = 'Embedding rebuild is not supported when memory.source is openviking';
export const OV_RESTORE_REFUSED_MSG = 'Archive restore is disabled when memory.source is openviking';
export const OV_SLEEP_RUN_REFUSED_MSG = 'sleep cycle is not supported when memory.source is openviking';
export const OV_SLEEP_PREVIEW_REFUSED_MSG = 'sleep preview is not supported when memory.source is openviking';

export type OpenVikingLocalAction =
    | 'list'
    | 'get'
    | 'stats'
    | 'create'
    | 'search'
    | 'update'
    | 'delete'
    | 'clear'
    | 'rebuild'
    | 'restore'
    | 'sleep-run'
    | 'sleep-preview';

export interface OpenVikingLocalRefusal {
    status: number;
    body: Record<string, unknown>;
}

export function openVikingLocalActionRefusal(action: OpenVikingLocalAction, sourceActive: boolean): OpenVikingLocalRefusal | null {
    if (!sourceActive) return null;
    switch (action) {
        case 'list':
        case 'get':
        case 'stats':
        case 'create':
        case 'search':
        case 'update':
        case 'delete':
            return { status: 503, body: { error: OV_GO_SERVED_MSG } };
        case 'clear':
            return { status: 400, body: { error: OV_CLEAR_REFUSED_MSG } };
        case 'rebuild':
            return { status: 400, body: { success: false, error: OV_REBUILD_REFUSED_MSG } };
        case 'restore':
            return { status: 400, body: { error: OV_RESTORE_REFUSED_MSG } };
        case 'sleep-run':
            return { status: 400, body: { success: false, error: OV_SLEEP_RUN_REFUSED_MSG } };
        case 'sleep-preview':
            return { status: 400, body: { success: false, error: OV_SLEEP_PREVIEW_REFUSED_MSG } };
    }
}

export function openVikingGoBridgeBaseUrl(fallbackUrl?: string): string {
    if (fallbackUrl && fallbackUrl.trim()) return fallbackUrl.trim().replace(/\/+$/, '');
    const port = Number(process.env.ALMA_PORT);
    if (Number.isInteger(port) && port > 0) return `http://127.0.0.1:${port}`;
    return '';
}

export interface OpenVikingTurnHandoffOptions {
    goBaseUrl: string;
    threadId: string;
    messageId: string;
    secret?: string;
    timeoutMs?: number;
    fetchImpl?: typeof fetch;
}

export interface OpenVikingTurnHandoffResult {
    ok: boolean;
    memoryExtracted: boolean;
    memoryExtractedAt?: string;
    status?: number;
    error?: string;
}

export async function handoffOpenVikingTurnToGo(opts: OpenVikingTurnHandoffOptions): Promise<OpenVikingTurnHandoffResult> {
    const base = (opts.goBaseUrl || '').trim().replace(/\/+$/, '');
    if (!base || !opts.threadId || !opts.messageId) {
        return { ok: false, memoryExtracted: false, error: 'OpenViking Go handoff endpoint or ids missing' };
    }
    const headers: Record<string, string> = {
        'Content-Type': 'application/json',
        'X-Alma-OV-Handoff': '1',
    };
    if (opts.secret) headers['X-Alma-Go-Secret'] = opts.secret;
    try {
        const res = await (opts.fetchImpl ?? fetch)(base + '/api/memories/ov-afterturn', {
            method: 'POST',
            headers,
            body: JSON.stringify({ threadId: opts.threadId, messageId: opts.messageId }),
            signal: AbortSignal.timeout(opts.timeoutMs && opts.timeoutMs > 0 ? opts.timeoutMs : 25000),
        });
        const data = (await res.json().catch(() => null)) as {
            ok?: unknown;
            memoryExtracted?: unknown;
            memoryExtractedAt?: unknown;
            error?: unknown;
        } | null;
        if (!res.ok) {
            return {
                ok: false,
                memoryExtracted: false,
                status: res.status,
                error: data && typeof data.error === 'string' ? data.error : `HTTP ${res.status}`,
            };
        }
        if (data && data.memoryExtracted === true) {
            return {
                ok: true,
                memoryExtracted: true,
                memoryExtractedAt: typeof data.memoryExtractedAt === 'string' ? data.memoryExtractedAt : new Date().toISOString(),
                status: res.status,
            };
        }
        return { ok: false, memoryExtracted: false, status: res.status, error: 'OpenViking turn append was not confirmed by Go' };
    } catch (err) {
        return { ok: false, memoryExtracted: false, error: err instanceof Error ? err.message : String(err) };
    }
}

export interface OpenVikingNodeTurnOptions extends OpenVikingTurnHandoffOptions {
    writeExtractedMetadata: (patch: { memoryExtracted: boolean; memoryExtractedAt: string }) => void;
}

export async function runNodeOpenVikingTurnMemory(opts: OpenVikingNodeTurnOptions): Promise<boolean> {
    const r = await handoffOpenVikingTurnToGo(opts);
    if (!r.ok || !r.memoryExtracted) {
        console.warn('[Memory] OpenViking Go handoff not confirmed:', r.error);
        return false;
    }
    try {
        opts.writeExtractedMetadata({
            memoryExtracted: true,
            memoryExtractedAt: r.memoryExtractedAt || new Date().toISOString(),
        });
        return true;
    } catch (err) {
        console.error('[Memory] Failed to write OpenViking extracted metadata:', err);
        return false;
    }
}
