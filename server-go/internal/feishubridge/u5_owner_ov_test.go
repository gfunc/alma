package feishubridge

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

func TestU5FeishuOwnerInfoRequiresSyncedMirrorInOV(t *testing.T) {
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
	userMD := "---\nname: George\nfeishu_id: \"ou_u5owner\"\n---\nbody\n"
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
	setMem := func(src, base string) {
		b, _ := json.Marshal(map[string]any{"memory": map[string]any{
			"source": src, "openviking": map[string]any{"baseUrl": base, "apiKey": ovKey},
		}})
		if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, 'c', 'u')
ON CONFLICT(id) DO UPDATE SET settings_data = excluded.settings_data`, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	setMem("openviking", ovURL)

	if id := readOwnerInfo(home).feishuID; id != "" {
		t.Errorf("feishu ownerInfo read feishu_id %q from unsynced USER.md mirror in OV mode, want empty", id)
	}

	ctx := context.Background()
	st, err := persona.NewArchiveStoreForDB(ctx, db, dataDir, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", userMD, nil); err != nil {
		t.Fatal(err)
	}
	if id := readOwnerInfo(home).feishuID; id != "ou_u5owner" {
		t.Errorf("after OV USER.md sync feishu_id = %q, want ou_u5owner", id)
	}
	setMem("openviking", ovURL+"/changed")
	if id := readOwnerInfo(home).feishuID; id != "" {
		t.Errorf("after OV baseUrl change feishu_id = %q, want fail-closed empty", id)
	}
	setMem("builtin", ovURL)
	if id := readOwnerInfo(home).feishuID; id != "ou_u5owner" {
		t.Errorf("builtin feishu_id = %q, want unchanged ou_u5owner", id)
	}
}
