package turnprompt

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestTurnPromptOVSourceGuidanceAndBuiltinUnchanged(t *testing.T) {
	base := Facts{
		ThreadID: "t1",
		Platform: "linux",
		Clock:    Clock{Year: 2026, Month: 11, Date: 27, Day: 0, Hours: 10, Minutes: 0, Time: "10:00:00"},
		Persona: persona.Context{
			OwnerName:         "the owner",
			UserMdMissing:     true,
			FileMemoryContext: "\n\nFILE-BASED MEMORY\n\n## Long-term Memory\ncontent",
		},
	}
	builtinOut := Assemble(&base)
	if !strings.Contains(builtinOut.SystemPrompt, globalConfigText) || !strings.Contains(builtinOut.SystemPrompt, setupNeededText) {
		t.Fatal("builtin prompt must keep original globalConfigText and setupNeededText")
	}
	emptyField := base
	emptyField.MemorySource = ""
	if got := Assemble(&emptyField); !reflect.DeepEqual(got, builtinOut) {
		t.Fatal("empty MemorySource must produce byte-identical builtin prompt")
	}
	builtinNamed := base
	builtinNamed.MemorySource = "builtin"
	if got := Assemble(&builtinNamed); !reflect.DeepEqual(got, builtinOut) {
		t.Fatal("MemorySource=builtin must produce byte-identical builtin prompt")
	}

	ovFacts := base
	ovFacts.MemorySource = "openviking"
	ovOut := Assemble(&ovFacts)
	for _, forbidden := range []string{
		"cat > ~/.config/alma/MEMORY.md",
		"cat >> ~/.config/alma/",
		"cat ~/.config/alma/people",
		"cat > ~/.config/alma/USER.md",
	} {
		if strings.Contains(ovOut.SystemPrompt, forbidden) {
			t.Fatalf("OV system prompt must NOT contain shell guidance %q", forbidden)
		}
	}
	for _, want := range []string{"alma user set", "alma people", "alma memory add", "alma memory search", "alma memory file-append"} {
		if !strings.Contains(ovOut.SystemPrompt, want) {
			t.Fatalf("OV system prompt missing CLI guidance %q", want)
		}
	}
}

func TestChannelForOVSourceHidesPeopleCat(t *testing.T) {
	for _, src := range []string{"telegram", "telegram-group"} {
		p, err := ChannelFor(src, "openviking")
		if err != nil {
			t.Fatalf("ChannelFor(%s): %v", src, err)
		}
		if strings.Contains(p.System, "cat ~/.config/alma/people") {
			t.Fatalf("OV channel %s still teaches cat people: %q", src, p.System)
		}
		if !strings.Contains(p.System, "alma people") {
			t.Fatalf("OV channel %s must teach alma people CLI", src)
		}
		b, err := Channel(src)
		if err != nil || !strings.Contains(b.System, "cat ~/.config/alma/people") {
			t.Fatalf("builtin Channel(%s) changed from baseline", src)
		}
	}
}

func TestBridgeGatherOVLoadsFromRealOVDocker(t *testing.T) {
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
	u, err := url.Parse(rawURL)
	if err != nil || u.Port() == "" || u.Port() == "1933" {
		t.Fatalf("unsafe OV test URL %q", rawURL)
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	paths := memscope.Paths{UserID: id.UserID}
	botID := "botturn" + strconv.Itoa(int(time.Now().UnixNano()%10000000))
	botScope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	userURI, _ := paths.ArchiveFileURI(botScope, "USER.md")
	memURI, _ := paths.ArchiveFileURI(botScope, "MEMORY.md")
	t.Cleanup(func() {
		_ = c.DeleteFile(context.Background(), strings.TrimSuffix(userURI, "/USER.md"), true)
	})

	for uri, content := range map[string]string{
		userURI: "---\nname: TurnBotUser\n---\nTURN_OV_USER_CONTENT\n",
		memURI:  "TURN_OV_MEM_CONTENT long enough\n",
	} {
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
	cfgBot := filepath.Join(home, ".config", "alma", "bots", botID)
	if err := os.MkdirAll(cfgBot, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
CREATE TABLE chat_threads (id TEXT PRIMARY KEY, title TEXT, parent_thread_id TEXT);
CREATE TABLE channel_mappings (thread_id TEXT, external_chat_id TEXT, is_active INTEGER);
CREATE TABLE remote_hosts (id TEXT PRIMARY KEY, name TEXT NOT NULL, ssh_target TEXT NOT NULL);
CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL);
`)
	if err != nil {
		t.Fatal(err)
	}
	settingsJSON := `{"memory":{"source":"openviking","openviking":{"baseUrl":` + strconv.Quote(strings.TrimRight(rawURL, "/")) + `,"apiKey":` + strconv.Quote(key) + `,"personaTimeoutMs":800}}}`
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, settingsJSON); err != nil {
		t.Fatal(err)
	}
	persona.SetDBFunc(func() *sql.DB { return db })
	t.Cleanup(func() { persona.SetDBFunc(nil) })

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.Local)
	req := Request{
		ThreadID:  "t1",
		NowMs:     float64(now.UnixMilli()),
		SoulPath:  filepath.Join(cfgBot, "SOUL.md"),
		MemoryDir: cfgBot,
	}
	b := &Bridge{DB: func() *sql.DB { return db }}
	f, err := b.Gather(req)
	if err != nil {
		t.Fatalf("Gather OV: %v", err)
	}
	if f.MemorySource != "openviking" {
		t.Fatalf("Gather MemorySource = %q, want openviking", f.MemorySource)
	}
	if !strings.Contains(f.Persona.UserContext, "TURN_OV_USER_CONTENT") || !strings.Contains(f.Persona.FileMemoryContext, "TURN_OV_MEM_CONTENT") {
		t.Fatalf("Gather OV Persona context did not load from OV: %+v", f.Persona)
	}
	assembled := Assemble(f)
	if strings.Contains(assembled.SystemPrompt, "cat > ~/.config/alma/USER.md") || !strings.Contains(assembled.SystemPrompt, "alma user set") {
		t.Fatal("OV assembled system prompt has wrong memory write guidance")
	}

	isoReq := req
	isoReq.Isolated = true
	isoF, err := b.Gather(isoReq)
	if err != nil {
		t.Fatal(err)
	}
	isoOut := Assemble(isoF)
	if strings.Contains(isoOut.SystemPrompt, "TURN_OV_USER_CONTENT") || strings.Contains(isoOut.DynamicContext, "TURN_OV_MEM_CONTENT") {
		t.Fatal("isolated OV turn leaked OV user/memory content")
	}
	if !strings.Contains(isoOut.SystemPrompt, isolatedContextText) {
		t.Fatal("isolated prompt missing isolatedContextText")
	}

	bodyBytes, _ := json.Marshal(map[string]string{"source": "telegram"})
	chReq := httptest.NewRequest(http.MethodPost, ChannelPath, bytes.NewReader(bodyBytes))
	chRec := httptest.NewRecorder()
	ServeChannel(chRec, chReq)
	if chRec.Code != 200 {
		t.Fatalf("ServeChannel status = %d", chRec.Code)
	}
	var chResp struct {
		Result struct {
			System string `json:"system"`
		} `json:"result"`
	}
	if err := json.Unmarshal(chRec.Body.Bytes(), &chResp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(chResp.Result.System, "cat ~/.config/alma/people") || !strings.Contains(chResp.Result.System, "alma people") {
		t.Fatalf("ServeChannel result.system not OV-aware: %q", chResp.Result.System)
	}
}
