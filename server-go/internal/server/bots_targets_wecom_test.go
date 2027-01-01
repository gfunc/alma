package server

import (
	"context"
	"testing"
)

func TestBotGroupTargetsIncludesActiveWeCom(t *testing.T) {
	db, dir := openBotsServerTestDB(t)
	s := &Server{db: db, cfg: Config{DataDir: dir}}

	threads := []struct{ id, title string }{
		{"th_wecom", "WeCom · A205820"},
		{"th_wecom_old", "Old WeCom chat"},
		{"th_weixin", "WeChat room"},
		{"th_feishu", "Feishu room"},
		{"th_slack", "Slack room"},
	}
	for _, th := range threads {
		if _, err := db.Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at) VALUES (?, ?, '2027-01-01T00:00:00Z', '2027-01-01T00:00:00Z')`, th.id, th.title); err != nil {
			t.Fatalf("insert chat thread %s: %v", th.id, err)
		}
	}

	mappings := []struct {
		id, platform, chatID, userID, threadID, updatedAt string
		active                                            int
	}{
		{"m_wecom", "wecom", "A205820", "u_wc", "th_wecom", "2027-01-01T00:03:00Z", 1},
		{"m_wecom_off", "wecom", "A999999", "u_wc_old", "th_wecom_old", "2027-01-01T00:04:00Z", 0},
		{"m_weixin", "weixin", "wx_room_1", "u_wx", "th_weixin", "2027-01-01T00:02:00Z", 1},
		{"m_feishu", "feishu", "oc_feishu_1", "u_fs", "th_feishu", "2027-01-01T00:01:00Z", 1},
		{"m_slack", "slack", "C999", "u_sl", "th_slack", "2027-01-01T00:05:00Z", 1},
	}
	for _, m := range mappings {
		if _, err := db.Exec(`INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, is_active, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, '2027-01-01T00:00:00Z', ?)`,
			m.id, m.platform, m.chatID, m.userID, m.threadID, m.active, m.updatedAt); err != nil {
			t.Fatalf("insert channel mapping %s: %v", m.id, err)
		}
	}

	got := s.listBotGroupTargets(context.Background())
	found := map[string]bool{}
	wecomCount := 0
	for _, g := range got {
		key := g.Platform + ":" + g.TargetID
		found[key] = true
		if g.Platform == "wecom" {
			wecomCount++
		}
		if key == "wecom:A205820" {
			if g.TargetKind != "external_group" || g.TargetName != "WeCom · A205820" || g.ThreadID != "th_wecom" {
				t.Errorf("WeCom target = %+v, want external_group with name WeCom · A205820 and thread th_wecom", g)
			}
		}
	}
	if !found["wecom:A205820"] || wecomCount != 1 {
		t.Fatalf("active WeCom mapping A205820 missing or duplicated in group targets (wecom count %d): %+v", wecomCount, got)
	}
	for _, key := range []string{"weixin:wx_room_1", "feishu:oc_feishu_1"} {
		if !found[key] {
			t.Errorf("existing platform target %s missing from group targets: %+v", key, got)
		}
	}
	for _, key := range []string{"wecom:A999999", "slack:C999"} {
		if found[key] {
			t.Errorf("unexpected target %s listed in group targets: %+v", key, got)
		}
	}
}
