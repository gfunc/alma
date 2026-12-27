package memories

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/mockllm"
	"github.com/yetone/alma/server-go/internal/providers"
	"github.com/yetone/alma/server-go/internal/routetest"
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
CREATE TABLE chat_messages (id TEXT PRIMARY KEY, thread_id TEXT, metadata TEXT);
CREATE TABLE channel_mappings (thread_id TEXT, platform TEXT, external_user_id TEXT, external_chat_id TEXT, is_active INTEGER, attached INTEGER);`)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}

	llm := mockllm.New()
	t.Cleanup(llm.Close)
	exec(`INSERT INTO providers (id, name, type, api_key, base_url, created_at, updated_at) VALUES ('p1', 'P', 'custom', 'k', ?, 'c', 'u')`, llm.URL+"/v1")
	exec(`INSERT OR REPLACE INTO chat_threads (id, model) VALUES ('t1', 'p1:chat')`)
	exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"memory":{"toolModel":"p1:tool"}}')`)
	// Mapping row points at speaker u2 by the time speaker u1's extraction runs.
	exec(`INSERT INTO channel_mappings (thread_id, platform, external_user_id, external_chat_id, is_active, attached) VALUES ('t1', 'wecom', 'u2', 'wrGroup1', 1, 0)`)
	exec(`INSERT INTO chat_messages (id, thread_id, metadata) VALUES ('u1-row', 't1', '{"externalUserId":"u1","senderId":"u1","isOwner":true}')`)
	exec(`INSERT INTO chat_messages (id, thread_id, metadata) VALUES ('a1', 't1', '{}')`)
	// Speaker u2's later user row is already committed before u1's extraction finishes.
	exec(`INSERT INTO chat_messages (id, thread_id, metadata) VALUES ('u2-row', 't1', '{"externalUserId":"u2","senderId":"u2","isOwner":false}')`)
	exec(`INSERT INTO chat_messages (id, thread_id, metadata) VALUES ('a2', 't1', '{}')`)

	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["U1 prefers oolong tea"]`})
	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["U2 prefers black coffee"]`})

	dbf := func() *sql.DB { return db }
	s := wordsService(db, &fakeEmbed{})
	s.Gen = &toolgen.Service{DB: dbf, Net: &providers.Streamer{DB: dbf}, Internal: ai.Internal{RetrySleep: func(context.Context, time.Duration) error { return nil }}}

	part := func(text string) []any {
		o := jsonx.NewObject()
		o.Set("type", "text")
		o.Set("text", text)
		return []any{o}
	}
	runTurn := func(mid, userRowID, userText string) {
		t.Helper()
		patch, err := s.AfterTurn(context.Background(), TurnMemory{
			ThreadID: "t1", MessageID: mid, HostZone: "UTC", TimeSamples: []string{"4:05:06 AM", "3:04:05 PM"},
			Messages: func(context.Context, string) ([]TurnMessage, error) {
				msgs := []TurnMessage{
					{Role: "user", ID: userRowID, Parts: part(userText)},
					{Role: "assistant", ID: mid, Parts: part("reply for " + userRowID)},
				}
				if mid == "a2" {
					msgs = append([]TurnMessage{{Role: "user", ID: "u1-row", Parts: part("earlier u1 text")}}, msgs...)
				}
				return msgs, nil
			},
		})
		if err != nil {
			t.Fatalf("AfterTurn %s: %v", mid, err)
		}
		if patch == nil || patch.Val("memoryExtracted") != true {
			t.Fatalf("AfterTurn %s did not mark extracted: %v", mid, jsonx.MarshalString(patch))
		}
	}
	runTurn("a1", "u1-row", "I prefer oolong tea")
	runTurn("a2", "u2-row", "I prefer black coffee")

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
	if uid1 != "wecom:u1" {
		t.Errorf("turn A extraction user_id = %q, want wecom:u1 (must come from u1-row metadata, not overwritten mapping u2)", uid1)
	}
	if uid2 != "wecom:u2" {
		t.Errorf("turn B extraction user_id = %q, want wecom:u2", uid2)
	}
	if strings.Contains(uid1, "wecom:wecom:") || strings.Contains(uid2, "wecom:wecom:") {
		t.Errorf("double wecom: prefix in %q / %q", uid1, uid2)
	}
	var mappingExt string
	if err := db.QueryRow(`SELECT external_user_id FROM channel_mappings WHERE thread_id = 't1'`).Scan(&mappingExt); err != nil || mappingExt != "u2" {
		t.Errorf("channel_mappings.external_user_id changed or prefixed: %q %v", mappingExt, err)
	}
}
