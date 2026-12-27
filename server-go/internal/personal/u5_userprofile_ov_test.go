package personal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestU5PersonalUserProfileOVOwnerGateAndSignature(t *testing.T) {
	var profileFn func() string = UserProfile
	if profileFn == nil {
		t.Fatal("UserProfile must remain a non-nil func() string")
	}
	ovURL, ovKey := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_URL")), strings.TrimSpace(os.Getenv("ALMA_TEST_OV_API_KEY"))
	if ovURL == "" || ovKey == "" {
		t.Skip("set ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY for real OV tests")
	}
	if strings.HasSuffix(strings.TrimRight(ovURL, "/"), ":1933") {
		t.Fatal("refusing production OV")
	}
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	cfgDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userMD := "---\nname: George\n---\nU5 owner profile body\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "USER.md"), []byte(userMD), 0o644); err != nil {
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
	defer db.Close()
	setMem := func(src string) {
		b, _ := json.Marshal(map[string]any{"memory": map[string]any{
			"source": src, "openviking": map[string]any{"baseUrl": ovURL, "apiKey": ovKey},
		}})
		if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	setMem("openviking")
	if got := profileFn(); got != "" {
		t.Errorf("personal UserProfile returned unsynced local USER.md in OV mode (%d bytes), want empty fail-closed", len(got))
	}
	ctx := context.Background()
	st, err := persona.NewArchiveStoreForDB(ctx, db, dataDir, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", userMD, nil); err != nil {
		t.Fatal(err)
	}
	if got := profileFn(); !strings.Contains(got, "U5 owner profile body") {
		t.Errorf("personal UserProfile after OV sync = %q, want synced USER.md content", got)
	}
	setMem("builtin")
	if got := profileFn(); !strings.Contains(got, "U5 owner profile body") {
		t.Errorf("builtin UserProfile = %q, want unchanged local USER.md", got)
	}
}
