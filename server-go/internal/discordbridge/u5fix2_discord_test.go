package discordbridge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/routetest"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestU5Fix2DiscordProfileScopeUsesResolvedGroupBot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvNodeInput, "")
	t.Setenv("ALMA_NODE_CHANNEL_DISCORD", "")
	t.Setenv("ALMA_NODE_GEN_OWNER", "")
	t.Setenv("ALMA_NODE_GEN_REGISTRY", "")

	prevScope := PeopleScopeBotIDForChat
	PeopleScopeBotIDForChat = func(platform, externalChatID string) string { return "" }
	t.Cleanup(func() { PeopleScopeBotIDForChat = prevScope })

	db := routetest.DB(t, `CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', '{"memory":{"source":"openviking","openviking":{"baseUrl":"http://127.0.0.1:1","apiKey":"k"}}}')`); err != nil {
		t.Fatal(err)
	}

	customDir := persona.PeopleMirrorDir(home, "botCustom")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "SenderOne.md"), []byte("---\ndiscord_id: \"u1\"\n---\nCUSTOM_BOT_SCOPE_SENTINEL_987\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defaultDir := filepath.Join(home, ".config", "alma", "people")
	if err := os.MkdirAll(defaultDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var routeCalls atomic.Int32
	s := New(Config{
		Logf:      func(string, ...any) {},
		StatePath: func() string { return filepath.Join(home, "dc-u5f2-state.json") },
		DB:        func() *sql.DB { return db },
		DataDir:   filepath.Join(home, "data"),
		ResolveGroupBot: func(ctx context.Context, platform, chatID, text string) (string, string, string, bool) {
			routeCalls.Add(1)
			if platform == "discord" && chatID == "chan-group-custom" {
				return "botCustom", "", "", true
			}
			return "", "", "", false
		},
	})
	b := s.prepare(newBot(s, "b-u5f2-scope"))
	m := inboundMessage{channelID: "chan-group-custom", userID: "u1"}
	in, ok := b.turnInputLocal(m, "hello group routing without mention prefix", true)
	if !ok || in == nil {
		t.Fatalf("turnInputLocal returned ok=%v nil=%v", ok, in == nil)
	}
	eph := str(in.Val("ephemeralContext"))
	if !strings.Contains(eph, "CUSTOM_BOT_SCOPE_SENTINEL_987") {
		t.Errorf("profile context for group turn routed to botCustom used default people dir instead of botCustom scope (routeCalls=%d): %q", routeCalls.Load(), eph)
	}
}

func TestU5Fix2DiscordCreateProfileOVMirrorMatchesOVUnderLock(t *testing.T) {
	ovURL, ovKey := u5DcOVEnv(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", dataDir)

	prevScope := PeopleScopeBotIDForChat
	PeopleScopeBotIDForChat = func(string, string) string { return "" }
	t.Cleanup(func() { PeopleScopeBotIDForChat = prevScope })

	ocDirect, err := openviking.New(openviking.Config{BaseURL: ovURL, APIKey: ovKey})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	id, err := ocDirect.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	paths := memscope.Paths{UserID: id.UserID}
	scope := memscope.Scope{Kind: memscope.ScopeDefault}
	safeName := "u5f2race" + strconv.Itoa(int(time.Now().UnixNano()%1000000))
	rel := "people/" + safeName + ".md"
	uri, err := paths.ArchiveFileURI(scope, rel)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ocDirect.DeleteFile(context.Background(), uri, true) })

	var batchDoneFlag atomic.Int32
	var iaReadOnce sync.Once
	iaReadDone := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		target := strings.TrimRight(ovURL, "/") + r.URL.Path
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		for k, vals := range r.Header {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		isBatch := r.URL.Path == "/api/v1/content/batch-write"
		isRead := r.Method == http.MethodGet && r.URL.Path == "/api/v1/content/read"
		if isRead && batchDoneFlag.Load() == 1 {
			iaReadOnce.Do(func() { close(iaReadDone) })
		}
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		if isBatch && resp.StatusCode == 200 {
			batchDoneFlag.Store(1)
		}
	}))
	defer proxy.Close()

	proxySettings := fmt.Sprintf(`{"memory":{"source":"openviking","openviking":{"baseUrl":%q,"apiKey":%q}}}`, proxy.URL, ovKey)
	db, err := store.Open(filepath.Join(dataDir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings_data) VALUES ('default', ?)`, proxySettings); err != nil {
		t.Fatal(err)
	}

	cfgHash := persona.ConfigHashForSettings(proxy.URL, "", "", ovKey)
	st := &persona.ArchiveStore{
		Client:   ocDirect,
		Paths:    paths,
		DataDir:  dataDir,
		Home:     home,
		CfgHash:  cfgHash,
		CacheDir: filepath.Join(dataDir, "ov-cache", cfgHash[:16]),
	}

	s := New(Config{
		Logf:      func(string, ...any) {},
		StatePath: func() string { return filepath.Join(home, "dc-race-state.json") },
		DB:        func() *sql.DB { return db },
		DataDir:   dataDir,
	})
	b := s.prepare(newBot(s, "b-race"))

	fnEntered := make(chan struct{})
	releaseFn := make(chan struct{})
	var fnCalls atomic.Int32
	updateDone := make(chan error, 1)
	go func() {
		_, uerr := st.Update(ctx, scope, rel, nil, func(string, bool) (string, error) {
			if fnCalls.Add(1) == 1 {
				close(fnEntered)
				select {
				case <-releaseFn:
				case <-time.After(15 * time.Second):
				}
			}
			return "NEWER_CONFIRMED_ARCHIVE_CONTENT", nil
		})
		updateDone <- uerr
	}()

	select {
	case <-fnEntered:
	case <-time.After(10 * time.Second):
		t.Fatalf("Update never entered merge fn under URI lock")
	}

	createDone := make(chan struct{})
	go func() {
		defer close(createDone)
		b.createProfileOV(db, home, "chan-race", safeName, "u1", "u1name")
	}()

	select {
	case <-iaReadDone:
	case <-time.After(400 * time.Millisecond):
	}
	close(releaseFn)

	select {
	case <-createDone:
	case <-time.After(20 * time.Second):
		t.Fatalf("createProfileOV did not finish within 20s after lock release")
	}
	select {
	case uerr := <-updateDone:
		if uerr != nil {
			t.Fatalf("concurrent st.Update failed: %v", uerr)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("concurrent st.Update did not finish within 20s")
	}

	fc, found, rerr := ocDirect.ReadFile(ctx, uri)
	if rerr != nil || !found {
		t.Fatalf("final OV profile missing: found=%v err=%v", found, rerr)
	}
	mirrorPath := filepath.Join(home, ".config", "alma", "people", safeName+".md")
	localB, lerr := os.ReadFile(mirrorPath)
	if lerr != nil {
		t.Fatalf("local mirror missing: %v", lerr)
	}
	sidecarRaw, serr := os.ReadFile(filepath.Join(dataDir, "ov-cache", "user_md_sync.json"))
	if serr != nil {
		t.Fatalf("sidecar missing: %v", serr)
	}
	var sidecar struct {
		Entries map[string]struct {
			SHA256 string `json:"sha256"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(sidecarRaw, &sidecar); err != nil {
		t.Fatalf("sidecar parse: %v", err)
	}
	sum := sha256.Sum256(localB)
	sumHex := hex.EncodeToString(sum[:])
	entry, hasEntry := sidecar.Entries[mirrorPath]

	if string(localB) != fc.Content {
		t.Errorf("local mirror (%q) != final confirmed OV content (%q): create-only ConfirmLocal overwrote newer mirror outside URI lock", string(localB), fc.Content)
	}
	if !hasEntry || entry.SHA256 != sumHex {
		t.Errorf("user_md_sync sidecar hash %q (has=%v) != sha256(final local mirror) %q", entry.SHA256, hasEntry, sumHex)
	}
}
