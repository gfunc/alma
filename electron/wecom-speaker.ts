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

export interface SqlRowGetter {
    get(...params: unknown[]): unknown;
}

export interface SqlPreparer {
    prepare(sql: string): SqlRowGetter;
}

const EXT_SELECT = `COALESCE(json_extract(metadata, '$.externalUserId'), json_extract(message, '$.metadata.externalUserId'), '')`;

const ANCHOR_SQL = `SELECT rowid AS rowid, COALESCE(parent_id, '') AS parentId, COALESCE(json_extract(message, '$.role'), '') AS role FROM chat_messages WHERE thread_id = ? AND (id = ? OR json_extract(message, '$.id') = ?) ORDER BY rowid DESC LIMIT 1`;

function extFromQuery(db: SqlPreparer, sql: string, params: unknown[]): string | undefined {
    const row = db.prepare(sql).get(...params) as Record<string, unknown> | undefined;
    if (!row) return undefined;
    const raw = typeof row.ext === 'string' ? row.ext.trim() : '';
    const clean = raw.startsWith('wecom:') ? raw.slice('wecom:'.length).trim() : raw;
    return clean || undefined;
}

export function lookupTurnExternalUserIdSql(db: SqlPreparer, threadId: string, anchorMsgId: string): string | undefined {
    if (!threadId) return undefined;
    let anchor: Record<string, unknown> | undefined;
    if (anchorMsgId) {
        anchor = db.prepare(ANCHOR_SQL).get(threadId, anchorMsgId, anchorMsgId) as Record<string, unknown> | undefined;
    }
    if (anchor) {
        const rowid = Number(anchor.rowid);
        const role = String(anchor.role ?? '');
        if (role === 'user') {
            return extFromQuery(db, `SELECT ${EXT_SELECT} AS ext FROM chat_messages WHERE thread_id = ? AND rowid = ? LIMIT 1`, [threadId, rowid]);
        }
        const parentId = String(anchor.parentId ?? '');
        if (parentId) {
            const fromParent = extFromQuery(
                db,
                `SELECT ${EXT_SELECT} AS ext FROM chat_messages WHERE thread_id = ? AND json_extract(message, '$.role') = 'user' AND (id = ? OR json_extract(message, '$.id') = ?) LIMIT 1`,
                [threadId, parentId, parentId]
            );
            if (fromParent) return fromParent;
        }
        return extFromQuery(
            db,
            `SELECT ${EXT_SELECT} AS ext FROM chat_messages WHERE thread_id = ? AND rowid < ? AND json_extract(message, '$.role') = 'user' ORDER BY rowid DESC LIMIT 1`,
            [threadId, rowid]
        );
    }
    return extFromQuery(
        db,
        `SELECT ${EXT_SELECT} AS ext FROM chat_messages WHERE thread_id = ? AND json_extract(message, '$.role') = 'user' ORDER BY rowid DESC LIMIT 1`,
        [threadId]
    );
}

export function wecomTurnMemoryUserId(
    db: SqlPreparer | null | undefined,
    threadId: string,
    fallbackUserId: string | undefined,
    anchorMsgId: string
): string | undefined {
    if (db) {
        try {
            const ext = lookupTurnExternalUserIdSql(db, threadId, anchorMsgId);
            if (ext) return `wecom:${ext}`;
        } catch {
            // Fall back to channel mapping when row metadata cannot be read.
        }
    }
    return wecomMemoryUserId('wecom', fallbackUserId, undefined);
}
