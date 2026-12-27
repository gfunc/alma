package memories

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/mcpclient"
	"github.com/yetone/alma/server-go/internal/mockllm"
	"github.com/yetone/alma/server-go/internal/providers"
	"github.com/yetone/alma/server-go/internal/routetest"
	"github.com/yetone/alma/server-go/internal/threadshttp"
	"github.com/yetone/alma/server-go/internal/toolgen"
	"github.com/yetone/alma/server-go/internal/toolmodel"
)

func TestU5WecomExtractUsesTurnOwnSpeakerRowMetadata(t *testing.T) {
	t.Setenv("ALMA_USER_DATA_DIR", t.TempDir())
	t.Setenv("ALMA_PLUGINS_DIR", t.TempDir())
	toolmodel.SetPluginsEmpty(func() bool { return true })
	t.Cleanup(func() { toolmodel.SetPluginsEmpty(nil) })

	db := routetest.DB(t, g322Schema+`
ALTER TABLE chat_threads ADD COLUMN is_incognito INTEGER;
ALTER TABLE chat_threads ADD COLUMN model TEXT;
ALTER TABLE chat_threads ADD COLUMN updated_at TEXT;
CREATE TABLE chat_messages (id TEXT PRIMARY KEY, thread_id TEXT, parent_id TEXT, slot_id TEXT, depth INTEGER NOT NULL DEFAULT 0, parent_tool_call_id TEXT, message TEXT NOT NULL, timestamp TEXT NOT NULL, metadata TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE channel_mappings (thread_id TEXT, platform TEXT, external_user_id TEXT, external_chat_id TEXT, is_active INTEGER, attached INTEGER);`)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	seq := 0
	insMsg := func(id, inner, role, text, ext string) {
		seq++
		ts := time.Date(2026, 12, 27, 3, 0, seq, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
		m := jsonx.NewObject()
		m.Set("id", inner)
		m.Set("role", role)
		p := jsonx.NewObject()
		p.Set("type", "text")
		p.Set("text", text)
		m.Set("parts", []any{p})
		meta := jsonx.NewObject()
		if ext != "" {
			meta.Set("externalUserId", ext)
		}
		exec(`INSERT INTO chat_messages (id, thread_id, message, metadata, timestamp, created_at, updated_at) VALUES (?, 't1', ?, ?, ?, ?, ?)`, id, jsonx.MarshalString(m), jsonx.MarshalString(meta), ts, ts, ts)
	}

	llm := mockllm.New()
	t.Cleanup(llm.Close)
	exec(`INSERT INTO providers (id, name, type, api_key, base_url, created_at, updated_at) VALUES ('p1', 'P', 'custom', 'k', ?, 'c', 'u')`, llm.URL+"/v1")
	exec(`INSERT OR REPLACE INTO chat_threads (id, model) VALUES ('t1', 'p1:chat')`)
	exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"memory":{"toolModel":"p1:tool"}}')`)
	exec(`INSERT INTO channel_mappings (thread_id, platform, external_user_id, external_chat_id, is_active, attached) VALUES ('t1', 'wecom', 'u2', 'wrGroup1', 1, 0)`)
	insMsg("thr1--u1row", "ui-u1", "user", "I prefer oolong tea", "u1")
	insMsg("thr1--a1row", "ui-a1", "assistant", "reply u1", "")
	insMsg("thr1--u2row", "ui-u2", "user", "I prefer black coffee", "u2")
	insMsg("thr1--a2row", "ui-a2", "assistant", "reply u2", "")

	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["U1 prefers oolong tea"]`})
	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["U2 prefers black coffee"]`})

	dbf := func() *sql.DB { return db }
	s := wordsService(db, &fakeEmbed{})
	s.Gen = &toolgen.Service{DB: dbf, Net: &providers.Streamer{DB: dbf}, Internal: ai.Internal{RetrySleep: func(context.Context, time.Duration) error { return nil }}}

	runTurn := func(anchor string) {
		t.Helper()
		patch, err := s.AfterTurn(context.Background(), TurnMemory{
			ThreadID: "t1", MessageID: anchor, HostZone: "UTC", TimeSamples: []string{"4:05:06 AM", "3:04:05 PM"},
			Messages: func(ctx context.Context, _ string) ([]TurnMessage, error) {
				eff, err := threadshttp.EffectiveMessages(ctx, db, "t1", "UTC")
				if err != nil {
					return nil, err
				}
				out := make([]TurnMessage, len(eff))
				for i, m := range eff {
					out[i] = TurnMessage{Role: m.Role, ID: m.ID, Parts: m.Parts, Summary: m.Summary, SentAt: m.SentAt, Zone: m.Zone}
				}
				return out, nil
			},
		})
		if err != nil {
			t.Fatalf("AfterTurn %s: %v", anchor, err)
		}
		if patch == nil || patch.Val("memoryExtracted") != true {
			t.Fatalf("AfterTurn %s did not mark extracted: %v", anchor, jsonx.MarshalString(patch))
		}
	}
	runTurn("thr1--a1row")
	runTurn("thr1--a2row")

	gotUserID := func(content string) string {
		t.Helper()
		var uid sql.NullString
		if err := db.QueryRow(`SELECT user_id FROM memories WHERE content = ?`, content).Scan(&uid); err != nil {
			t.Fatalf("memory row %q not inserted: %v", content, err)
		}
		return uid.String
	}
	uid1 := gotUserID("U1 prefers oolong tea")
	uid2 := gotUserID("U2 prefers black coffee")
	if uid1 != "wecom:u1" || uid2 != "wecom:u2" {
		t.Errorf("extraction user_ids = %q / %q, want wecom:u1 / wecom:u2", uid1, uid2)
	}
	if strings.Contains(uid1, "wecom:wecom:") || strings.Contains(uid2, "wecom:wecom:") {
		t.Errorf("double wecom: prefix in %q / %q", uid1, uid2)
	}
}

func TestU5OpenVikingGoAllowlistMatchesMCPClient(t *testing.T) {
	names := []string{"download", "find", "glob", "grep", "list", "read", "search", "session_history", "tree", "remember", "write", "invoke_mcp_tool", "call_tool", "ls"}
	filtered := OpenVikingReadOnlyToolFilter(names)
	if len(filtered) != 9 {
		t.Fatalf("OpenVikingReadOnlyToolFilter kept %d, want 9: %v", len(filtered), filtered)
	}
	for _, n := range names {
		want := mcpclient.OpenVikingReadOnlyToolAllowed(n)
		got := false
		for _, f := range filtered {
			if f == n {
				got = true
			}
		}
		if got != want {
			t.Errorf("allowlist mismatch for %q: memories=%v mcpclient=%v", n, got, want)
		}
	}
}
