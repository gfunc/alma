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
    fetchImpl?: typeof fetch;
}

export async function forwardOpenVikingPeopleToGo(opts: ForwardOpenVikingPeopleOptions): Promise<{ status: number; body: unknown }> {
    const base = (opts.goBaseUrl || '').trim().replace(/\/+$/, '');
    if (!base || !opts.path.startsWith('/api/people')) {
        return { status: 503, body: { error: OV_PEOPLE_GO_SERVED_MSG } };
    }
    const headers: Record<string, string> = {
        'Content-Type': 'application/json',
        [OV_PEOPLE_FORWARD_HEADER]: '1',
    };
    if (opts.secret) headers['X-Alma-Go-Secret'] = opts.secret;
    const method = (opts.method || 'GET').toUpperCase();
    const init: RequestInit = {
        method,
        headers,
        signal: AbortSignal.timeout(opts.timeoutMs && opts.timeoutMs > 0 ? opts.timeoutMs : 25000),
    };
    if (bodyAllowed(method, opts.body)) {
        init.body = typeof opts.body === 'string' ? opts.body : JSON.stringify(opts.body);
    }
    try {
        const res = await (opts.fetchImpl ?? fetch)(base + opts.path, init);
        const text = await res.text();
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

function bodyAllowed(method: string, body: unknown): boolean {
    return method !== 'GET' && method !== 'HEAD' && body !== undefined;
}
