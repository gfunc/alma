/**
 * WeCom speaker memory namespace for this turn's own user row. Prefers raw
 * externalUserId persisted in chat_messages.metadata over the shared group
 * mapping row (which a later speaker may already have overwritten).
 */
export function wecomMemoryUserId(platform: string | undefined, fallbackUserId: string | undefined, metadata: unknown): string | undefined {
    if (platform !== 'wecom') return fallbackUserId;
    let ext = '';
    if (metadata && typeof metadata === 'object' && !Array.isArray(metadata)) {
        const raw = (metadata as Record<string, unknown>).externalUserId;
        if (typeof raw === 'string') ext = raw.trim();
    }
    if (ext.startsWith('wecom:')) ext = ext.slice('wecom:'.length).trim();
    if (ext) return `wecom:${ext}`;
    if (fallbackUserId && fallbackUserId.startsWith('wecom:')) {
        let rest = fallbackUserId;
        while (rest.startsWith('wecom:')) rest = rest.slice('wecom:'.length);
        return rest ? `wecom:${rest}` : fallbackUserId;
    }
    return fallbackUserId;
}
