export interface WecomTranscribeDeps {
    cloud: (audioPath: string) => Promise<string | null>;
    local: (audioPath: string, model: string, language: string) => Promise<string | null>;
    whisper: () => { model: string; language: string };
    skipCloud?: boolean;
    signal?: AbortSignal;
}

/** Cloud STT first, then downloaded local whisper. Empty string when nothing heard. */
export async function runWecomTranscribe(audioPath: string, deps: WecomTranscribeDeps): Promise<string> {
    const p = (audioPath || '').trim();
    if (!p) return '';
    if (deps.signal?.aborted) throw new Error('wecom transcribe aborted');
    if (deps.skipCloud !== true) {
        const c = (await deps.cloud(p).catch(() => null))?.trim() ?? '';
        if (c) return c;
    }
    if (deps.signal?.aborted) throw new Error('wecom transcribe aborted');
    const w = deps.whisper();
    const t = await deps.local(p, w.model || 'base', w.language || 'auto');
    return (t ?? '').trim();
}
