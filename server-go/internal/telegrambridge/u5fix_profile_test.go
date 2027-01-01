package telegrambridge

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
)

func TestU5FixEnsureUserProfileOVNoLocalShortcutAndNoVersionChurn(t *testing.T) {
	ovURL, ovKey := u5TgOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", home+"/.config")
	db := u5TgTestDB(t, dataDir)
	u5SetTGSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})

	prevScopeFn := PeopleScopeBotIDForChat
	PeopleScopeBotIDForChat = nil
	t.Cleanup(func() { PeopleScopeBotIDForChat = prevScopeFn })

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	client, paths, _, err := persona.ResolveOVClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(home, ".config", "alma", "people")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const slug = "u5fixtglocal"
	p := filepath.Join(dir, slug+".md")
	localComplete := "---\ntelegram_id: 778899\nusername: \"@u5fixtg\"\n---\n# Local only\n"
	if err := os.WriteFile(p, []byte(localComplete), 0o644); err != nil {
		t.Fatal(err)
	}

	scope := memscope.Scope{Kind: memscope.ScopeDefault}
	uri, err := paths.ArchiveFileURI(scope, "people/"+slug+".md")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.DeleteFile(context.Background(), uri, true) })

	b := &Bot{s: &Service{cfg: Config{DB: func() *sql.DB { return db }, DataDir: dataDir, Logf: func(string, ...any) {}}}, ctx: ctx}
	b.ensureUserProfileOV(db, "chat-tg-1", dir, slug, p, 778899, "U5 Fix TG", "u5fixtg")

	fc, found, err := client.ReadFile(ctx, uri)
	if err != nil || !found || !strings.Contains(fc.Content, "telegram_id: 778899") {
		t.Fatalf("complete local mirror shortcut skipped OV write: found=%v err=%v content=%q", found, err, fc.Content)
	}

	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	st1, ok1, err := client.StatFile(ctx, uri)
	if err != nil || !ok1 {
		t.Fatalf("StatFile before noop update: ok=%v err=%v", ok1, err)
	}
	b.ensureUserProfileOV(db, "chat-tg-1", dir, slug, p, 778899, "U5 Fix TG", "u5fixtg")
	st2, ok2, err := client.StatFile(ctx, uri)
	if err != nil || !ok2 {
		t.Fatalf("StatFile after noop update: ok=%v err=%v", ok2, err)
	}
	if st2.TimestampVersion != st1.TimestampVersion {
		t.Errorf("no-op ensureUserProfileOV bumped OV TimestampVersion %d -> %d, want unchanged", st1.TimestampVersion, st2.TimestampVersion)
	}
	fc2, _, err := client.ReadFile(ctx, uri)
	if err != nil || !strings.Contains(fc2.Content, "telegram_id: 778899") {
		t.Fatalf("profile content lost after noop update: %q err=%v", fc2.Content, err)
	}
}
