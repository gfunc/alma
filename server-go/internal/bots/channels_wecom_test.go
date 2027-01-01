package bots

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// WeCom is one of the apps a bot's chat can be bound from and joined in,
// like the others: the binding lists it, finds the bot a WeCom chat belongs
// to, and the unknown-platform answer names it.
func TestWecomBindsAndJoinsLikeTheOtherPlatforms(t *testing.T) {
	ctx := context.Background()
	db, dir := migratedDB(t)
	reg := NewRegistry(func() *sql.DB { return db }, dir)
	mira, err := reg.CreateBot(ctx, CreateBotInput{Name: "Mira"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := reg.BindChannel(ctx, mira.ID, "WeCom", "A205820", "Boss")
	if err != nil {
		t.Fatalf("bind a WeCom chat: %v", err)
	}
	if len(got.Channels) != 1 || got.Channels[0] != (ChannelBinding{Platform: "wecom", ChatID: "A205820", Name: "Boss"}) {
		t.Fatalf("channels %+v, want the WeCom chat", got.Channels)
	}
	owner, err := reg.BoundBot(ctx, "wecom", "A205820")
	if err != nil || owner == nil || owner.ID != mira.ID {
		t.Fatalf("BoundBot(wecom) = %v, %v; want Mira", owner, err)
	}
	m, err := reg.JoinGroup(ctx, mira.ID, JoinGroupInput{TargetKind: "external_group", Platform: "wecom", TargetID: "wrG1"})
	if err != nil || m == nil || m.Platform != "wecom" {
		t.Fatalf("join a WeCom group = %+v, %v", m, err)
	}
	if _, err := reg.BindChannel(ctx, mira.ID, "slack", "c1", ""); err == nil || !strings.Contains(err.Error(), "telegram, discord, feishu, lark, weixin, wecom") {
		t.Fatalf("unknown platform = %v, want the list naming wecom", err)
	}
	if _, err := reg.JoinGroup(ctx, mira.ID, JoinGroupInput{TargetKind: "external_group", Platform: "slack", TargetID: "c1"}); err == nil {
		t.Fatal("slack joined a bot's groups")
	}
}
