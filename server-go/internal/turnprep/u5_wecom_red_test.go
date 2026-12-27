package turnprep

import (
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

func u5UserRow(id, text, extUserID string) *jsonx.Object {
	part := jsonx.NewObject()
	part.Set("type", "text")
	part.Set("text", text)
	m := jsonx.NewObject()
	m.Set("id", id)
	m.Set("role", "user")
	m.Set("parts", []any{part})
	if extUserID != "" {
		meta := jsonx.NewObject()
		meta.Set("externalUserId", extUserID)
		m.Set("metadata", meta)
	}
	return m
}

func u5MemoryUserID(t *testing.T, in AnalysesInputs) string {
	t.Helper()
	out, why := AnalysesSections(in)
	if out == nil {
		t.Fatalf("AnalysesSections returned nil (%s)", why)
	}
	mem, ok := jsonx.AsObject(out.Val("memory"))
	if !ok || mem == nil {
		t.Fatalf("memory section missing in %s", jsonx.MarshalString(out))
	}
	uid, _ := mem.Val("userId").(string)
	return uid
}

func TestU5TurnprepWecomUsesThisTurnUserRowExternalUserID(t *testing.T) {
	// Speaker B (u2) has already overwritten channel_mappings.external_user_id on the group thread.
	in := AnalysesInputs{
		ThreadID: "grp-thread",
		Mapping:  &ChannelMapping{Platform: "wecom", ExternalUserID: "u2"},
		Messages: []*jsonx.Object{u5UserRow("m1", "Alice's question about bees", "u1")},
	}
	if got := u5MemoryUserID(t, in); got != "wecom:u1" {
		t.Errorf("turn A retrieval userId = %q, want wecom:u1 from this turn's user row metadata (overlap with u2 in mapping)", got)
	}

	// Speaker B's own turn row resolves to u2, never wecom:wecom:.
	inB := AnalysesInputs{
		ThreadID: "grp-thread",
		Mapping:  &ChannelMapping{Platform: "wecom", ExternalUserID: "u2"},
		Messages: []*jsonx.Object{u5UserRow("m2", "Bob's question about tea", "u2")},
	}
	if got := u5MemoryUserID(t, inB); got != "wecom:u2" {
		t.Errorf("turn B retrieval userId = %q, want wecom:u2", got)
	}

	// Fallback when row metadata absent: raw external_user_id from mapping, single prefix.
	inFallback := AnalysesInputs{
		ThreadID: "grp-thread",
		Mapping:  &ChannelMapping{Platform: "wecom", ExternalUserID: "u3"},
		Messages: []*jsonx.Object{u5UserRow("m3", "plain message", "")},
	}
	if got := u5MemoryUserID(t, inFallback); got != "wecom:u3" {
		t.Errorf("wecom fallback userId = %q, want wecom:u3", got)
	}

	// Non-wecom behavior unchanged.
	inTg := AnalysesInputs{
		ThreadID: "tg-thread",
		Mapping:  &ChannelMapping{Platform: "telegram", ExternalUserID: "12345"},
		Messages: []*jsonx.Object{u5UserRow("m4", "telegram message", "")},
	}
	if got := u5MemoryUserID(t, inTg); got != "telegram:12345" {
		t.Errorf("telegram retrieval userId = %q, want telegram:12345", got)
	}
}
