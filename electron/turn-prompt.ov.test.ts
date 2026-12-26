import { describe, expect, it, vi } from 'vitest';

vi.mock('./database-sqlite', () => ({ databaseService: {} }));
vi.mock('./mood-context', () => ({ loadMoodContext: vi.fn() }));
vi.mock('./persona-context', () => ({ loadPersonaContext: vi.fn(), fileMemoryHeaderFor: () => '' }));
vi.mock('./shellDetector', () => ({ getShellInfo: vi.fn(), isPwsh: vi.fn() }));

import { assembleBasePrompt, type BasePromptFacts } from './turn-prompt';
import { turnChannel } from './turn-channel';

const baseFacts = (): BasePromptFacts => ({
    threadId: 't-ov',
    workspacePath: null,
    clock: {
        year: 2026,
        month: 11,
        date: 27,
        day: 0,
        hours: 10,
        minutes: 0,
        time: '10:00:00',
        timezoneOffset: -480,
    },
    platform: 'linux',
    shell: null,
    sessionScaffold: false,
    remoteHost: null,
    persona: {
        userContext: '',
        ownerName: 'the owner',
        userMdMissing: true,
        soulContext: '',
        securityContext: '\n\nSECURITY RULES:\nkeep secrets',
        fileMemoryContext: '',
        selfiePrompt: '',
        activeTasksPrompt: '',
        travelPrompt: '',
    },
    mood: { parentThreadPrompt: '', emotionPrompt: '', fatiguePrompt: '' },
    crewCatalog: null,
    infographicEnabled: false,
});

describe('OpenViking memory source prompt guidance', () => {
    it('builtin and omitted memorySource stay byte-identical and keep baseline text', () => {
        const b = baseFacts();
        const omitted = assembleBasePrompt(b);
        const explicit = assembleBasePrompt({ ...b, memorySource: 'builtin' });
        expect(explicit.systemPrompt).toBe(omitted.systemPrompt);
        expect(explicit.dynamicContext).toBe(omitted.dynamicContext);
        expect(omitted.systemPrompt).toContain('cat > ~/.config/alma/USER.md');
        expect(omitted.systemPrompt).toContain('GLOBAL CONFIG DIRECTORY');
    });

    it('openviking memorySource omits shell redirection and teaches alma CLI', () => {
        const out = assembleBasePrompt({ ...baseFacts(), memorySource: 'openviking' });
        for (const bad of [
            'cat > ~/.config/alma/MEMORY.md',
            'cat >> ~/.config/alma/',
            'cat ~/.config/alma/people',
            'cat > ~/.config/alma/USER.md',
            'Write to ~/.config/alma/memory/',
        ]) {
            expect(out.systemPrompt + out.dynamicContext).not.toContain(bad);
        }
        for (const want of ['alma user set', 'alma people show', 'alma people append', 'alma memory add', 'alma memory search', 'alma memory file-append']) {
            expect(out.systemPrompt).toContain(want);
        }
    });

    it('openviking channel prompt omits cat people guidance while builtin keeps it', () => {
        const ov = turnChannel('telegram', '/tmp/ov-home-does-not-exist', 'openviking');
        expect(ov.system).not.toContain('cat ~/.config/alma/people');
        expect(ov.system).toContain('alma people');
        const bi = turnChannel('telegram', '/tmp/ov-home-does-not-exist');
        expect(bi.system).toContain('cat ~/.config/alma/people');
        expect(bi.system).toBe(turnChannel('telegram', '/tmp/ov-home-does-not-exist', 'builtin').system);
    });
});
