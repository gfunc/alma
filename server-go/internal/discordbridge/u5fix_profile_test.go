package discordbridge

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
)

func TestU5FixCreateProfileOVPreservesPlainMarkdown(t *testing.T) {
	ovURL, ovKey := u5DcOVEnv(t)
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", home+"/.config")
	db := u5DcDB(t, dataDir)
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey}})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, paths, _, err := persona.ResolveOVClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}

	const plain = "My custom plain notes without frontmatter\n"
	safeName := "u5fixplain"
	uri, err := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "people/"+safeName+".md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.WriteFile(ctx, uri, plain, "replace", nil, true, nil); err != nil {
		t.Fatalf("seed OV plain Markdown profile: %v", err)
	}
	t.Cleanup(func() { _ = client.DeleteFile(context.Background(), uri, true) })

	b := &Bot{s: &Service{cfg: Config{DB: func() *sql.DB { return db }, DataDir: dataDir, Logf: func(string, ...any) {}}}, ctx: ctx}
	b.ensureProfile(home, "990011", "plainuser", safeName, "")

	fc, found, err := client.ReadFile(ctx, uri)
	if err != nil || !found {
		t.Fatalf("read profile after ensureProfile: found=%v err=%v", found, err)
	}
	if fc.Content != plain {
		t.Fatalf("createProfileOV overwrote pre-existing plain Markdown profile:\ngot  %q\nwant %q", fc.Content, plain)
	}
}
