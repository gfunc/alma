package server

import (
	"encoding/json"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/wecom"
)

func TestU5WecomSettingsReadSettingsRoundtripMyGoPayload(t *testing.T) {
	// Exact JSON shape MyGo PUTs for settings.wecom section (string arrays).
	payload := map[string]any{
		"wecom": map[string]any{
			"enabled": true, "botId": "mygo-bot-1", "secret": "mygo-secret-1", "defaultModel": "prov:model",
			"allowlistOnly": true, "allowedUserIds": []any{"A205820", "u2"}, "allowedChatIds": []any{"wrGroup9"},
			"ownerId": "A205820", "mentionOnly": true,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonx.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := jsonx.AsObject(v)
	got := wecom.ReadSettings(root)
	if !got.Enabled || got.BotID != "mygo-bot-1" || got.BotSecret != "mygo-secret-1" || got.DefaultModel != "prov:model" {
		t.Errorf("ReadSettings scalars mismatch: %+v", got)
	}
	if !got.AllowlistOnly || !got.MentionOnly || got.OwnerID != "A205820" {
		t.Errorf("ReadSettings guards/owner mismatch: %+v", got)
	}
	if len(got.AllowedUserIDs) != 2 || got.AllowedUserIDs[0] != "A205820" || got.AllowedUserIDs[1] != "u2" {
		t.Errorf("AllowedUserIDs = %v, want [A205820 u2]", got.AllowedUserIDs)
	}
	if len(got.AllowedChatIDs) != 1 || got.AllowedChatIDs[0] != "wrGroup9" {
		t.Errorf("AllowedChatIDs = %v, want [wrGroup9]", got.AllowedChatIDs)
	}

	// Package safety defaults when wecom section absent or lists omitted.
	def := wecom.ReadSettings(jsonx.NewObject())
	if def.Enabled || !def.AllowlistOnly || !def.MentionOnly || len(def.AllowedUserIDs) != 0 {
		t.Errorf("package defaults unsafe: %+v", def)
	}
}
