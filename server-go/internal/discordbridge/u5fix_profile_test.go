package discordbridge

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	b.createProfileOV(db, home, "", safeName, "990011", "plainuser")

	fc, found, err := client.ReadFile(ctx, uri)
	if err != nil || !found {
		t.Fatalf("read profile after createProfileOV: found=%v err=%v", found, err)
	}
	if fc.Content != plain {
		t.Fatalf("createProfileOV overwrote pre-existing plain Markdown profile:\ngot  %q\nwant %q", fc.Content, plain)
	}

	const frontmatterOther = "---\ndiscord_id: \"11111\"\nextra: keep-me\n---\nCurated body\n"
	safeName2 := "u5fixfrontmatter"
	uri2, err := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "people/"+safeName2+".md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.WriteFile(ctx, uri2, frontmatterOther, "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.DeleteFile(context.Background(), uri2, true) })
	b.createProfileOV(db, home, "", safeName2, "990011", "plainuser")
	fc2, found2, err := client.ReadFile(ctx, uri2)
	if err != nil || !found2 || fc2.Content != frontmatterOther {
		t.Fatalf("createProfileOV altered existing frontmatter profile: found=%v err=%v content=%q", found2, err, fc2.Content)
	}
}

func TestU5FixDiscordPeopleMirrorDirScope(t *testing.T) {
	home := t.TempDir()
	prev := PeopleScopeBotIDForChat
	defer func() { PeopleScopeBotIDForChat = prev }()
	PeopleScopeBotIDForChat = func(platform, chatID string) string {
		if platform == "discord" && chatID == "chan-bot-b" {
			return "botb123"
		}
		return ""
	}
	db := u5DcDB(t, t.TempDir())
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": "http://127.0.0.1:1", "apiKey": "k"}})
	if got := discordPeopleDir(db, home, "chan-bot-b"); got != persona.PeopleMirrorDir(home, "botb123") || !strings.Contains(got, "bots/botb123/people") {
		t.Fatalf("custom bot mirror dir = %q, want bot-scoped mirror", got)
	}
	if got := discordPeopleDir(db, home, "chan-default"); got != filepath.Join(home, ".config", "alma", "people") {
		t.Fatalf("default bot mirror dir = %q", got)
	}
	u5SetDcSettings(t, db, map[string]any{"source": "builtin"})
	if got := discordPeopleDir(db, home, "chan-bot-b"); got != filepath.Join(home, ".config", "alma", "people") {
		t.Fatalf("builtin mirror dir changed by bot scope: %q", got)
	}
}

func TestU5FixDiscordOVProfileOffReplyPath(t *testing.T) {
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(hanging.Close)

	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", home+"/.config")
	db := u5DcDB(t, dataDir)
	u5SetDcSettings(t, db, map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": hanging.URL, "apiKey": "u5fix-offpath-key"}})

	prev := PeopleScopeBotIDForChat
	PeopleScopeBotIDForChat = nil
	t.Cleanup(func() { PeopleScopeBotIDForChat = prev })

	ctx, cancel := context.WithCancel(context.Background())
	b := &Bot{s: &Service{cfg: Config{DB: func() *sql.DB { return db }, DataDir: dataDir, Logf: func(string, ...any) {}}}, ctx: ctx}

	start := time.Now()
	b.ensureProfileForChat("chan-offpath", home, "77123", "offpathuser", "u5fixoffpath", "")
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		cancel()
		t.Fatalf("Discord ensureProfileForChat blocked turn path for %v while OV hangs", elapsed)
	}
	if _, ok := dcOVProfileInflight.Load("chan-offpath|u5fixoffpath"); !ok {
		cancel()
		t.Fatal("expected async OV profile job registered before off-path completion")
	}
	cancel()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := dcOVProfileInflight.Load("chan-offpath|u5fixoffpath"); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("async Discord profile creation did not exit after context cancel")
}
