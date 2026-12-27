package personal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestU5FixUserProfilePromptContextIndependentOfOwnerSidecar(t *testing.T) {
	home := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const mirrorText = "# Owner prompt profile\nLikes concise answers.\n"
	mirrorPath := filepath.Join(cfgDir, "USER.md")
	if err := os.WriteFile(mirrorPath, []byte(mirrorText), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, store.DBFile)
	if _, err := schema.Migrate(context.Background(), dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"memory": map[string]any{"source": "openviking", "openviking": map[string]any{"baseUrl": "http://127.0.0.1:1", "apiKey": "k"}}})
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')`, string(settings)); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	if persona.OwnerMirrorAllowed(nil, mirrorPath, dataDir) {
		t.Fatal("OwnerMirrorAllowed must stay fail-closed on unsynced mirror with nil db")
	}
	got := UserProfile()
	if got != mirrorText {
		t.Fatalf("personal.UserProfile prompt context = %q, want local mirror content %q (prompt context is not an owner permission check)", got, mirrorText)
	}
}
