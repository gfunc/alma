package persona

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestPersonaServeHTTPLoadsOVFromDBSettings(t *testing.T) {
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
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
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
	scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
	userURI, _ := paths.ArchiveFileURI(scopeDef, "USER.md")
	memURI, _ := paths.ArchiveFileURI(scopeDef, "MEMORY.md")
	prevU, foundU, _ := c.ReadFile(ctx, userURI)
	prevM, foundM, _ := c.ReadFile(ctx, memURI)
	t.Cleanup(func() {
		if foundU {
			_, _ = c.WriteFile(context.Background(), userURI, prevU.Content, "replace", nil, true, nil)
		} else {
			_ = c.DeleteFile(context.Background(), userURI, true)
		}
		if foundM {
			_, _ = c.WriteFile(context.Background(), memURI, prevM.Content, "replace", nil, true, nil)
		} else {
			_ = c.DeleteFile(context.Background(), memURI, true)
		}
	})
	for uri, content := range map[string]string{userURI: "---\nname: BridgeOVUser\n---\nBRIDGE_OV_USER_MARKER\n", memURI: "BRIDGE_OV_MEM_MARKER content\n"} {
		if _, err := c.WriteFile(ctx, uri, content, "replace", nil, true, nil); err != nil {
			t.Fatal(err)
		}
	}

	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)
	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	settingsJSON := `{"memory":{"source":"openviking","openviking":{"baseUrl":` + strconv.Quote(strings.TrimRight(rawURL, "/")) + `,"apiKey":` + strconv.Quote(key) + `,"personaTimeoutMs":800}}}`
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, settingsJSON); err != nil {
		t.Fatal(err)
	}
	SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { SetDBFunc(nil) })

	srv := httptest.NewServer(http.HandlerFunc(ServeHTTP))
	defer srv.Close()

	reqBody := `{"workspacePath":"","today":"2026-12-27","yesterday":"2026-12-26"}`
	resp, err := http.Post(srv.URL+BridgePath, "application/json", bytes.NewBufferString(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Result *Context `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Result == nil {
		t.Fatal("ServeHTTP returned no result in OV mode")
	}
	if !strings.Contains(out.Result.UserContext, "BRIDGE_OV_USER_MARKER") || !strings.Contains(out.Result.FileMemoryContext, "BRIDGE_OV_MEM_MARKER") {
		t.Fatalf("ServeHTTP did not load OV content: %+v", out.Result)
	}

	isoBody := `{"workspacePath":"","today":"2026-12-27","yesterday":"2026-12-26","isolated":true}`
	resp2, err := http.Post(srv.URL+BridgePath, "application/json", bytes.NewBufferString(isoBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var out2 struct {
		Result *Context `json:"result"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&out2); err != nil || out2.Result == nil {
		t.Fatalf("isolated ServeHTTP decode: err=%v", err)
	}
	if out2.Result.UserContext != "" || out2.Result.FileMemoryContext != "" {
		t.Fatalf("isolated ServeHTTP leaked OV persona: %+v", out2.Result)
	}
}
