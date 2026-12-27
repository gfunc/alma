package memories

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/mockllm"
	"github.com/yetone/alma/server-go/internal/providers"
	"github.com/yetone/alma/server-go/internal/routetest"
	"github.com/yetone/alma/server-go/internal/threadshttp"
	"github.com/yetone/alma/server-go/internal/toolgen"
	"github.com/yetone/alma/server-go/internal/toolmodel"
)

func u5fixSpeakerDB(t *testing.T) *sql.DB {
	t.Helper()
	t.Setenv("ALMA_USER_DATA_DIR", t.TempDir())
	t.Setenv("ALMA_PLUGINS_DIR", t.TempDir())
	toolmodel.SetPluginsEmpty(func() bool { return true })
	t.Cleanup(func() { toolmodel.SetPluginsEmpty(nil) })

	db := routetest.DB(t, g322Schema+`
ALTER TABLE chat_threads ADD COLUMN is_incognito INTEGER;
ALTER TABLE chat_threads ADD COLUMN model TEXT;
ALTER TABLE chat_threads ADD COLUMN updated_at TEXT;
CREATE TABLE chat_messages (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, parent_id TEXT, slot_id TEXT, depth INTEGER NOT NULL DEFAULT 0, parent_tool_call_id TEXT, message TEXT NOT NULL, timestamp TEXT NOT NULL, metadata TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE channel_mappings (thread_id TEXT, platform TEXT, external_user_id TEXT, external_chat_id TEXT, is_active INTEGER, attached INTEGER);`)

	rows := []struct {
		storage, parent, inner, role, text, ext, ts string
	}{
		{"thr1--u1store", "", "ui-user-u1", "user", "I prefer oolong tea", "u1", "2026-12-27T03:00:00.000Z"},
		{"thr1--a1store", "thr1--u1store", "ui-asst-a1", "assistant", "Reply to u1", "", "2026-12-27T03:00:01.000Z"},
		{"thr1--u2store", "thr1--a1store", "ui-user-u2", "user", "I prefer black coffee", "u2", "2026-12-27T03:00:02.000Z"},
		{"thr1--a2store", "thr1--u2store", "ui-asst-a2", "assistant", "Reply to u2", "", "2026-12-27T03:00:03.000Z"},
	}
	for i, r := range rows {
		msg := jsonx.NewObject()
		msg.Set("id", r.inner)
		msg.Set("role", r.role)
		part := jsonx.NewObject()
		part.Set("type", "text")
		part.Set("text", r.text)
		msg.Set("parts", []any{part})
		meta := jsonx.NewObject()
		if r.ext != "" {
			meta.Set("externalUserId", r.ext)
			meta.Set("senderId", r.ext)
		}
		var parent any
		if r.parent != "" {
			parent = r.parent
		}
		if _, err := db.Exec(`INSERT INTO chat_messages (id, thread_id, parent_id, slot_id, depth, message, timestamp, metadata, created_at, updated_at) VALUES (?, 't1', ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.storage, parent, "slot-"+r.storage, i, jsonx.MarshalString(msg), r.ts, jsonx.MarshalString(meta), r.ts, r.ts); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO channel_mappings (thread_id, platform, external_user_id, external_chat_id, is_active, attached) VALUES ('t1', 'wecom', 'u2', 'wrGroup1', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func u5fixSpeakerService(t *testing.T, db *sql.DB) (*Service, *mockllm.Server) {
	t.Helper()
	llm := mockllm.New()
	t.Cleanup(llm.Close)
	if _, err := db.Exec(`INSERT INTO providers (id, name, type, api_key, base_url, created_at, updated_at) VALUES ('p1', 'P', 'custom', 'k', ?, 'c', 'u')`, llm.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO chat_threads (id, model) VALUES ('t1', 'p1:chat')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"memory":{"toolModel":"p1:tool"}}')`); err != nil {
		t.Fatal(err)
	}
	dbf := func() *sql.DB { return db }
	s := wordsService(db, &fakeEmbed{})
	s.Gen = &toolgen.Service{DB: dbf, Net: &providers.Streamer{DB: dbf}, Internal: ai.Internal{RetrySleep: func(context.Context, time.Duration) error { return nil }}}
	return s, llm
}

func u5fixEffectiveTurnMessages(ctx context.Context, t *testing.T, db *sql.DB, threadID string) []TurnMessage {
	t.Helper()
	eff, err := threadshttp.EffectiveMessages(ctx, db, threadID, "UTC")
	if err != nil {
		t.Fatalf("EffectiveMessages: %v", err)
	}
	out := make([]TurnMessage, len(eff))
	for i, m := range eff {
		out[i] = TurnMessage{Role: m.Role, ID: m.ID, Parts: m.Parts, Summary: m.Summary, SentAt: m.SentAt, Zone: m.Zone}
	}
	return out
}

func TestU5FixWecomExtractInterleavedStorageRows(t *testing.T) {
	db := u5fixSpeakerDB(t)
	s, llm := u5fixSpeakerService(t, db)
	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["U1 prefers oolong tea"]`})
	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["U2 prefers black coffee"]`})

	runTurn := func(anchor, fact string) {
		t.Helper()
		patch, err := s.AfterTurn(context.Background(), TurnMemory{
			ThreadID: "t1", MessageID: anchor, HostZone: "UTC", TimeSamples: []string{"4:05:06 AM", "3:04:05 PM"},
			Messages: func(ctx context.Context, _ string) ([]TurnMessage, error) {
				return u5fixEffectiveTurnMessages(ctx, t, db, "t1"), nil
			},
		})
		if err != nil {
			t.Fatalf("AfterTurn %s: %v", anchor, err)
		}
		if patch == nil || patch.Val("memoryExtracted") != true {
			t.Fatalf("AfterTurn %s patch = %v", anchor, jsonx.MarshalString(patch))
		}
		_ = fact
	}
	runTurn("thr1--a1store", "U1 prefers oolong tea")
	runTurn("thr1--a2store", "U2 prefers black coffee")

	userIDFor := func(content string) string {
		t.Helper()
		var uid sql.NullString
		if err := db.QueryRow(`SELECT user_id FROM memories WHERE content = ?`, content).Scan(&uid); err != nil {
			t.Fatalf("memory row %q: %v", content, err)
		}
		return uid.String
	}
	uid1, uid2 := userIDFor("U1 prefers oolong tea"), userIDFor("U2 prefers black coffee")
	if uid1 != "wecom:u1" {
		t.Errorf("turn A speaker user_id = %q, want wecom:u1 (u2 mapping or inner IDs must not misattribute)", uid1)
	}
	if uid2 != "wecom:u2" {
		t.Errorf("turn B speaker user_id = %q, want wecom:u2", uid2)
	}
	if strings.Contains(uid1, "wecom:wecom:") || strings.Contains(uid2, "wecom:wecom:") {
		t.Errorf("double prefix in %q / %q", uid1, uid2)
	}
}

func TestU5FixWecomExtractSpeakerLookupDBErrorNoFallback(t *testing.T) {
	db := u5fixSpeakerDB(t)
	s, llm := u5fixSpeakerService(t, db)
	llm.Once(func(*mockllm.Request) bool { return true }, mockllm.Reply{Text: `["Must not be misattributed"]`})
	if _, err := db.Exec(`UPDATE chat_messages SET metadata = '{' WHERE id = 'thr1--u1store'`); err != nil {
		t.Fatal(err)
	}
	textPart := func(s string) []any {
		o := jsonx.NewObject()
		o.Set("type", "text")
		o.Set("text", s)
		return []any{o}
	}
	msgs := []TurnMessage{
		{Role: "user", ID: "thr1--u1store", Parts: textPart("I prefer oolong tea")},
		{Role: "assistant", ID: "ui-asst-a1", Parts: textPart("reply to u1")},
	}

	patch, err := s.AfterTurn(context.Background(), TurnMemory{
		ThreadID: "t1", MessageID: "thr1--a1store", HostZone: "UTC", TimeSamples: []string{"4:05:06 AM", "3:04:05 PM"},
		Messages: func(context.Context, string) ([]TurnMessage, error) { return msgs, nil },
	})
	if !errors.Is(err, ErrToNode) || patch != nil {
		t.Fatalf("DB error on speaker lookup must return ErrToNode without fallback, got patch=%v err=%v", patch, err)
	}
	var n int
	if qerr := db.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&n); qerr != nil {
		t.Fatal(qerr)
	}
	if n != 0 {
		t.Fatalf("stored %d memories on speaker lookup DB error, want 0", n)
	}
}
