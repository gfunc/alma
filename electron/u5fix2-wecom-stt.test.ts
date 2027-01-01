import { beforeEach, describe, expect, it, vi } from 'vitest';
import { EventEmitter } from 'node:events';
import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';
import { registerB95GoBridge } from './go-b95-bridge';

const mocks = vi.hoisted(() => {
    let realLocal: ((audioPath: string, modelId: string, language: string, signal?: AbortSignal) => Promise<string | null>) | null = null;
    return {
        localTranscribe: vi.fn(),
        cloudTranscribe: vi.fn(),
        whisperTranscribe: vi.fn(),
        isModelDownloaded: vi.fn(),
        whisperInit: vi.fn(),
        execFileImpl: vi.fn(),
        getSettings: vi.fn(),
        setRealLocal(fn: (audioPath: string, modelId: string, language: string, signal?: AbortSignal) => Promise<string | null>) {
            realLocal = fn;
        },
        getRealLocal() {
            return realLocal;
        },
    };
});

vi.mock('./channels/feishu-bot', async importOriginal => {
    const actual = (await importOriginal()) as Record<string, unknown>;
    mocks.setRealLocal(
        actual.transcribeFeishuAudioLocal as (audioPath: string, modelId: string, language: string, signal?: AbortSignal) => Promise<string | null>
    );
    return {
        ...actual,
        transcribeFeishuAudioCloud: mocks.cloudTranscribe,
        transcribeFeishuAudioLocal: mocks.localTranscribe,
    };
});

vi.mock('./database-sqlite', () => ({
    databaseService: { getSettings: mocks.getSettings },
}));

vi.mock('./whisper-service', () => ({
    whisperService: {
        isModelDownloaded: mocks.isModelDownloaded,
        initialize: mocks.whisperInit,
        transcribe: mocks.whisperTranscribe,
    },
}));

vi.mock('child_process', async importOriginal => {
    const actual = (await importOriginal()) as Record<string, unknown>;
    return {
        ...actual,
        execFile: (...args: unknown[]) => mocks.execFileImpl(...args),
    };
});

type BridgeHandler = (req: unknown, res: unknown) => Promise<unknown>;

class FakeRes extends EventEmitter {
    writableEnded = false;
    statusCode = 200;
    payload: unknown = undefined;

    status(code: number): this {
        this.statusCode = code;
        return this;
    }

    json(body: unknown): this {
        this.payload = body;
        this.writableEnded = true;
        return this;
    }

    end(): this {
        this.writableEnded = true;
        return this;
    }
}

function makeBridgeHandler(): BridgeHandler {
    let handler: BridgeHandler | null = null;
    const fakeApp = {
        post(p: string, h: BridgeHandler) {
            if (p === '/__alma_go/feishu') handler = h;
        },
    };
    const deps = {
        resourcesPath: () => '',
        cwd: () => '/tmp',
        restartFeishu: () => {},
        stopFeishu: async () => {},
    };
    registerB95GoBridge(fakeApp as never, () => true, deps as unknown as Parameters<typeof registerB95GoBridge>[2]);
    if (!handler) throw new Error('feishu bridge handler not registered');
    return handler;
}

describe('U5 loop-2 voice transcription readiness and pre-whisper abort', () => {
    beforeEach(() => {
        mocks.localTranscribe.mockReset();
        mocks.cloudTranscribe.mockReset();
        mocks.whisperTranscribe.mockReset();
        mocks.isModelDownloaded.mockReset();
        mocks.whisperInit.mockReset();
        mocks.execFileImpl.mockReset();
        mocks.getSettings.mockReset();
        mocks.getSettings.mockReturnValue(null);
        mocks.cloudTranscribe.mockResolvedValue(null);
        mocks.localTranscribe.mockResolvedValue('LOCAL_TRANSCRIPT_OK');
        mocks.isModelDownloaded.mockReturnValue(true);
        mocks.whisperInit.mockResolvedValue(undefined);
        mocks.whisperTranscribe.mockResolvedValue('WHISPER_SHOULD_NOT_RUN');
    });

    it('go-b95-bridge wecom-transcribe attaches abort listener before imports so early close skips local whisper', async () => {
        const handler = makeBridgeHandler();
        const req = { body: { op: 'wecom-transcribe', path: '/tmp/fake-u5f2.ogg', skipCloud: true } };
        const res = new FakeRes();

        const p = handler(req, res);
        res.emit('close');
        await p;

        expect(mocks.localTranscribe).not.toHaveBeenCalled();
        expect(JSON.stringify(res.payload ?? {}).toLowerCase()).toContain('abort');
    });

    it('go-b95-bridge wecom-transcribe positive control completes when request stays open', async () => {
        const handler = makeBridgeHandler();
        const req = { body: { op: 'wecom-transcribe', path: '/tmp/fake-u5f2.ogg', skipCloud: true } };
        const res = new FakeRes();

        await handler(req, res);

        expect(mocks.localTranscribe).toHaveBeenCalledTimes(1);
        expect(res.statusCode).toBe(200);
        expect(res.payload).toEqual({ text: 'LOCAL_TRANSCRIPT_OK' });
    });

    it('transcribeFeishuAudioLocal honors pre-aborted signal (0 ffmpeg) and abort during ffmpeg (0 whisper)', async () => {
        const realLocal = mocks.getRealLocal();
        expect(realLocal).not.toBeNull();
        if (!realLocal) return;

        const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'u5f2-stt-'));
        const wavOutDir = tmp;
        try {
            mocks.execFileImpl.mockImplementation((...rawArgs: unknown[]) => {
                const cb = rawArgs[rawArgs.length - 1] as (err: Error | null, stdout?: string, stderr?: string) => void;
                const cmdArgs = rawArgs[1] as string[];
                const opts = (rawArgs[2] ?? {}) as { signal?: AbortSignal };
                const wavPath = cmdArgs[cmdArgs.length - 1] ?? path.join(wavOutDir, 'out.wav');

                const writeFakeWav = () => {
                    const buf = Buffer.alloc(64);
                    buf.write('RIFF', 0);
                    buf.write('WAVE', 8);
                    buf.write('data', 36);
                    buf.writeUInt32LE(20, 40);
                    fs.writeFileSync(wavPath, buf);
                };

                if (opts.signal?.aborted) {
                    const err = Object.assign(new Error('ffmpeg aborted'), { name: 'AbortError' });
                    queueMicrotask(() => cb(err));
                    return { kill: () => {} };
                }
                let finished = false;
                const onAbort = () => {
                    if (finished) return;
                    finished = true;
                    const err = Object.assign(new Error('ffmpeg aborted'), { name: 'AbortError' });
                    cb(err);
                };
                opts.signal?.addEventListener('abort', onAbort, { once: true });
                setTimeout(() => {
                    if (finished) return;
                    finished = true;
                    opts.signal?.removeEventListener('abort', onAbort);
                    writeFakeWav();
                    cb(null, '', '');
                }, 80);
                return { kill: () => {} };
            });

            const preAc = new AbortController();
            preAc.abort();
            mocks.execFileImpl.mockClear();
            await realLocal('/tmp/in1.ogg', 'base', 'auto', preAc.signal).catch(() => '');
            expect(mocks.execFileImpl).not.toHaveBeenCalled();
            expect(mocks.whisperTranscribe).not.toHaveBeenCalled();

            mocks.execFileImpl.mockClear();
            const midAc = new AbortController();
            setTimeout(() => midAc.abort(), 20);
            await realLocal('/tmp/in2.ogg', 'base', 'auto', midAc.signal).catch(() => '');
            await new Promise(r => setTimeout(r, 120));
            expect(mocks.whisperTranscribe).not.toHaveBeenCalled();
        } finally {
            fs.rmSync(tmp, { recursive: true, force: true });
        }
    });
});
