package toolapproval

import (
	"database/sql"
	"testing"

	"github.com/yetone/alma/server-go/internal/routetest"
)

func wecomApprovalTestDB(t *testing.T) *sql.DB {
	t.Helper()
	return routetest.DB(t, `
CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL, created_at TEXT, updated_at TEXT);
CREATE TABLE channel_mappings (thread_id TEXT, platform TEXT, external_chat_id TEXT, external_user_id TEXT, is_active INTEGER, attached INTEGER NOT NULL DEFAULT 0);
CREATE TABLE chat_threads (id TEXT PRIMARY KEY, title TEXT, tools TEXT, skill_ids TEXT, metadata TEXT, workspace_id TEXT);
CREATE TABLE workspaces (id TEXT PRIMARY KEY, parent_workspace_id TEXT);
CREATE TABLE tool_approval_grants (policy_key TEXT PRIMARY KEY, thread_id TEXT NOT NULL, granted_at TEXT NOT NULL);
INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"security":{"autoApproveToolRequests":false,"defaultToolMode":"ask"}}');
INSERT INTO chat_threads (id, title, metadata) VALUES ('t_wc', 'WeCom group', '{}'), ('t_fs', 'Feishu group', '{}'), ('t_desktop', 'Desktop chat', '{}');
INSERT INTO channel_mappings (thread_id, platform, external_chat_id, external_user_id, is_active, attached) VALUES
 ('t_wc', 'wecom', 'wr-group-1', 'u1', 1, 0),
 ('t_fs', 'feishu', 'oc-group-1', 'u2', 1, 0);
`)
}

func TestWeComApprovalDecideSkipsLikeFeishu(t *testing.T) {
	t.Setenv("ALMA_TOOL_APPROVAL", "ask")
	db := wecomApprovalTestDB(t)
	d := &Dispatcher{DB: func() *sql.DB { return db }}

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"wecom mapped thread", `{"source":"bash","title":"Allow Bash Command?","message":"rm -rf /tmp/wc-parity-1","threadId":"t_wc","metadata":{"command":"rm -rf /tmp/wc-parity-1"}}`, true},
		{"wecom metadata source on desktop thread", `{"source":"bash","title":"Allow Bash Command?","message":"rm -rf /tmp/wc-parity-2","threadId":"t_desktop","metadata":{"source":"wecom","command":"rm -rf /tmp/wc-parity-2"}}`, true},
		{"wecom metadata source alone", `{"source":"bash","metadata":{"source":"wecom","command":"rm -rf /tmp/wc-parity-3"}}`, true},
		{"wecom metadata source trimmed case", `{"source":"bash","metadata":{"source":" WeCom ","command":"rm -rf /tmp/wc-parity-4"}}`, true},
		{"feishu mapped thread reference", `{"source":"bash","threadId":"t_fs","metadata":{"command":"rm -rf /tmp/fs-parity-1"}}`, true},
		{"feishu metadata source reference", `{"source":"bash","metadata":{"source":"feishu","command":"rm -rf /tmp/fs-parity-2"}}`, true},
		{"unmapped desktop thread still asks", `{"source":"bash","threadId":"t_desktop","metadata":{"command":"rm -rf /tmp/desktop-parity-1"}}`, false},
		{"slack metadata source still asks", `{"source":"bash","threadId":"t_desktop","metadata":{"source":"slack","command":"rm -rf /tmp/slack-parity-1"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, ok := d.Decide(InputFrom(obj(t, tc.in)))
			if ok != tc.want {
				t.Fatalf("Decide(%s) ok = %v (decision %+v), want ok=%v (immediate allow_once)", tc.in, ok, dec, tc.want)
			}
			if tc.want && (!dec.Approved || dec.Action != "allow_once" || dec.Reason != "approved") {
				t.Fatalf("Decide(%s) decision = %+v, want approved allow_once (reason approved)", tc.in, dec)
			}
		})
	}
}
