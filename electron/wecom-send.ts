export type NodeSendPlatform = 'telegram' | 'discord' | 'feishu' | 'lark' | 'weixin' | 'wecom';

const NODE_PLATFORMS: ReadonlySet<string> = new Set(['telegram', 'discord', 'feishu', 'lark', 'weixin', 'wecom']);

/** Explicit valid body platform wins over channel_mappings lookup; unknown/absent falls back to mapping. */
export function resolveChatSendPlatform(explicit: unknown, mapped: NodeSendPlatform): NodeSendPlatform {
    let e = typeof explicit === 'string' ? explicit.trim().toLowerCase() : '';
    if (e === 'wechat') e = 'weixin';
    return NODE_PLATFORMS.has(e) ? (e as NodeSendPlatform) : mapped;
}

function goLoopbackBase(): string {
    const port = Number(process.env.ALMA_PORT);
    if (Number.isInteger(port) && port > 0 && port <= 65535) return `http://127.0.0.1:${port}`;
    return '';
}

export type WecomSendPayload = { text?: string; filePath?: string; caption?: string };
export type WecomSendResult = { ok: true } | { status: number; error: string };

/**
 * Forward a decided WeCom send to the Go server's wecom group route.
 * chatId stays a raw string in the URL path and is never numerically parsed.
 */
export async function sendWecomToGo(chatId: string, payload: WecomSendPayload, fetchImpl?: typeof fetch): Promise<WecomSendResult> {
    const base = goLoopbackBase();
    if (!base) return { status: 503, error: 'WeCom Go service address unavailable' };
    const fp = typeof payload.filePath === 'string' ? payload.filePath.trim() : '';
    const body: Record<string, string> = fp
        ? { filePath: fp, ...(payload.caption ? { caption: String(payload.caption) } : {}) }
        : { text: String(payload.text ?? '') };
    const url = `${base}/api/wecom/chats/${encodeURIComponent(chatId)}/send`;
    const headers: Record<string, string> = {
        'Content-Type': 'application/json',
        'X-Alma-Go-Secret': process.env.ALMA_GO_BRIDGE_SECRET || '',
    };
    const doFetch = fetchImpl ?? fetch;
    try {
        const res = await doFetch(url, {
            method: 'POST',
            headers,
            body: JSON.stringify(body),
            signal: AbortSignal.timeout(120_000),
        });
        const data = (await res.json().catch(() => ({}))) as Record<string, unknown>;
        if (res.ok && data.ok !== false) return { ok: true };
        const msg = typeof data.error === 'string' && data.error ? data.error : 'WeCom send failed';
        return { status: res.status >= 400 ? res.status : 502, error: msg };
    } catch (err) {
        return { status: 502, error: err instanceof Error ? err.message : String(err) };
    }
}

/** Cron delivery callback used by cronService deliveryFn('wecom'); throws on failure so caller records outcome. */
export async function sendWecomCronText(target: string, text: string): Promise<void> {
    const r = await sendWecomToGo(String(target), { text });
    if ('error' in r) throw new Error(r.error);
}
