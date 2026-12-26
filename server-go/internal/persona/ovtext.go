package persona

const (
	fileMemoryOVText = "\n\nFILE-BASED MEMORY — Your persistent memory across sessions, stored in OpenViking and mirrored in local snapshots here. Read these to remember context. Append today's notes with `alma memory file-append \"<text>\"`, save explicit long-term facts with `alma memory add \"<fact>\"`, and search with `alma memory search \"<query>\"`. Never write these memory files with shell redirection.\n\n${parts}"

	botFileMemoryOVText = "\n\nFILE-BASED MEMORY — Your own persistent memory across sessions, kept apart from the default Alma agent's, stored in OpenViking and mirrored in local snapshots here. Read these to remember context. Append today's notes with `alma memory file-append \"<text>\"` and save facts with `alma memory add \"<fact>\"` (your CLI environment carries ALMA_BOT_ID). Never write these memory files with shell redirection.\n\n${parts}"
)
