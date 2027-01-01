package people

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestU5Fix2PeoplePutIfAbsentAtomicCreateOnly(t *testing.T) {
	t.Run("ov_existing_person_409_unchanged_and_new_200", func(t *testing.T) {
		c, rawURL, key, paths := peopleOVTestClient(t)
		home := t.TempDir()
		dataDir := filepath.Join(home, "alma-data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("ALMA_DATA_DIR", dataDir)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

		db, err := store.Open(filepath.Join(dataDir, store.DBFile))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		settingsJSON := fmt.Sprintf(`{"memory":{"source":"openviking","enabled":true,"openviking":{"baseUrl":%q,"apiKey":%q,"personaTimeoutMs":800}}}`, rawURL, key)
		if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, settingsJSON); err != nil {
			t.Fatal(err)
		}
		persona.SetDBFunc(func() *sql.DB { return db })
		t.Cleanup(func() { persona.SetDBFunc(nil) })

		reg := router.New("")
		(&Service{Dir: func() (string, error) { return filepath.Join(home, ".config", "alma", "people"), nil }, DB: func() *sql.DB { return db }}).Register(reg)
		srv := newPeopleTestHTTPServer(t, reg)

		name := "u5f2-ifabs-" + strconv.Itoa(int(time.Now().UnixNano()%1000000))
		rel := "people/" + name + ".md"
		scope := memscope.Scope{Kind: memscope.ScopeDefault}
		uri, _ := paths.ArchiveFileURI(scope, rel)
		t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, true) })

		curated := "---\nexternalUserId: \"uA\"\n---\nCURATED_CONTENT_NO_STARTER\n"
		st1, body1 := doPeopleHTTP(t, srv, http.MethodPut, "/api/people/"+url.PathEscape(name), map[string]any{"raw": curated, "ifAbsent": true})
		if st1 != 200 {
			t.Errorf("new person PUT ifAbsent:true status = %d body=%s, want 200", st1, string(body1))
		}

		st2, body2 := doPeopleHTTP(t, srv, http.MethodPut, "/api/people/"+url.PathEscape(name), map[string]any{"raw": "STARTER_TEMPLATE_SHOULD_NOT_APPEND", "ifAbsent": true})
		if st2 != http.StatusConflict {
			t.Errorf("existing person PUT ifAbsent:true status = %d body=%s, want 409 Person already exists", st2, string(body2))
		}
		fc, found, rerr := c.ReadFile(context.Background(), uri)
		if rerr != nil || !found || fc.Content != curated {
			t.Errorf("OV person bytes changed after ifAbsent 409 attempt: found=%v err=%v content=%q want=%q", found, rerr, fc.Content, curated)
		}
	})

	t.Run("builtin_existing_local_file_409_unchanged", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".config", "alma", "people")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		original := "BUILTIN_ORIGINAL_BYTES\n"
		if err := os.WriteFile(filepath.Join(dir, "bob-ifabs.md"), []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		reg := router.New("")
		(&Service{Dir: func() (string, error) { return dir, nil }}).Register(reg)
		srv := newPeopleTestHTTPServer(t, reg)

		st, body := doPeopleHTTP(t, srv, http.MethodPut, "/api/people/bob-ifabs", map[string]any{"raw": "SHOULD_NOT_OVERWRITE", "ifAbsent": true})
		if st != http.StatusConflict {
			t.Errorf("builtin existing person PUT ifAbsent:true status = %d body=%s, want 409", st, string(body))
		}
		got, rerr := os.ReadFile(filepath.Join(dir, "bob-ifabs.md"))
		if rerr != nil || string(got) != original {
			t.Errorf("builtin local file changed after ifAbsent conflict: content=%q err=%v", string(got), rerr)
		}
	})
}

func newPeopleTestHTTPServer(t *testing.T, reg *router.Registry) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(peopleTestHandler(reg))
	t.Cleanup(srv.Close)
	return srv
}
