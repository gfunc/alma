// live_test.go: the live gate. The other end of the wire is
// testdata/live_observer.py — a WeCom gateway and a /ws/threads stub of
// its own, in another process, written from the protocol and sharing no
// code with this package. This test drives the bot against it over real
// loopback TCP, then takes the observer's verdict (never its own account
// of the frames). The run is scripted by logs/u3-live.sh, which sets
// WECOM_LIVE_DIR.

package wecom

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func TestLiveAgainstTheIndependentObserver(t *testing.T) {
	dir := os.Getenv("WECOM_LIVE_DIR")
	if dir == "" {
		t.Skip("WECOM_LIVE_DIR is not set: the live run drives this")
	}
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()

	// The observer's two servers.
	var ep struct{ Gateway, Threads string }
	waitFor(t, func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "endpoints.json"))
		return err == nil && json.Unmarshal(raw, &ep) == nil && ep.Gateway != "" && ep.Threads != ""
	}, "the observer's endpoints")
	t.Logf("observer gateway %s, threads %s", ep.Gateway, ep.Threads)

	// The bot, with the settings the observer expects, on a real database.
	dbPath := filepath.Join(dir, "alma.db")
	_ = os.Remove(dbPath)
	if _, err := schema.Migrate(ctx, dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const settings = `{"wecom":{"enabled":true,"botId":"live-bot","secret":"live-secret-NOT-real","defaultModel":"live-model",` +
		`"allowlistOnly":true,"allowedUserIds":["A205820"],"allowedChatIds":[],"ownerId":"A205820","mentionOnly":true},` +
		`"chat":{"defaultModel":"live-model"}}`
	var logs struct {
		mu sync.Mutex
		b  strings.Builder
	}
	logf := func(format string, args ...any) {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		_, _ = logs.b.WriteString("[WeCom] " + strings.TrimSpace(fmt.Sprintf(format, args...)) + "\n")
	}
	s := New(Config{
		DB:       func() *sql.DB { return db },
		Settings: func(context.Context) (*jsonx.Object, error) { return parseObj(t, settings), nil },
		DataDir:  t.TempDir(),
		WSURL:    func() string { return ep.Threads },
		Logf:     logf,
		Now:      time.Now,
		BotWSURL: ep.Gateway,
		Backoff:  time.Second,
	})
	s.TestTune("heartbeat", 300*time.Millisecond) // a few heartbeats inside the run
	s.TestTune("streamEvery", 300*time.Millisecond)
	t.Cleanup(func() { _ = s.Close(ctx) })

	if err := s.ApplySettings(ctx); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	st := waitUpTo(t, s, StateConnected, 15*time.Second)
	if st.LastError != "" {
		t.Fatalf("connected with LastError %q", st.LastError)
	}
	t.Logf("connected to the observer at %v", st.ConnectedAt)

	// The observer pushes a message once the bot is on; its stub answers
	// the turn, and the answer streams back.
	waitFor(t, func() bool { return s.link.turns.count() > 0 }, "the observer's message to start a turn")
	waitFor(t, func() bool { return s.link.turns.count() == 0 }, "the turn to end")

	// Cron delivery of a report too long for one message, and a file with
	// its caption: what the observer checks against the files it is given.
	text := strings.Repeat("早报 ", 1500) + "\n\n" + strings.Repeat("b", 3000)
	payload := make([]byte, 1200*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	payloadPath := filepath.Join(dir, "payload.bin")
	if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	expected, _ := json.Marshal(map[string]string{"chat": "A205820", "text": text, "caption": "live caption"})
	if err := os.WriteFile(filepath.Join(dir, "expected.json"), expected, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.CronSend(ctx, "A205820", text); err != nil {
		t.Fatalf("CronSend: %v", err)
	}
	if err := s.SendFile(ctx, "A205820", payloadPath, "live caption"); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	t.Logf("sent the report (%d runes, %d messages) and the 1.2 MB file", len([]rune(text)), len(splitText(text)))

	// Heartbeats answered keep it on.
	time.Sleep(900 * time.Millisecond)
	if st := s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s (%s) before the close, want connected", st.State, st.LastError)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The observer's word on it.
	var path string
	waitFor(t, func() bool {
		path = filepath.Join(dir, "verdict.json")
		_, err := os.Stat(path)
		return err == nil
	}, "the observer's verdict")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var verdict struct {
		OK     bool
		Checks []struct {
			Name, Detail string
			OK           bool
		}
		Summary string
	}
	if err := json.Unmarshal(raw, &verdict); err != nil {
		t.Fatal(err)
	}
	for _, c := range verdict.Checks {
		t.Logf("%s  %s: %s", map[bool]string{true: "PASS", false: "FAIL"}[c.OK], c.Name, c.Detail)
	}
	logs.mu.Lock()
	t.Logf("bot log:\n%s", logs.b.String())
	logs.mu.Unlock()
	if !verdict.OK {
		t.Fatalf("the observer's verdict: %s", verdict.Summary)
	}
	t.Logf("observer verdict: %s", verdict.Summary)
}

func waitUpTo(t *testing.T, s *Service, want State, d time.Duration) Status {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		st := s.Status()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %s (%s), want %s", st.State, st.LastError, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
