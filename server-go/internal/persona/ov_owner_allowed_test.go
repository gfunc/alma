package persona

import (
	"path/filepath"
	"testing"

	"github.com/yetone/alma/server-go/internal/store"
)

func TestOwnerMirrorAllowedBuiltinVsOV(t *testing.T) {
	home, dataDir := setupOVIsolatedHome(t)
	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT)`); err != nil {
		t.Fatal(err)
	}
	mirror := filepath.Join(home, ".config", "alma", "USER.md")
	if _, err := db.Exec(`INSERT INTO app_settings VALUES ('default', '{"memory":{"source":"builtin"}}')`); err != nil {
		t.Fatal(err)
	}
	if !OwnerMirrorAllowed(db, mirror, dataDir) {
		t.Fatal("builtin owner check helper must stay permissive for builtin path (local reader governs)")
	}
	if _, err := db.Exec(`UPDATE app_settings SET settings_data = '{"memory":{"source":"openviking"}}' WHERE id = 'default'`); err != nil {
		t.Fatal(err)
	}
	if OwnerMirrorAllowed(db, mirror, dataDir) {
		t.Fatal("openviking owner check helper must fail closed on missing/unsynced mirror")
	}
}
