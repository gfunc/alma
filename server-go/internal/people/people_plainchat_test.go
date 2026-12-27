package people

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestPeoplePlainChatTokenlessToolAccess(t *testing.T) {
	c, rawURL, key, paths := peopleOVTestClient(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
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
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	settingsJSON := fmt.Sprintf(`{"memory":{"source":"openviking","enabled":true,"openviking":{"baseUrl":%q,"apiKey":%q,"personaTimeoutMs":800}}}`, rawURL, key)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, settingsJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS chat_threads (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS bot_rooms (thread_id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"th-plain", "th-bot", "th-room"} {
		if _, err := db.Exec(`INSERT INTO chat_threads (id) VALUES (?)`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO bot_rooms (thread_id) VALUES ('th-room')`); err != nil {
		t.Fatal(err)
	}

	persona.SetThreadBotFunc(func(_ context.Context, tid string) string {
		if tid == "th-bot" {
			return "botPlainOther"
		}
		return ""
	})
	t.Cleanup(func() { persona.SetThreadBotFunc(nil) })

	pdir := filepath.Join(home, ".config", "alma", "people")
	reg := router.New("")
	(&Service{Dir: func() (string, error) { return pdir, nil }, DB: func() *sql.DB { return db }}).Register(reg)
	srv := httptest.NewServer(peopleTestHandler(reg))
	t.Cleanup(srv.Close)

	call := func(method, path string, body any, headers map[string]string) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	p1 := "plainchat1"
	p2 := "plainchat2"
	t.Cleanup(func() {
		for _, rel := range []string{"people/" + p1 + ".md", "people/" + p2 + ".md"} {
			if uri, err := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, rel); err == nil {
				_ = c.DeleteFile(context.Background(), uri, true)
			}
		}
	})

	toolH := map[string]string{"X-Alma-Tool-Call-Id": "tc-plain-1", "X-Alma-Thread-Id": "th-plain"}
	st, body := call(http.MethodPut, "/api/people/"+p1, map[string]any{"raw": "plain line 1\n"}, toolH)
	if st != 200 {
		t.Fatalf("tokenless plain-chat tool PUT people = %d, want 200 (ordinary alma people write without turn token): %s", st, body)
	}
	st, body = call(http.MethodPost, "/api/people/"+p2+"/append", map[string]any{"text": "append fact B"}, toolH)
	if st != 200 {
		t.Fatalf("tokenless plain-chat tool POST people append = %d, want 200: %s", st, body)
	}
	st, body = call(http.MethodGet, "/api/people/"+p1, nil, toolH)
	if st != 200 || !bytes.Contains(body, []byte("plain line 1")) {
		t.Fatalf("tokenless plain-chat tool GET people = %d body=%s, want 200 with written content", st, body)
	}

	st, _ = call(http.MethodPut, "/api/people/"+p1, map[string]any{"raw": "spoof bot\n"}, map[string]string{"X-Alma-Tool-Call-Id": "tc-2", "X-Alma-Thread-Id": "th-bot"})
	if st != 401 {
		t.Fatalf("tokenless tool on custom bot thread must return 401, got %d", st)
	}
	st, _ = call(http.MethodPut, "/api/people/"+p1, map[string]any{"raw": "spoof room\n"}, map[string]string{"X-Alma-Tool-Call-Id": "tc-3", "X-Alma-Thread-Id": "th-room"})
	if st != 401 {
		t.Fatalf("tokenless tool on room thread must return 401, got %d", st)
	}
	st, _ = call(http.MethodPut, "/api/people/"+p1+"?botId=botPlainOther", map[string]any{"raw": "spoof explicit\n"}, toolH)
	if st != 403 {
		t.Fatalf("plain-chat tool requesting explicit other botId must return 403, got %d", st)
	}
	st, _ = call(http.MethodPut, "/api/people/"+p1, map[string]any{"raw": "missing thread\n"}, map[string]string{"X-Alma-Tool-Call-Id": "tc-4", "X-Alma-Thread-Id": "th-not-in-db"})
	if st != 401 {
		t.Fatalf("tokenless tool with unknown thread id must return 401, got %d", st)
	}

	st, body = call(http.MethodGet, "/api/people/"+url.PathEscape(p1), nil, nil)
	if st != 200 {
		t.Fatalf("host GET people without tool headers = %d body=%s", st, body)
	}
	_ = c
}
