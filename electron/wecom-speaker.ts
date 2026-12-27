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
    all?(...params: unknown[]): unknown[];
}

export interface SqlPreparer {
    prepare(sql: string): SqlRowGetter;
}

export class WecomSpeakerLookupError extends Error {
    constructor() {
        super('wecom speaker metadata lookup failed');
        this.name = 'WecomSpeakerLookupError';
    }
}

type Row = Record<string, unknown>;
type SpeakerLookupResult = { kind: 'found'; ext: string } | { kind: 'absent' } | { kind: 'error'; reason: 'missing-anchor' | 'lookup' };

interface SpeakerRowInfo {
    rowid: number;
    id: string;
    innerId: string;
    parentId: string;
    role: string;
    ext: string;
}

const SELECT_COLS = 'rowid AS rowid, id, parent_id, message, metadata';
const PK_SQL = `SELECT ${SELECT_COLS} FROM chat_messages WHERE thread_id = ? AND id = ? LIMIT 1`;
const WINDOW_SQL = `SELECT ${SELECT_COLS} FROM chat_messages WHERE thread_id = ? ORDER BY rowid DESC LIMIT 300`;
const PRECEDING_SQL = `SELECT ${SELECT_COLS} FROM chat_messages WHERE thread_id = ? AND rowid < ? ORDER BY rowid DESC LIMIT 200`;

function queryAll(db: SqlPreparer, sql: string, params: unknown[]): Row[] {
    const stmt = db.prepare(sql);
    if (typeof stmt.all === 'function') {
        const rows = stmt.all(...params);
        return Array.isArray(rows) ? (rows as Row[]) : [];
    }
    const one = stmt.get(...params);
    return one && typeof one === 'object' ? [one as Row] : [];
}

function cleanExtOnce(raw: unknown): string {
    if (typeof raw !== 'string') return '';
    let s = raw.trim();
    if (s.startsWith('wecom:')) s = s.slice('wecom:'.length).trim();
    return s;
}

function innerMessageMetaExt(parsed: Record<string, unknown>): string {
    const m = parsed.metadata;
    if (m && typeof m === 'object' && !Array.isArray(m)) {
        return cleanExtOnce((m as Record<string, unknown>).externalUserId);
    }
    return '';
}

function parseSpeakerRowStrict(r: Row): SpeakerRowInfo {
    const msgRaw = typeof r.message === 'string' ? r.message.trim() : '';
    let msgObj: Record<string, unknown> = {};
    if (msgRaw) {
        const parsed: unknown = JSON.parse(msgRaw);
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) msgObj = parsed as Record<string, unknown>;
    }
    const metaRaw = typeof r.metadata === 'string' ? r.metadata.trim() : '';
    let metaExt = '';
    if (metaRaw && metaRaw !== 'null') {
        const mp: unknown = JSON.parse(metaRaw);
        if (mp && typeof mp === 'object' && !Array.isArray(mp)) {
            metaExt = cleanExtOnce((mp as Record<string, unknown>).externalUserId);
        }
    }
    const innerId = typeof msgObj.id === 'string' ? msgObj.id : '';
    const role = typeof msgObj.role === 'string' ? msgObj.role : '';
    return {
        rowid: Number(r.rowid),
        id: typeof r.id === 'string' ? r.id : '',
        innerId,
        parentId: typeof r.parent_id === 'string' ? r.parent_id : '',
        role,
        ext: metaExt || innerMessageMetaExt(msgObj),
    };
}

function safeMsgShape(raw: unknown): { id: string; role: string } | null {
    if (typeof raw !== 'string' || !raw.trim()) return null;
    try {
        const p: unknown = JSON.parse(raw);
        if (p && typeof p === 'object' && !Array.isArray(p)) {
            const o = p as Record<string, unknown>;
            return {
                id: typeof o.id === 'string' ? o.id : '',
                role: typeof o.role === 'string' ? o.role : '',
            };
        }
        return null;
    } catch {
        return null;
    }
}

function findAnchorRow(db: SqlPreparer, threadId: string, anchor: string): SpeakerRowInfo | null {
    const byPk = db.prepare(PK_SQL).get(threadId, anchor) as Row | undefined;
    if (byPk && typeof byPk === 'object') return parseSpeakerRowStrict(byPk);
    const candidates = queryAll(db, WINDOW_SQL, [threadId]);
    for (const r of candidates) {
        const shape = safeMsgShape(r.message);
        const pk = typeof r.id === 'string' ? r.id : '';
        if (shape && (pk === anchor || shape.id === anchor)) {
            return parseSpeakerRowStrict(r);
        }
    }
    return null;
}

function firstUserRowInfo(rows: Row[]): SpeakerRowInfo | null {
    for (const r of rows) {
        const shape = safeMsgShape(r.message);
        if (shape && shape.role === 'user') {
            return parseSpeakerRowStrict(r);
        }
    }
    return null;
}

function resultFromExt(ext: string): SpeakerLookupResult {
    return ext ? { kind: 'found', ext } : { kind: 'absent' };
}

function resolveWecomSpeaker(db: SqlPreparer, threadId: string, anchorMsgId: string): SpeakerLookupResult {
    if (!threadId) return { kind: 'absent' };
    try {
        const anchor = (anchorMsgId || '').trim();
        if (anchor) {
            const found = findAnchorRow(db, threadId, anchor);
            if (!found) return { kind: 'error', reason: 'missing-anchor' };
            if (found.role === 'user') return resultFromExt(found.ext);
            if (found.parentId) {
                const parentRow = findAnchorRow(db, threadId, found.parentId);
                if (parentRow && parentRow.role === 'user' && parentRow.ext) return { kind: 'found', ext: parentRow.ext };
            }
            const ur = firstUserRowInfo(queryAll(db, PRECEDING_SQL, [threadId, found.rowid]));
            return ur ? resultFromExt(ur.ext) : { kind: 'absent' };
        }
        const ur = firstUserRowInfo(queryAll(db, WINDOW_SQL, [threadId]));
        return ur ? resultFromExt(ur.ext) : { kind: 'absent' };
    } catch {
        return { kind: 'error', reason: 'lookup' };
    }
}

export function lookupTurnExternalUserIdSql(db: SqlPreparer, threadId: string, anchorMsgId: string): string | undefined {
    const res = resolveWecomSpeaker(db, threadId, anchorMsgId);
    if (res.kind === 'found') return res.ext;
    if (res.kind === 'absent') return undefined;
    if (res.reason === 'missing-anchor') {
        const fallback = resolveWecomSpeaker(db, threadId, '');
        if (fallback.kind === 'found') return fallback.ext;
    }
    return undefined;
}

export function wecomTurnMemoryUserId(
    db: SqlPreparer | null | undefined,
    threadId: string,
    fallbackUserId: string | undefined,
    anchorMsgId: string
): string | undefined {
    if (db) {
        const res = resolveWecomSpeaker(db, threadId, anchorMsgId);
        if (res.kind === 'found') return `wecom:${res.ext}`;
        if (res.kind === 'error') throw new WecomSpeakerLookupError();
    }
    return wecomMemoryUserId('wecom', fallbackUserId, undefined);
}
