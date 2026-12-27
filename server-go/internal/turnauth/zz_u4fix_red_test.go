package turnauth_test

import (
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

func TestU4FixTurnAuthRegistryAndBotsStore(t *testing.T) {
	ts := bots.NewTurnTokenStore()
	tokA := ts.Issue(bots.TurnTokenIdentity{BotID: "botA", ThreadID: "th-A"})
	t.Cleanup(func() {
		turnauth.Unregister(ts)
		ts.Clear()
	})

	id, ok := turnauth.Verify(tokA)
	if !ok || id.BotID != "botA" || id.ThreadID != "th-A" {
		t.Fatalf("turnauth.Verify did not resolve token issued by bots.NewTurnTokenStore: ok=%v id=%+v", ok, id)
	}
	if _, ok := turnauth.Verify("forged-token-000000"); ok {
		t.Fatal("turnauth.Verify accepted a forged unknown token")
	}

	turnauth.Unregister(ts)
	if _, ok := turnauth.Verify(tokA); ok {
		t.Fatal("turnauth.Verify still resolves token after Unregister(store)")
	}

	key := &struct{ n int }{n: 7}
	turnauth.Register(key, func(tok string) (turnauth.Identity, bool) {
		if tok == "custom-ok" {
			return turnauth.Identity{BotID: "customBot", ThreadID: "ct"}, true
		}
		return turnauth.Identity{}, false
	})
	defer turnauth.Clear(key)
	if got, ok := turnauth.Verify("custom-ok"); !ok || got.BotID != "customBot" {
		t.Fatalf("direct Register verifier not consulted by Verify: got=%+v ok=%v", got, ok)
	}
	turnauth.Clear(key)
	if _, ok := turnauth.Verify("custom-ok"); ok {
		t.Fatal("Clear(key) did not remove verifier")
	}
}

func TestU4FixTurnAuthAuthorizeScopeSemantics(t *testing.T) {
	verify := func(tok string) (turnauth.Identity, bool) {
		switch tok {
		case "tok-bot-a":
			return turnauth.Identity{BotID: "botA", ThreadID: "tA"}, true
		case "tok-alma":
			return turnauth.Identity{BotID: "alma", ThreadID: "tAlma"}, true
		}
		return turnauth.Identity{}, false
	}
	threadBot := func(tid string) (string, bool, bool) {
		switch tid {
		case "th-default":
			return "", false, true
		case "th-bot":
			return "botA", false, true
		case "th-room":
			return "", true, true
		}
		return "", false, false
	}

	t.Run("cross-bot botId with token is 403", func(t *testing.T) {
		d := turnauth.AuthorizeScope(turnauth.ScopeInput{Token: "tok-bot-a", ToolCallID: "tc1", BotID: "botB", BotIDSet: true}, verify, threadBot)
		if d.OK || d.Status != 403 {
			t.Fatalf("bot A token requesting bot B botId must be 403, got %+v", d)
		}
	})

	t.Run("forged non-empty token is always 401 never anonymous", func(t *testing.T) {
		for _, toolHdr := range []string{"", "tc-forge"} {
			d := turnauth.AuthorizeScope(turnauth.ScopeInput{Token: "forged-random-tok", ToolCallID: toolHdr, ThreadID: "th-default"}, verify, threadBot)
			if d.OK || d.Status != 401 {
				t.Fatalf("forged token must be 401 (toolHdr=%q), got %+v", toolHdr, d)
			}
		}
	})

	t.Run("tool call omitting botId resolves to caller bot scope", func(t *testing.T) {
		d := turnauth.AuthorizeScope(turnauth.ScopeInput{Token: "tok-bot-a", ToolCallID: "tc1"}, verify, threadBot)
		if !d.OK || d.BotID != "botA" || !d.IsTool || !d.ToolBot {
			t.Fatalf("token bot A omitting botId must resolve to botA scope, got %+v", d)
		}
		dAlma := turnauth.AuthorizeScope(turnauth.ScopeInput{Token: "tok-alma", ToolCallID: "tc1"}, verify, threadBot)
		if !dAlma.OK || dAlma.BotID != "" {
			t.Fatalf("alma bot token normalizes to default scope BotID empty, got %+v", dAlma)
		}
	})

	t.Run("tool call explicit alma botId mismatched to bot A is 403", func(t *testing.T) {
		d := turnauth.AuthorizeScope(turnauth.ScopeInput{Token: "tok-bot-a", BotID: "alma", BotIDSet: true}, verify, threadBot)
		if d.OK || d.Status != 403 {
			t.Fatalf("bot A token with explicit botId=alma must be 403, got %+v", d)
		}
	})

	t.Run("workspacePath from tool call rejected 403", func(t *testing.T) {
		d := turnauth.AuthorizeScope(turnauth.ScopeInput{Token: "tok-bot-a", WorkspacePath: "/tmp/ws", WorkspaceSet: true}, verify, threadBot)
		if d.OK || d.Status != 403 {
			t.Fatalf("workspacePath on tool call must be 403, got %+v", d)
		}
	})

	t.Run("tokenless tool calls only plainChat default non-room thread allowed", func(t *testing.T) {
		badTool := turnauth.AuthorizeScope(turnauth.ScopeInput{ToolCallID: "tc9", ThreadID: "th-bot"}, verify, threadBot)
		if badTool.OK || badTool.Status != 401 {
			t.Fatalf("tokenless tool call on bot thread must be 401, got %+v", badTool)
		}
		roomTool := turnauth.AuthorizeScope(turnauth.ScopeInput{ToolCallID: "tc9", ThreadID: "th-room"}, verify, threadBot)
		if roomTool.OK || roomTool.Status != 401 {
			t.Fatalf("tokenless tool call on room thread must be 401, got %+v", roomTool)
		}
		plainOK := turnauth.AuthorizeScope(turnauth.ScopeInput{ToolCallID: "tc9", ThreadID: "th-default"}, verify, threadBot)
		if !plainOK.OK || plainOK.BotID != "" {
			t.Fatalf("plainChat default non-room thread tokenless tool call should resolve default scope, got %+v", plainOK)
		}
	})

	t.Run("host user without tool markers may select scope", func(t *testing.T) {
		d := turnauth.AuthorizeScope(turnauth.ScopeInput{BotID: "botB", BotIDSet: true, WorkspacePath: "", WorkspaceSet: false}, verify, threadBot)
		if !d.OK || d.BotID != "botB" || d.IsTool {
			t.Fatalf("host user request without token or tool header must select botId, got %+v", d)
		}
	})
}

func TestU4FixValidateBotIDStrict(t *testing.T) {
	for _, good := range []string{"", "alma", "bot_1", "Bot-2", strings.Repeat("a", 64)} {
		if !turnauth.ValidateBotID(good) {
			t.Errorf("ValidateBotID(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"..", "../..", "a/b", `a\b`, "bot.name", "bot name", "bot\n", strings.Repeat("a", 65), " botA"} {
		if turnauth.ValidateBotID(bad) {
			t.Errorf("ValidateBotID(%q) = true, want false", bad)
		}
	}
	if got := turnauth.NormalizeBotID("alma"); got != "" {
		t.Errorf("NormalizeBotID(alma) = %q, want empty default", got)
	}
}
