export type NodeSendPlatform = 'telegram' | 'discord' | 'feishu' | 'lark' | 'weixin' | 'wecom';

const NODE_PLATFORMS: ReadonlySet<string> = new Set(['telegram', 'discord', 'feishu', 'lark', 'weixin', 'wecom']);

/** Explicit valid body platform wins over channel_mappings lookup; unknown explicit returns "" so callers answer 400. */
export function resolveChatSendPlatform(explicit: unknown, mapped: NodeSendPlatform): NodeSendPlatform | '' {
    let e = typeof explicit === 'string' ? explicit.trim().toLowerCase() : '';
    if (e === 'wechat') e = 'weixin';
    if (!e) return mapped;
    return NODE_PLATFORMS.has(e) ? (e as NodeSendPlatform) : '';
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
export async function sendWecomToGo(chatId: string, payload: WecomSendPayload, fetchImpl?: typeof fetch, bridgeSecret?: string): Promise<WecomSendResult> {
    const base = goLoopbackBase();
    if (!base) return { status: 503, error: 'WeCom Go service address unavailable' };
    const fp = typeof payload.filePath === 'string' ? payload.filePath.trim() : '';
    const body: Record<string, string> = fp
        ? { filePath: fp, ...(payload.caption ? { caption: String(payload.caption) } : {}) }
        : { text: String(payload.text ?? '') };
    const url = `${base}/api/wecom/chats/${encodeURIComponent(chatId)}/send`;
    const secret = bridgeSecret !== undefined ? bridgeSecret : process.env.ALMA_GO_BRIDGE_SECRET || '';
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (secret) headers['X-Alma-Go-Secret'] = secret;
    const doFetch = fetchImpl ?? fetch;
    try {
        const res = await doFetch(url, {
            method: 'POST',
            headers,
            body: JSON.stringify(body),
            signal: AbortSignal.timeout(120_000),
        });
        const data = (await res.json().catch(() => null)) as Record<string, unknown> | null;
        if (res.ok && data !== null && typeof data === 'object' && data.ok === true) return { ok: true };
        const msg = data && typeof data.error === 'string' && data.error ? data.error : 'WeCom send failed';
        return { status: res.status >= 400 ? res.status : 502, error: msg };
    } catch (err) {
        return { status: 502, error: err instanceof Error ? err.message : String(err) };
    }
}

export async function sendWecomForChatRoute(
    explicit: unknown,
    mapped: NodeSendPlatform,
    chatId: string,
    payload: WecomSendPayload,
    bridgeSecret?: string,
    fetchImpl?: typeof fetch
): Promise<WecomSendResult | null> {
    const raw = typeof explicit === 'string' ? explicit.trim().toLowerCase() : '';
    const alias = raw === 'wechat' ? 'weixin' : raw;
    if (alias && !NODE_PLATFORMS.has(alias)) {
        return { status: 400, error: `Unknown platform: ${raw}` };
    }
    const platform = resolveChatSendPlatform(explicit, mapped);
    if (platform !== 'wecom') return null;
    return sendWecomToGo(chatId, payload, fetchImpl, bridgeSecret);
}

/** Cron delivery callback used by cronService deliveryFn('wecom'); throws on failure so caller records outcome. */
export async function sendWecomCronText(target: string, text: string, bridgeSecret?: string): Promise<void> {
    const r = await sendWecomToGo(String(target), { text }, undefined, bridgeSecret);
    if ('error' in r) throw new Error(r.error);
}

export function wecomAudioUnsupported(platform: unknown): boolean {
    return typeof platform === 'string' && platform.trim().toLowerCase() === 'wecom';
}

/** Post-commit reset notification uses the same settings_updated sync channel as PUT. */
export function notifyWecomSettingsResetSync(
    resetOk: boolean,
    readCommitted: () => Record<string, unknown> | null | undefined,
    broadcast: (type: string, data: unknown) => void
): boolean {
    if (!resetOk) return false;
    let committed: Record<string, unknown> = {};
    try {
        committed = readCommitted() ?? {};
    } catch {
        committed = {};
    }
    broadcast('settings_updated', committed);
    return true;
}
