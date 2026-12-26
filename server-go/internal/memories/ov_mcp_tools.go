package memories

import "github.com/yetone/alma/server-go/internal/mcpclient"

// OpenViking v0.5.10 exposes session_history with only search/read/overview actions.
var ovReadOnlyToolAllowlist = map[string]bool{
	"read":            true,
	"find":            true,
	"search":          true,
	"grep":            true,
	"list":            true,
	"tree":            true,
	"glob":            true,
	"download":        true,
	"session_history": true,
}

func OpenVikingReadOnlyToolFilter(allTools []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, name := range allTools {
		if !ovReadOnlyToolAllowlist[name] || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func OpenVikingReadOnlyToolKeys(serverName string, allTools []string) []string {
	filtered := OpenVikingReadOnlyToolFilter(allTools)
	keys := make([]string, 0, len(filtered))
	for _, t := range filtered {
		keys = append(keys, mcpclient.ToolID(serverName, t))
	}
	return keys
}
