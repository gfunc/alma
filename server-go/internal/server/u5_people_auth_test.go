package server

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
)

func u5DoWithHeaders(client *http.Client, method, url, body string, hdr map[string]string) (int, string) {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestU5PlainChatToolTokenlessPeopleAppendAndSpoofGuards(t *testing.T) {
	ovURL, ovKey := u5OVEnv(t)
	settings := `{"wecom":` + u5WecomSection(false) + `,"memory":{"source":"builtin","openviking":{"baseUrl":` +
		strconv.Quote(ovURL) + `,"apiKey":` + strconv.Quote(ovKey) + `}}}`
	s, base, client := u5NewTCPWecomServer(t, "", settings, "")

	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := s.DB().Exec(`INSERT INTO chat_threads (id, title, created_at, updated_at, metadata) VALUES ('th-u5-plain', 'plain', ?, ?, '{}')`, now, now); err != nil {
		t.Fatal(err)
	}
	toolHdr := map[string]string{
		"X-Alma-Tool-Call-Id": "call-u5-people-1",
		"X-Alma-Thread-Id":    "th-u5-plain",
	}

	code, body := u5DoWithHeaders(client, http.MethodPut, base+"/api/people/u5plainbuiltin", `{"append":"likes jasmine tea u5"}`, toolHdr)
	if code != 200 || !strings.Contains(body, "likes jasmine tea u5") {
		t.Fatalf("builtin plain tokenless people append = %d %s, want 200 containing appended fact", code, body)
	}

	if _, err := s.DB().Exec(`UPDATE app_settings SET settings_data = ? WHERE id = 'default'`, strings.Replace(settings, `"source":"builtin"`, `"source":"openviking"`, 1)); err != nil {
		t.Fatal(err)
	}
	code, body = u5DoWithHeaders(client, http.MethodPut, base+"/api/people/u5plainov", `{"append":"OV plain chat tool fact u5"}`, toolHdr)
	if code != 200 {
		t.Fatalf("OV plain tokenless people append = %d %s, want 200", code, body)
	}
	ctx := context.Background()
	ovClient, paths, _, err := persona.ResolveOVClient(ctx, s.DB())
	if err != nil {
		t.Fatal(err)
	}
	uri, _ := paths.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "people/u5plainov.md")
	fc, found, err := ovClient.ReadFile(ctx, uri)
	if err != nil || !found || !strings.Contains(fc.Content, "OV plain chat tool fact u5") {
		t.Errorf("plain chat tool people append not in OV archive: found=%v err=%v content=%q", found, err, fc.Content)
	}

	code, body = u5DoWithHeaders(client, http.MethodPut, base+"/api/people/u5spoof", `{"append":"spoof fact","botId":"other-bot-x"}`, toolHdr)
	if code != http.StatusForbidden {
		t.Errorf("tokenless tool call with explicit botId = %d %s, want 403 cross-bot block", code, body)
	}

	badHdr := map[string]string{"X-Alma-Tool-Call-Id": "call-u5-people-2", "X-Alma-Thread-Id": "th-does-not-exist-u5"}
	code, _ = u5DoWithHeaders(client, http.MethodPut, base+"/api/people/u5spoof2", `{"append":"x"}`, badHdr)
	if code != http.StatusUnauthorized {
		t.Errorf("tokenless tool call on unknown thread = %d, want 401", code)
	}
}
