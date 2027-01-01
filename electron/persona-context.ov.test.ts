import { describe, expect, it } from 'vitest';
import { fileMemoryHeaderFor } from './persona-context-ov-text';

describe('persona-context file memory header for memory sources', () => {
    it('builtin and default headers keep exact baseline text', () => {
        const bi = fileMemoryHeaderFor('2026-12-27');
        expect(bi).toContain('Write to ~/.config/alma/memory/2026-12-27.md');
        expect(fileMemoryHeaderFor('2026-12-27', 'builtin')).toBe(bi);
    });

    it('openviking headers teach alma CLI instead of local file writes', () => {
        for (const botDir of [undefined, '/tmp/home/.config/alma/bots/b1']) {
            const h = fileMemoryHeaderFor('2026-12-27', 'openviking', botDir);
            expect(h).not.toContain('Write to ');
            expect(h).not.toContain('cat >');
            expect(h).toContain('alma memory file-append');
            expect(h).toContain('alma memory add');
        }
    });
});
