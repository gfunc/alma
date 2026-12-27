// Package turnauth provides a leaf turn-token verification registry and pure
// caller-scope authorization shared by archive and people HTTP handlers.
package turnauth

import (
	"strings"
	"sync"
)

const UserOnlyMsg = "Only the user can perform this action"

type Identity struct {
	BotID    string
	ThreadID string
}

var (
	regMu     sync.RWMutex
	verifiers = map[any]func(string) (Identity, bool){}
)

// Register binds a comparable key (typically the token store pointer) to a verifier.
func Register(key any, fn func(string) (Identity, bool)) {
	if key == nil || fn == nil {
		return
	}
	regMu.Lock()
	verifiers[key] = fn
	regMu.Unlock()
}

func Unregister(key any) {
	Clear(key)
}

func Clear(key any) {
	if key == nil {
		return
	}
	regMu.Lock()
	delete(verifiers, key)
	regMu.Unlock()
}

func Verify(tok string) (Identity, bool) {
	if tok == "" {
		return Identity{}, false
	}
	regMu.RLock()
	defer regMu.RUnlock()
	for _, fn := range verifiers {
		if id, ok := fn(tok); ok {
			return id, true
		}
	}
	return Identity{}, false
}

func NormalizeBotID(s string) string {
	b := strings.TrimSpace(s)
	if b == "alma" {
		return ""
	}
	return b
}

// ValidateBotID allows empty or "alma" for the default scope and otherwise
// only 1..64 ASCII letters, digits, underscore, or hyphen characters.
func ValidateBotID(s string) bool {
	if s == "" || s == "alma" {
		return true
	}
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

type ScopeInput struct {
	Token         string
	ToolCallID    string
	ThreadID      string
	BotID         string
	BotIDSet      bool
	WorkspacePath string
	WorkspaceSet  bool
}

type ScopeDecision struct {
	OK            bool
	Status        int
	Err           string
	BotID         string
	WorkspacePath string
	IsTool        bool
	ToolBot       bool
}

func denyScope(status int, msg string, isTool, toolBot bool) ScopeDecision {
	return ScopeDecision{OK: false, Status: status, Err: msg, IsTool: isTool, ToolBot: toolBot}
}

// AuthorizeScope derives caller scope from a verified turn token for tool
// calls and from explicit botId/workspacePath only for non-tool host requests.
// Tool calls omitting botId resolve to the token's normalized bot ID ("" for
// default Alma); explicit different botId or workspacePath on tool calls is 403.
func AuthorizeScope(in ScopeInput, verify func(string) (Identity, bool), threadBot func(threadID string) (botID string, room, ok bool)) ScopeDecision {
	vfn := verify
	if vfn == nil {
		vfn = Verify
	}
	if in.Token != "" {
		id, ok := vfn(in.Token)
		if !ok {
			return denyScope(401, "Missing or invalid turn token for bot tool call", true, false)
		}
		callerBot := NormalizeBotID(id.BotID)
		if in.BotIDSet && NormalizeBotID(in.BotID) != callerBot {
			return denyScope(403, "botId is outside turn token scope", true, true)
		}
		if in.WorkspaceSet && strings.TrimSpace(in.WorkspacePath) != "" {
			return denyScope(403, "workspacePath is not allowed for bot tool calls", true, true)
		}
		return ScopeDecision{OK: true, Status: 200, BotID: callerBot, IsTool: true, ToolBot: true}
	}
	if in.ToolCallID != "" {
		plainOK := false
		if threadBot != nil && strings.TrimSpace(in.ThreadID) != "" {
			b, room, ok := threadBot(strings.TrimSpace(in.ThreadID))
			plainOK = ok && !room && NormalizeBotID(b) == ""
		}
		if !plainOK {
			return denyScope(401, "Missing or invalid turn token for bot tool call", true, false)
		}
		if in.BotIDSet && NormalizeBotID(in.BotID) != "" {
			return denyScope(403, "botId is outside turn token scope", true, true)
		}
		if in.WorkspaceSet && strings.TrimSpace(in.WorkspacePath) != "" {
			return denyScope(403, "workspacePath is not allowed for bot tool calls", true, true)
		}
		return ScopeDecision{OK: true, Status: 200, BotID: "", IsTool: true, ToolBot: true}
	}
	ws := ""
	if in.WorkspaceSet {
		ws = in.WorkspacePath
	}
	return ScopeDecision{OK: true, Status: 200, BotID: NormalizeBotID(in.BotID), WorkspacePath: ws, IsTool: false}
}
