import fs from 'node:fs';
import type { NextFunction, Request, Response } from 'express';

export const TERMINAL_SANDBOX_ERROR = 'terminal endpoints are unavailable inside the sandbox';
export const LOCAL_API_SANDBOX_ERROR = 'endpoint is unavailable inside the sandbox';

export interface PeerSocketInfo {
    remoteAddress?: string | undefined;
    remotePort?: number | undefined;
    localAddress?: string | undefined;
    localPort?: number | undefined;
}

const PEER_CACHE_TTL_MS = 1500;

interface PeerCacheEntry {
    allowed: boolean;
    expires: number;
}

const peerCache = new Map<string, PeerCacheEntry>();
let cachedSelfNsIno: bigint | null | undefined;

function selfPidNsInode(): bigint | null {
    if (cachedSelfNsIno !== undefined) return cachedSelfNsIno;
    try {
        cachedSelfNsIno = fs.statSync('/proc/self/ns/pid', { bigint: true }).ino;
    } catch {
        cachedSelfNsIno = null;
    }
    return cachedSelfNsIno;
}

function bytesToHex(b: number[]): string {
    let s = '';
    for (const x of b) s += x.toString(16).padStart(2, '0');
    return s;
}

function ipv4ToBytes(ip: string): number[] | null {
    const parts = ip.split('.');
    if (parts.length !== 4) return null;
    const out: number[] = [];
    for (const p of parts) {
        if (!/^\d{1,3}$/.test(p)) return null;
        const n = Number(p);
        if (n > 255) return null;
        out.push(n);
    }
    return out;
}

function ipv6ToBytes(ip: string): number[] | null {
    const lower = ip.toLowerCase();
    const mappedMatch = /^::ffff:(\d+\.\d+\.\d+\.\d+)$/.exec(lower);
    if (mappedMatch) {
        const v4 = ipv4ToBytes(mappedMatch[1]);
        return v4 ? new Array<number>(10).fill(0).concat([0xff, 0xff], v4) : null;
    }
    if (lower === '::1') return new Array<number>(15).fill(0).concat([1]);
    if (lower === '::') return new Array<number>(16).fill(0);
    const halves = lower.split('::');
    if (halves.length > 2) return null;
    const expandPart = (part: string): number[] | null => {
        if (!part) return [];
        const segs = part.split(':');
        const bytes: number[] = [];
        for (let i = 0; i < segs.length; i++) {
            const seg = segs[i];
            if (seg.includes('.')) {
                const v4 = ipv4ToBytes(seg);
                if (!v4 || i !== segs.length - 1) return null;
                bytes.push(...v4);
                continue;
            }
            if (!/^[0-9a-f]{1,4}$/.test(seg)) return null;
            const v = parseInt(seg, 16);
            bytes.push((v >> 8) & 0xff, v & 0xff);
        }
        return bytes;
    };
    const left = expandPart(halves[0]);
    if (!left) return null;
    if (halves.length === 1) return left.length === 16 ? left : null;
    const right = expandPart(halves[1]);
    if (!right) return null;
    const missing = 16 - left.length - right.length;
    if (missing < 0) return null;
    return left.concat(new Array<number>(missing).fill(0), right);
}

function normalizeAddrKey(ip: string | undefined): string | null {
    if (!ip) return null;
    const clean = ip.startsWith('::ffff:') && ipv4ToBytes(ip.slice(7)) ? ip.slice(7) : ip;
    if (clean.includes('.')) {
        const v4 = ipv4ToBytes(clean);
        return v4 ? bytesToHex(v4) : null;
    }
    const v6 = ipv6ToBytes(clean);
    if (!v6) return null;
    const isMapped = v6.slice(0, 12).join(',') === '0,0,0,0,0,0,0,0,0,0,255,255';
    return isMapped ? bytesToHex(v6.slice(12)) : bytesToHex(v6);
}

function isLoopbackKey(key: string): boolean {
    return key === '7f000001' || key === '00000000000000000000000000000001';
}

function parseProcEndpoint(s: string): { key: string; port: number } | null {
    const colon = s.indexOf(':');
    if (colon < 0) return null;
    const ipHex = s.slice(0, colon);
    const portHex = s.slice(colon + 1);
    if (!/^[0-9a-fA-F]+$/.test(portHex)) return null;
    const port = parseInt(portHex, 16);
    if (portHex.length !== 4 || Number.isNaN(port)) return null;
    if (ipHex.length === 8) {
        const b: number[] = [];
        for (let i = 0; i < 8; i += 2) b.push(parseInt(ipHex.slice(i, i + 2), 16));
        return { key: bytesToHex([b[3], b[2], b[1], b[0]]), port };
    }
    if (ipHex.length === 32) {
        const raw: number[] = [];
        for (let word = 0; word < 4; word++) {
            const base = word * 8;
            const chunk = [
                parseInt(ipHex.slice(base, base + 2), 16),
                parseInt(ipHex.slice(base + 2, base + 4), 16),
                parseInt(ipHex.slice(base + 4, base + 6), 16),
                parseInt(ipHex.slice(base + 6, base + 8), 16),
            ];
            raw.push(chunk[3], chunk[2], chunk[1], chunk[0]);
        }
        const mapped = raw.slice(0, 12).join(',') === '0,0,0,0,0,0,0,0,0,0,255,255';
        return { key: mapped ? bytesToHex(raw.slice(12)) : bytesToHex(raw), port };
    }
    return null;
}

function collectClientSocketInodes(path: string, localKey: string, localPort: number, remoteKey: string, remotePort: number, out: Set<string>): void {
    let text: string;
    try {
        text = fs.readFileSync(path, 'utf8');
    } catch {
        return;
    }
    const lines = text.split('\n');
    for (let i = 1; i < lines.length; i++) {
        const line = lines[i];
        if (!line || !line.trim()) continue;
        const fields = line.trim().split(/\s+/);
        if (fields.length < 10 || (fields[3] !== '01' && fields[3] !== '08')) continue;
        if (fields[9] === '0') continue;
        const l = parseProcEndpoint(fields[1]);
        const r = parseProcEndpoint(fields[2]);
        if (!l || !r) continue;
        if (l.port === remotePort && r.port === localPort && l.key === remoteKey && r.key === localKey) {
            out.add(fields[9]);
        }
    }
}

function ownersInSameNamespace(inodes: Set<string>, selfIno: bigint): { owners: number; allSame: boolean } {
    const wanted = new Set<string>();
    for (const ino of inodes) wanted.add(`socket:[${ino}]`);
    let pids: string[] = [];
    try {
        pids = fs.readdirSync('/proc');
    } catch {
        return { owners: 0, allSame: false };
    }
    let owners = 0;
    let allSame = true;
    for (const name of pids) {
        if (!/^\d+$/.test(name)) continue;
        const fdDir = `/proc/${name}/fd`;
        let fds: string[];
        try {
            fds = fs.readdirSync(fdDir);
        } catch {
            continue;
        }
        let owns = false;
        for (const fd of fds) {
            try {
                if (wanted.has(fs.readlinkSync(`${fdDir}/${fd}`))) {
                    owns = true;
                    break;
                }
            } catch {
                continue;
            }
        }
        if (!owns) continue;
        owners++;
        try {
            if (fs.statSync(`/proc/${name}/ns/pid`, { bigint: true }).ino !== selfIno) allSame = false;
        } catch {
            allSame = false;
        }
    }
    return { owners, allSame };
}

function peerNamespaceAllowed(socket: PeerSocketInfo): boolean {
    if (process.platform !== 'linux') return true; // bwrap is Linux-only; no namespace boundary off Linux.
    const remotePort = socket.remotePort;
    const localPort = socket.localPort;
    if (!remotePort || !localPort || remotePort <= 0 || localPort <= 0) return false;
    const remoteKey = normalizeAddrKey(socket.remoteAddress);
    const localKey = normalizeAddrKey(socket.localAddress);
    if (!remoteKey || !localKey) return false;
    const selfIno = selfPidNsInode();
    if (selfIno === null) return false;

    const cacheKey = `${localKey}:${localPort}>${remoteKey}:${remotePort}`;
    const now = Date.now();
    const hit = peerCache.get(cacheKey);
    if (hit && now < hit.expires) return hit.allowed;

    const inodes = new Set<string>();
    collectClientSocketInodes('/proc/net/tcp', localKey, localPort, remoteKey, remotePort, inodes);
    collectClientSocketInodes('/proc/net/tcp6', localKey, localPort, remoteKey, remotePort, inodes);
    if (inodes.size === 0) return !isLoopbackKey(remoteKey);

    const { owners, allSame } = ownersInSameNamespace(inodes, selfIno);
    const allowed = owners > 0 && allSame;
    if (owners > 0) peerCache.set(cacheKey, { allowed, expires: now + PEER_CACHE_TTL_MS });
    return allowed;
}

/** True when the peer is in this server's PID namespace (or a non-local remote peer); false fails closed on local lookup failure. */
export function isTerminalSocketAllowed(socket: PeerSocketInfo): boolean {
    return peerNamespaceAllowed(socket);
}

export function terminalPeerGuard(req: Request, res: Response, next: NextFunction): void {
    if (!isTerminalSocketAllowed(req.socket)) {
        res.status(403).json({ error: TERMINAL_SANDBOX_ERROR });
        return;
    }
    next();
}

/** Method-body guard; sends 403 JSON and returns true when the caller must return immediately. */
export function rejectSandboxTerminalRequest(req: Request, res: Response): boolean {
    if (isTerminalSocketAllowed(req.socket)) return false;
    res.status(403).json({ error: TERMINAL_SANDBOX_ERROR });
    return true;
}

/** Rejects terminal WebSocket upgrades from other PID namespaces; other paths return true. */
export function allowTerminalUpgradeRequest(req: { url?: string | undefined; socket: PeerSocketInfo }): boolean {
    let pathname: string;
    try {
        pathname = new URL(req.url || '/', 'http://localhost').pathname;
    } catch {
        return false;
    }
    if (!pathname.startsWith('/ws/terminal/')) return true;
    return isTerminalSocketAllowed(req.socket);
}

const PROTECTED_LOCAL_API_PREFIXES = ['/api/bun', '/api/settings', '/api/providers'];

export function isProtectedLocalApiPath(method: string, pathname: string): boolean {
    void method;
    if (pathname === '/api/models') return true;
    for (const p of PROTECTED_LOCAL_API_PREFIXES) {
        if (pathname === p || pathname.startsWith(p + '/')) return true;
    }
    return false;
}

export function localApiPeerGuard(req: Request, res: Response, next: NextFunction): void {
    let pathname = '';
    try {
        pathname = new URL(req.originalUrl || req.url || '/', 'http://localhost').pathname;
    } catch {
        res.status(403).json({ error: LOCAL_API_SANDBOX_ERROR });
        return;
    }
    if (!isProtectedLocalApiPath(req.method || 'GET', pathname)) {
        next();
        return;
    }
    if (!isTerminalSocketAllowed(req.socket)) {
        res.status(403).json({ error: LOCAL_API_SANDBOX_ERROR });
        return;
    }
    next();
}

export function allowLocalAPIUpgradeRequest(req: { url?: string | undefined; socket: PeerSocketInfo }): boolean {
    let pathname: string;
    try {
        pathname = new URL(req.url || '/', 'http://localhost').pathname;
    } catch {
        return false;
    }
    if (pathname === '/ws/settings' || pathname === '/ws/providers' || pathname.startsWith('/ws/bun/')) {
        return isTerminalSocketAllowed(req.socket);
    }
    return true;
}
