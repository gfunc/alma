package telegrambridge

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/routetest"
)

func TestU5Fix2TelegramProfileScopeUsesResolvedGroupBot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prevScope := PeopleScopeBotIDForChat
	PeopleScopeBotIDForChat = func(platform, externalChatID string) string { return "" }
	t.Cleanup(func() { PeopleScopeBotIDForChat = prevScope })

	db := routetest.DB(t, `CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"memory":{"source":"openviking","openviking":{"baseUrl":"http://127.0.0.1:1","apiKey":"k"}}}')`); err != nil {
		t.Fatal(err)
	}

	customDir := persona.PeopleMirrorDir(home, "botCustomTG")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "bob.md"), []byte("telegram_id: \"7\"\nTG_CUSTOM_BOT_SENTINEL_456\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(Config{
		Logf: func(string, ...any) {},
		DB:   func() *sql.DB { return db },
		ResolveGroupBot: func(ctx context.Context, platform, chatID, text string) (string, string, string, bool) {
			if platform == "telegram" && chatID == "-42" {
				return "botCustomTG", "", "", true
			}
			return "", "", "", false
		},
	})
	b := newBot(s, "tg-u5f2")
	in := b.turnInputLocal(-42, 7, "hello custom routing", "bob", nil, false, nil)
	if in == nil {
		t.Fatal("turnInputLocal returned nil for group message")
	}
	eph, _ := in.Val("ephemeralContext").(string)
	if !strings.Contains(eph, "TG_CUSTOM_BOT_SENTINEL_456") {
		t.Errorf("Telegram profile context for group message selecting botCustomTG used default scope instead: %q", eph)
	}
}
