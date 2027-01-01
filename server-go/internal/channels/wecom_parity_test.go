package channels

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/routetest"
)

func TestListWeComChannelsRoute(t *testing.T) {
	db := routetest.DB(t, schema)
	reg := router.New("")
	Register(reg, func() *sql.DB { return db })
	for _, q := range []string{
		`INSERT INTO chat_threads VALUES ('tw1', 'WeCom Ops Group'), ('tw2', '')`,
		`INSERT INTO channel_mappings (id, platform, external_chat_id, external_user_id, thread_id, created_at, updated_at) VALUES
		 ('wc1', 'wecom', 'wr-group-1', 'u1', 'tw1', 'x', '2026-01-02'),
		 ('wc2', 'wecom', 'wr-group-2', 'u2', 'tw2', 'x', '2026-01-03'),
		 ('fs1', 'feishu', 'oc-feishu-only', 'u3', 'tw1', 'x', '2026-01-04')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	w, err := routetest.Do(t, reg, "GET", "/api/channels/wecom", "")
	if err != nil {
		t.Fatalf("GET /api/channels/wecom handler error: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/channels/wecom status = %d body = %s, want HTTP 200", w.Code, w.Body.String())
	}
	var got struct {
		Channels []struct {
			ExternalChatID string `json:"externalChatId"`
			Label          string `json:"label"`
			LastActive     string `json:"lastActive"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body %s: %v", w.Body.String(), err)
	}
	if len(got.Channels) != 2 {
		t.Fatalf("channels = %+v, want 2 wecom chats", got.Channels)
	}
	c0, c1 := got.Channels[0], got.Channels[1]
	if c0.ExternalChatID != "wr-group-2" || c0.Label != "wr-group-2" || c0.LastActive != "2026-01-03" {
		t.Errorf("channels[0] = %+v, want wr-group-2 fallback label and lastActive 2026-01-03", c0)
	}
	if c1.ExternalChatID != "wr-group-1" || c1.Label != "WeCom Ops Group" || c1.LastActive != "2026-01-02" {
		t.Errorf("channels[1] = %+v, want wr-group-1 title label WeCom Ops Group and lastActive 2026-01-02", c1)
	}

	bad, err := routetest.Do(t, reg, "GET", "/api/channels/not-a-platform", "")
	if err != nil {
		t.Fatalf("GET /api/channels/not-a-platform handler error: %v", err)
	}
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("unknown platform status = %d, want 400", bad.Code)
	}
}
