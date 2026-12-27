package memories

import (
	"context"
	"database/sql"
	"testing"

	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
)

func TestOVRegisterWiresThreadBotForPeoplePlainChat(t *testing.T) {
	t.Cleanup(func() { persona.SetThreadBotFunc(nil) })
	s := &Service{
		DB: func() *sql.DB { return nil },
		ThreadBot: func(_ context.Context, tid string) (string, string) {
			if tid == "th-wire-1" {
				return "botWiredX", "/tmp/mem"
			}
			return "", ""
		},
	}
	s.registerOVArchive(router.New(""))

	bot, ok := persona.ThreadBotFor(context.Background(), "th-wire-1")
	if !ok || bot != "botWiredX" {
		t.Fatalf("persona.ThreadBotFor after memories register = (%q, %v), want (\"botWiredX\", true)", bot, ok)
	}
	botDef, ok := persona.ThreadBotFor(context.Background(), "th-default-1")
	if !ok || botDef != "" {
		t.Fatalf("default thread via registered callback = (%q, %v), want (\"\", true)", botDef, ok)
	}
}
