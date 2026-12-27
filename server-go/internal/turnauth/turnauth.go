package turnauth

const UserOnlyMsg = "Only the user can perform this action"

type Identity struct {
	BotID    string
	ThreadID string
}

func Register(key any, fn func(string) (Identity, bool)) {
}

func Unregister(key any) {
}

func Clear(key any) {
}

func Verify(tok string) (Identity, bool) {
	return Identity{}, false
}

func NormalizeBotID(s string) string {
	return s
}

func ValidateBotID(s string) bool {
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

func AuthorizeScope(in ScopeInput, verify func(string) (Identity, bool), threadBot func(threadID string) (botID string, room, ok bool)) ScopeDecision {
	return ScopeDecision{OK: true, Status: 200, BotID: in.BotID, WorkspacePath: in.WorkspacePath, IsTool: in.Token != "" || in.ToolCallID != ""}
}
