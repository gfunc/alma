export interface WecomTranscribeDeps {
    cloud: (audioPath: string) => Promise<string | null>;
    local: (audioPath: string, model: string, language: string) => Promise<string | null>;
    whisper: () => { model: string; language: string };
}

/** Cloud STT first, then downloaded local whisper. Empty string when nothing heard. */
export async function runWecomTranscribe(audioPath: string, deps: WecomTranscribeDeps): Promise<string> {
    const p = (audioPath || '').trim();
    if (!p) return '';
    try {
        const c = (await deps.cloud(p))?.trim() ?? '';
        if (c) return c;
    } catch {
        // Cloud failure falls through to local whisper, same as Feishu voice.
    }
    const w = deps.whisper();
    const t = await deps.local(p, w.model || 'base', w.language || 'auto');
    return (t ?? '').trim();
}
