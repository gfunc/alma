const FILE_MEMORY_OV_PREFIX =
    '\n\nFILE-BASED MEMORY — Your persistent memory across sessions, stored in OpenViking and mirrored in local snapshots here. Read these to remember context. Append today\'s notes with `alma memory file-append "<text>"`, save explicit long-term facts with `alma memory add "<fact>"`, and search with `alma memory search "<query>"`. Never write these memory files with shell redirection.\n\n';
const BOT_FILE_MEMORY_OV_PREFIX =
    '\n\nFILE-BASED MEMORY — Your own persistent memory across sessions, kept apart from the default Alma agent\'s, stored in OpenViking and mirrored in local snapshots here. Read these to remember context. Append today\'s notes with `alma memory file-append "<text>"` and save facts with `alma memory add "<fact>"` (your CLI environment carries ALMA_BOT_ID). Never write these memory files with shell redirection.\n\n';

export function fileMemoryHeaderFor(today: string, memorySource?: string, botDir?: string): string {
    if (memorySource === 'openviking') {
        return botDir ? BOT_FILE_MEMORY_OV_PREFIX : FILE_MEMORY_OV_PREFIX;
    }
    if (botDir) {
        return (
            "\n\nFILE-BASED MEMORY — Your own persistent memory across sessions, kept apart from the default Alma agent's. Read these to remember context. Write to " +
            botDir +
            '/memory/' +
            today +
            ".md for today's notes, and update " +
            botDir +
            '/MEMORY.md for long-term memories.\n\n'
        );
    }
    return (
        '\n\nFILE-BASED MEMORY — Your persistent memory across sessions. Read these to remember context. Write to ~/.config/alma/memory/' +
        today +
        ".md for today's notes, and update ~/.config/alma/MEMORY.md for long-term memories.\n\n"
    );
}
