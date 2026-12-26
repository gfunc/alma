package turnprompt

import "strings"

var (
	telegramBaseOV = strings.Replace(
		telegramBase,
		"Find user IDs in people profiles (cat ~/.config/alma/people/*.md | grep telegram_id).",
		"Find people and user IDs with `alma people list` and `alma people show <name>`.",
		1,
	)
	telegramGroupOnlyOV = strings.Replace(
		telegramGroupOnly,
		"Find your owner's user ID from ~/.config/alma/USER.md (telegram_id or discord_id).",
		"Find your owner's user ID with `alma user show` (telegram_id or discord_id).",
		1,
	)
)

func ChannelFor(source, memorySource string) (ChannelParts, error) {
	if memorySource == "openviking" {
		switch source {
		case "telegram":
			return ChannelParts{System: telegramBaseOV + telegramPrivate, Dynamic: telegramGroupList}, nil
		case "telegram-group":
			return ChannelParts{System: telegramBaseOV + telegramGroupOnlyOV, Dynamic: telegramGroupList}, nil
		}
	}
	return Channel(source)
}
