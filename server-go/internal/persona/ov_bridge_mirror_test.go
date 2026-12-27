package persona_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/personal"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestExistingUserProfileReaderReadsSyncedMirror(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	rawURL := os.Getenv("ALMA_TEST_OV_B_URL")
	key := os.Getenv("ALMA_TEST_OV_B_API_KEY")
	if rawURL == "" {
		rawURL = os.Getenv("ALMA_TEST_OV_URL")
	}
	if key == "" {
		key = os.Getenv("ALMA_TEST_OV_API_KEY")
	}
	if rawURL == "" || key == "" {
		t.Skip("real OV env required")
	}
	c, err := openviking.New(openviking.Config{BaseURL: rawURL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	paths := memscope.Paths{UserID: id.UserID}
	scope := memscope.Scope{Kind: memscope.ScopeDefault}
	uri, _ := paths.ArchiveFileURI(scope, "USER.md")
	prev, prevFound, _ := c.ReadFile(ctx, uri)
	t.Cleanup(func() {
		if prevFound {
			_, _ = c.WriteFile(context.Background(), uri, prev.Content, "replace", nil, true, nil)
		} else {
			_ = c.DeleteFile(context.Background(), uri, false)
		}
	})

	want := "---\nname: BridgeMirror\ntelegram_id: \"778899\"\n---\nExact mirror body\n"
	st := &persona.ArchiveStore{Client: c, Paths: paths, Namespace: rawURL, DataDir: dataDir, Home: home}
	if _, err := st.Write(ctx, scope, "USER.md", want, nil); err != nil {
		t.Fatalf("ArchiveStore.Write: %v", err)
	}
	mirrorPath := filepath.Join(home, ".config", "alma", "USER.md")
	if got := personal.UserProfile(); got != want {
		t.Fatalf("existing personal.UserProfile reader must read mirror bytes: got %q want %q", got, want)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	odb, oerr := store.Open(filepath.Join(dataDir, store.DBFile))
	if oerr != nil {
		t.Fatal(oerr)
	}
	t.Cleanup(func() { _ = odb.Close() })
	if _, oerr := odb.Exec(`CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); oerr != nil {
		t.Fatal(oerr)
	}
	if !persona.OwnerMirrorValid(mirrorPath, dataDir) {
		t.Fatal("mirror written from OV confirmation must pass OwnerMirrorValid")
	}
	if err := os.Remove(mirrorPath); err != nil {
		t.Fatal(err)
	}
	if persona.OwnerMirrorValid(mirrorPath, dataDir) {
		t.Fatal("missing mirror after deletion must fail closed")
	}
}
