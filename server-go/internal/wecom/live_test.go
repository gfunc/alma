package wecom

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
)

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func waitLive(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func writeStepFile(t *testing.T, dir string, n int) {
	t.Helper()
	tmp := filepath.Join(dir, fmt.Sprintf("step-%d.tmp", n))
	final := filepath.Join(dir, "step.json")
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf(`{"step":%d}`, n)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, final); err != nil {
		t.Fatal(err)
	}
}

func TestLiveAgainstTheIndependentObserver(t *testing.T) {
	dir := os.Getenv("WECOM_LIVE_DIR")
	if dir == "" {
		dir = t.TempDir()
	} else {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Remove(filepath.Join(dir, "verdict.json"))
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()

	scriptPath, err := filepath.Abs(filepath.Join("testdata", "live_observer.py"))
	if err != nil {
		t.Fatal(err)
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 not found: %v", err)
	}
	pyLogs := &syncBuffer{}
	cmd := exec.Command(pyBin, scriptPath, dir, "live-bot", "live-secret-NOT-real")
	cmd.Stdout = pyLogs
	cmd.Stderr = pyLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start python observer: %v", err)
	}
	var waitOnce sync.Once
	var waitErr error
	waitCmd := func() error {
		waitOnce.Do(func() { waitErr = cmd.Wait() })
		return waitErr
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = waitCmd()
	})

	var ep struct{ Gateway, Threads string }
	waitLive(t, 10*time.Second, func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "endpoints.json"))
		return err == nil && json.Unmarshal(raw, &ep) == nil && ep.Gateway != "" && ep.Threads != ""
	}, "the observer's endpoints")
	t.Logf("observer gateway %s, threads %s", ep.Gateway, ep.Threads)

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
	s.TestTune("heartbeat", 300*time.Millisecond)
	s.TestTune("streamEvery", 300*time.Millisecond)
	t.Cleanup(func() { _ = s.Close(context.Background()) })

	if err := s.ApplySettings(ctx); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	st := waitUpTo(t, s, StateConnected, 15*time.Second)
	if st.LastError != "" {
		t.Fatalf("connected with LastError %q", st.LastError)
	}
	t.Logf("connected to the observer at %v", st.ConnectedAt)

	waitLive(t, 15*time.Second, func() bool { return s.link.turns.count() > 0 }, "the observer's message to start a turn")
	waitLive(t, 15*time.Second, func() bool { return s.link.turns.count() == 0 }, "the turn to end")

	writeStepFile(t, dir, 1)
	nrMarker := filepath.Join(dir, "nr-emitted.json")
	var nrInfo struct {
		ThreadID string `json:"threadId"`
	}
	waitLive(t, 15*time.Second, func() bool {
		raw, err := os.ReadFile(nrMarker)
		return err == nil && json.Unmarshal(raw, &nrInfo) == nil && nrInfo.ThreadID != ""
	}, "group NO_REPLY generation_completed emitted by observer")
	waitLive(t, 10*time.Second, func() bool { return s.link.turns.get(nrInfo.ThreadID) == nil }, "bridge finished NO_REPLY handling")
	writeStepFile(t, dir, 2)

	gsMarker := filepath.Join(dir, "group-stream-done.json")
	waitLive(t, 20*time.Second, func() bool {
		raw, err := os.ReadFile(gsMarker)
		if err != nil {
			return false
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return false
		}
		ok, _ := m["ok"].(bool)
		return ok
	}, "observer group NO_REPLY negative window and group stream checks")
	writeStepFile(t, dir, 3)

	recMarker := filepath.Join(dir, "recovery-done.json")
	waitLive(t, 25*time.Second, func() bool {
		raw, err := os.ReadFile(recMarker)
		if err != nil {
			return false
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return false
		}
		ok, _ := m["ok"].(bool)
		return ok
	}, "bridge recovered answer after /ws/threads outage delivered once")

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

	waitLive(t, 3*time.Second, func() bool {
		st := s.Status()
		return st.State == StateConnected && st.ConnectedAt != nil && time.Since(*st.ConnectedAt) >= 900*time.Millisecond
	}, "at least three heartbeat intervals with the bot still connected")
	if st := s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s (%s) before the close, want connected", st.State, st.LastError)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var verdictRaw []byte
	verdictDeadline := time.Now().Add(20 * time.Second)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, "verdict.json"))
		if err == nil && len(raw) > 0 {
			verdictRaw = raw
			break
		}
		if time.Now().After(verdictDeadline) {
			logs.mu.Lock()
			botLogText := logs.b.String()
			logs.mu.Unlock()
			t.Fatalf("timed out waiting for the observer's verdict; observer output:\n%s\nbot logs:\n%s", pyLogs.String(), botLogText)
		}
		time.Sleep(10 * time.Millisecond)
	}

	doneCh := make(chan error, 1)
	go func() { doneCh <- waitCmd() }()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Errorf("observer process exited with error: %v\n%s", err, pyLogs.String())
		}
	case <-time.After(10 * time.Second):
		t.Error("observer process did not exit after writing verdict")
	}

	var verdict struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name   string `json:"name"`
			Detail string `json:"detail"`
			OK     bool   `json:"ok"`
		} `json:"checks"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(verdictRaw, &verdict); err != nil {
		t.Fatal(err)
	}
	for _, c := range verdict.Checks {
		t.Logf("%s  %s: %s", map[bool]string{true: "PASS", false: "FAIL"}[c.OK], c.Name, c.Detail)
	}
	logs.mu.Lock()
	t.Logf("bot log:\n%s", logs.b.String())
	logs.mu.Unlock()
	if !verdict.OK {
		t.Fatalf("the observer's verdict: %s\nobserver output:\n%s", verdict.Summary, pyLogs.String())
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
