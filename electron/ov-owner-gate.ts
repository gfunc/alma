import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import { createHash } from 'crypto';
import { openVikingMemorySourceEnabled } from './memory-service';

type SidecarEntry = {
    sha256?: string;
    uri?: string;
    cfgHash?: string;
    rel?: string;
};

function sha256HexBytes(b: Buffer | string): string {
    return createHash('sha256').update(b).digest('hex');
}

export function openVikingCfgHashForNodeSettings(settingsJson: string | null | undefined): string {
    let ov: Record<string, unknown> = {};
    try {
        const root = settingsJson ? (JSON.parse(settingsJson) as Record<string, unknown>) : null;
        const mem = root && typeof root.memory === 'object' && root.memory !== null ? (root.memory as Record<string, unknown>) : {};
        if (mem.openviking && typeof mem.openviking === 'object' && !Array.isArray(mem.openviking)) {
            ov = mem.openviking as Record<string, unknown>;
        }
    } catch {
        ov = {};
    }
    const rawBase = typeof ov.baseUrl === 'string' && ov.baseUrl.trim() ? ov.baseUrl.trim().replace(/\/+$/, '') : 'http://127.0.0.1:1933';
    const account = typeof ov.account === 'string' ? ov.account : '';
    const user = typeof ov.user === 'string' ? ov.user : '';
    const apiKey = typeof ov.apiKey === 'string' ? ov.apiKey : '';
    const payload = `${rawBase}\n${account}\n${user}\n${sha256HexBytes(apiKey)}`;
    return sha256HexBytes(payload);
}

export function nodeBridgeOvMode(settingsJson: string | null | undefined): boolean {
    return openVikingMemorySourceEnabled(settingsJson);
}

export function resolveNodeArchiveDataDir(dataDir?: string | null): string {
    const explicit = (dataDir || '').trim() || (process.env.ALMA_DATA_DIR || '').trim();
    if (explicit) return explicit;
    const xdg = (process.env.XDG_DATA_HOME || '').trim();
    if (xdg) return path.join(xdg, 'alma');
    return path.join(os.homedir(), '.local', 'share', 'alma');
}

export function nodeOwnerMirrorAllowed(opts: { mirrorPath: string; settingsJson: string | null | undefined; dataDir: string }): boolean {
    if (!nodeBridgeOvMode(opts.settingsJson)) return true;
    const { mirrorPath, settingsJson } = opts;
    const dataDir = resolveNodeArchiveDataDir(opts.dataDir);
    if (!mirrorPath || !dataDir) return false;
    try {
        const st = fs.lstatSync(mirrorPath);
        if (st.isSymbolicLink() || !st.isFile()) return false;
        const raw = fs.readFileSync(mirrorPath);
        if (raw.length === 0 || raw.toString('utf-8').trim() === '') return false;

        const sidecarPath = path.join(dataDir, 'ov-cache', 'user_md_sync.json');
        const sidecar = JSON.parse(fs.readFileSync(sidecarPath, 'utf-8')) as { entries?: Record<string, SidecarEntry> } | null;
        const entries = sidecar?.entries || {};
        const key = path.resolve(mirrorPath);
        const entry = entries[key];
        if (!entry || !entry.sha256 || !entry.uri || !entry.cfgHash || !entry.rel) return false;
        if (!entry.uri.includes('/resources/alma/')) return false;

        const normSlash = key.replace(/\\/g, '/');
        const idx = normSlash.lastIndexOf('/.config/alma/');
        if (idx < 0) return false;
        const tail = normSlash.slice(idx + '/.config/alma/'.length);
        let rel = '';
        if (tail === 'USER.md') {
            rel = 'USER.md';
        } else if (tail.startsWith('people/') && tail.split('/').length === 2 && tail.endsWith('.md')) {
            rel = tail;
        } else if (tail.startsWith('bots/') && tail.split('/').length === 3 && !tail.endsWith('/')) {
            const parts = tail.split('/');
            if (parts[1] && parts[1] !== 'alma') rel = parts[2];
        }
        if (!rel || entry.rel !== rel || !entry.uri.endsWith('/' + rel)) return false;
        const rest = entry.uri.slice(entry.uri.lastIndexOf('/resources/alma/') + '/resources/alma/'.length);
        const expectedRest = tail.startsWith('bots/') ? tail : 'default/' + tail;
        if (rest !== expectedRest) return false;

        if (sha256HexBytes(raw) !== entry.sha256) return false;
        return entry.cfgHash === openVikingCfgHashForNodeSettings(settingsJson);
    } catch {
        return false;
    }
}

const inflightProfileCreates = new Set<string>();

export async function forwardNodePersonCreate(opts: {
    name: string;
    content: string;
    botId?: string;
    port?: number;
    fetchImpl?: typeof fetch;
}): Promise<boolean> {
    const port = opts.port ?? Number(process.env.ALMA_PORT);
    if (!Number.isInteger(port) || port <= 0 || port > 65535) return false;
    const name = opts.name.trim();
    if (!name || opts.content.trim() === '') return false;
    const dedupeKey = `${opts.botId || 'default'}|${name}`;
    if (inflightProfileCreates.has(dedupeKey)) return false;
    inflightProfileCreates.add(dedupeKey);
    const doFetch = opts.fetchImpl ?? fetch;
    const qs = opts.botId ? `?botId=${encodeURIComponent(opts.botId)}` : '';
    const url = `http://127.0.0.1:${port}/api/people/${encodeURIComponent(name)}${qs}`;
    try {
        const body: Record<string, string | boolean> = { raw: opts.content, ifAbsent: true };
        if (opts.botId) body.botId = opts.botId;
        const putRes = await doFetch(url, {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(body),
            signal: AbortSignal.timeout(5000),
        });
        await putRes.text().catch(() => '');
        if (putRes.status === 409) return true;
        if (!putRes.ok) {
            console.warn(`[ov-owner-gate] person create forward HTTP ${putRes.status} for ${name}; local .md write skipped`);
            return false;
        }
        return true;
    } catch (err) {
        console.warn(`[ov-owner-gate] person create forward failed for ${name}:`, err instanceof Error ? err.message : String(err));
        return false;
    } finally {
        inflightProfileCreates.delete(dedupeKey);
    }
}

export function lookupNodeBridgePeopleBotId(
    queryAll: ((sql: string, ...params: unknown[]) => unknown) | undefined,
    platform: string,
    chatId: string
): string | undefined {
    if (!queryAll || !chatId) return undefined;
    try {
        const rows = queryAll(
            "SELECT bot_id, mode FROM bot_group_memberships WHERE target_kind = 'external_group' AND platform = ? AND target_id = ? AND enabled = 1 ORDER BY created_at ASC LIMIT 4",
            platform,
            chatId
        );
        if (!Array.isArray(rows)) return undefined;
        for (const r of rows) {
            if (!r || typeof r !== 'object' || Array.isArray(r)) continue;
            const o = r as Record<string, unknown>;
            if (o.mode === 'silent') continue;
            if (typeof o.bot_id === 'string' && o.bot_id.trim() && o.bot_id.trim() !== 'alma') return o.bot_id.trim();
        }
        return undefined;
    } catch {
        return undefined;
    }
}
