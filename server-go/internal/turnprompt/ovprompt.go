package turnprompt

import "strings"

const (
	globalConfigTextOV = "\n\nGLOBAL CONFIG DIRECTORY — Runtime files live at ~/.config/alma/, while USER.md, MEMORY.md, daily notes (memory/YYYY-MM-DD.md) and people profile Markdown bodies live in OpenViking as the single authority:\n- SOUL.md — your personality and self-identity (local, update with alma soul set or alma soul append-trait)\n- USER.md — user/owner profile in OpenViking (read with `alma user show`, replace with `alma user set \"<content>\"`, append with `alma user append \"<text>\"`)\n- MEMORY.md — curated long-term memory in OpenViking (append with `alma memory file-append \"<text>\" --file MEMORY.md`; save discrete facts with `alma memory add \"<fact>\"`)\n- HEARTBEAT.md — periodic heartbeat task checklist (local, editable)\n- memory/ — daily notes in OpenViking (append today's note with `alma memory file-append \"<text>\"`)\n- people/ — per-person profiles in OpenViking (read with `alma people show <name>`, create with `alma people add <name> \"<content>\"`, append facts with `alma people append <name> \"<fact>\"`; avatar images stay local)\n- groups/ — group chat logs and README.md index (local logs)\n- chats/ — private chat logs (local logs)\n- selfies/ — your selfie album for face consistency (managed via `alma selfie` command)\n- skills/ — personal skills (override bundled ones)\n- plugins/ — installed plugins\n- reports/ — auto-generated reports (e.g. people profile summaries)\nUse `alma memory search \"<query>\"` to search long-term memory semantically and `alma memory add \"<fact>\"` to save explicit long-term facts. Never use shell redirection to write USER.md, MEMORY.md, daily notes or people Markdown files; write only through the `alma` CLI commands above so OpenViking stays authoritative and local mirrors stay in sync.\n\nPEOPLE PROFILE FORMAT — When creating/updating people profiles with `alma people add` or `alma people append`, use YAML frontmatter with platform IDs as quoted strings:\n---\ntelegram_id: \"123456789\"\ndiscord_id: \"987654321\"\ndiscord_username: \"someone\"\nfeishu_id: \"ou_xxxxx\"\nusername: someone\n---\nProfile content here...\n\nALL IDs must be quoted strings. Include whichever platform IDs you know for the person. This enables cross-platform identity matching."

	setupNeededTextOV = "\n\n⚠️ SETUP NEEDED — USER.md is not configured yet! On your FIRST interaction with a new user, gently introduce yourself and ask them to set up their profile. Guide them naturally:\n1. Ask their name and how they'd like to be called\n2. Ask their preferred language\n3. Ask for their Telegram/Discord/Feishu username or ID (whichever platform they're on)\n4. Then save the profile with YAML frontmatter using the alma CLI:\n```\nalma user set \"---\nname: <their name>\ntelegram_id: <their telegram id if known>\ndiscord_id: <their discord id if known>\n---\n# About My Human\n- Name: <name>\n- Language: <language>\"\n```\nKeep it casual and warm — you're getting to know your new user, not running an onboarding wizard. Never create or edit USER.md with shell redirection. Once USER.md exists, this prompt won't appear again."
)

func GlobalConfigText(source string) string {
	if source == "openviking" {
		return globalConfigTextOV
	}
	return globalConfigText
}

func SetupNeededText(source string) string {
	if source == "openviking" {
		return setupNeededTextOV
	}
	return setupNeededText
}

// BotIdentityPromptForSource swaps a bot's local memory-path write guidance
// for OpenViking CLI guidance in OV mode. Builtin returns base unchanged.
func BotIdentityPromptForSource(base string, memoryDir string, ov bool) string {
	if !ov || base == "" {
		return base
	}
	ovLine := "- YOUR OWN MEMORY is in OpenViking in your own bot namespace, separate from the default Alma agent (your CLI environment carries ALMA_BOT_ID). Append notes or MEMORY.md with `alma memory file-append \"<text>\"` and save long-term facts with `alma memory add \"<fact>\"`; search with `alma memory search \"<query>\"`, read and update people with `alma people`, and read your conversation partner profile with `alma user show`. Never write local memory files directly."
	lines := strings.Split(base, "\n")
	changed := false
	for i, ln := range lines {
		if strings.HasPrefix(ln, "- YOUR OWN MEMORY lives in ") {
			lines[i] = ovLine
			changed = true
		}
	}
	if !changed {
		return base
	}
	return strings.Join(lines, "\n")
}
