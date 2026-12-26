package memories

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/afterturn"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/store"
)

type ovForwardProxy struct {
	srv       *httptest.Server
	mu        sync.Mutex
	seen      []ovProxiedRequest
	intercept func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func newOVForwardProxy(t *testing.T, targetURL string, intercept func(w http.ResponseWriter, r *http.Request, body []byte) bool) *ovForwardProxy {
	t.Helper()
	if _, err := ovParseTestURL(targetURL); err != nil {
		t.Fatalf("proxy target invalid: %v", err)
	}
	target := strings.TrimRight(targetURL, "/")
	p := &ovForwardProxy{intercept: intercept}
	up := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.seen = append(p.seen, ovProxiedRequest{Method: r.Method, Path: r.URL.Path, Body: string(body), Status: 0})
		seenIdx := len(p.seen) - 1
		p.mu.Unlock()
		if p.intercept != nil && p.intercept(w, r, body) {
			return
		}
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k, vs := range r.Header {
			switch strings.ToLower(k) {
			case "connection", "keep-alive", "transfer-encoding", "content-length", "host":
				continue
			}
			for _, v := range vs {
				upReq.Header.Add(k, v)
			}
		}
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		p.mu.Lock()
		p.seen[seenIdx].Status = resp.StatusCode
		p.mu.Unlock()
		for k, vs := range resp.Header {
			switch strings.ToLower(k) {
			case "connection", "keep-alive", "transfer-encoding", "content-length":
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rb)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *ovForwardProxy) snapshot() []ovProxiedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ovProxiedRequest(nil), p.seen...)
}

func (p *ovForwardProxy) countBatchPosts() int {
	n := 0
	for _, s := range p.snapshot() {
		if s.Method == http.MethodPost && strings.HasSuffix(s.Path, "/messages/batch") {
			n++
		}
	}
	return n
}

func ovWriteBlock502(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write([]byte(`{"status":"error","error":{"code":"` + code + `","message":"injected fault proxy"}}`))
}

func liveOVTestEnvB(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	rawURL := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_B_URL"))
	key := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_B_API_KEY"))
	if envFile := strings.TrimSpace(os.Getenv("ALMA_TEST_OV_B_ENV_FILE")); envFile != "" && (rawURL == "" || key == "") {
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("read ALMA_TEST_OV_B_ENV_FILE: %v", err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch k {
			case "ALMA_TEST_OV_URL":
				if rawURL == "" {
					rawURL = v
				}
			case "ALMA_TEST_OV_API_KEY":
				if key == "" {
					key = v
				}
			}
		}
	}
	if rawURL == "" || key == "" {
		t.Skip("set ALMA_TEST_OV_B_URL and ALMA_TEST_OV_B_API_KEY (or ALMA_TEST_OV_B_ENV_FILE) for second OV instance tests")
	}
	u, err := ovParseTestURL(rawURL)
	if err != nil {
		t.Fatalf("B instance URL rejected: %v", err)
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(u.String(), "/"), APIKey: key})
	if err != nil {
		t.Fatalf("openviking.New B: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("B Identity: %v", err)
	}
	return c, strings.TrimRight(u.String(), "/"), key, memscope.Paths{UserID: id.UserID}
}

func trackOVCleanSession(t *testing.T, c *openviking.Client, rawURL, key, userID, sid string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		_, _, _ = ovRawHTTP(ctx, http.MethodDelete, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
		dirURI := "viking://user/" + userID + "/sessions/" + sid
		for attempt := 0; attempt < 3; attempt++ {
			if err := c.DeleteFile(ctx, dirURI, true); err == nil {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		_, found, err := c.StatFile(ctx, dirURI)
		if err == nil && found {
			t.Errorf("session AGFS dir still present after cleanup: %s", dirURI)
		}
	})
}

func ovEnsureChatTables(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `CREATE TABLE IF NOT EXISTS chat_messages (
		id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL,
		parent_id TEXT,
		slot_id TEXT,
		depth INTEGER NOT NULL DEFAULT 0,
		message TEXT NOT NULL,
		timestamp TEXT NOT NULL,
		metadata TEXT DEFAULT '{}',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`)
	exec(t, db, `CREATE TABLE IF NOT EXISTS workspaces (
		id TEXT PRIMARY KEY,
		name TEXT,
		is_temporary INTEGER DEFAULT 0,
		is_session INTEGER DEFAULT 0,
		is_worktree INTEGER DEFAULT 0,
		parent_workspace_id TEXT,
		path TEXT,
		remote_host_id TEXT
	)`)
	if _, err := db.Exec(`ALTER TABLE chat_threads ADD COLUMN workspace_id TEXT`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			t.Fatalf("add workspace_id: %v", err)
		}
	}
}

func ovInsertThreadRow(t *testing.T, db *sql.DB, threadID string, incognito bool, workspaceID string) {
	t.Helper()
	inc := 0
	if incognito {
		inc = 1
	}
	if _, err := db.Exec(`INSERT INTO chat_threads (id, is_incognito, workspace_id) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET is_incognito = excluded.is_incognito, workspace_id = excluded.workspace_id`, threadID, inc, workspaceID); err != nil {
		t.Fatalf("insert chat_threads %s: %v", threadID, err)
	}
}

func ovInsertChatRow(t *testing.T, db *sql.DB, threadID, uiID, role, text string, seq int) string {
	t.Helper()
	storageID := threadID + "--" + uiID
	ts := time.Unix(1760000000+int64(seq), 0).UTC().Format(time.RFC3339)
	msg := map[string]any{
		"id":    uiID,
		"role":  role,
		"parts": []any{map[string]any{"type": "text", "text": text}},
	}
	if _, err := db.Exec(`INSERT INTO chat_messages (id, thread_id, message, timestamp, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, '{}', ?, ?)
		ON CONFLICT(id) DO UPDATE SET message = excluded.message`, storageID, threadID, jsonx.MarshalString(msg), ts, ts, ts); err != nil {
		t.Fatalf("insert chat_messages %s: %v", storageID, err)
	}
	return storageID
}

func ovTurnInputFromDB(t *testing.T, db *sql.DB, threadID, targetID string) TurnMemory {
	t.Helper()
	rows, err := db.Query(`SELECT id, message FROM chat_messages WHERE thread_id = ? ORDER BY "timestamp" ASC, rowid ASC`, threadID)
	if err != nil {
		t.Fatalf("read chat_messages: %v", err)
	}
	defer rows.Close()
	var out []TurnMessage
	for rows.Next() {
		var storageID, rawMsg string
		if err := rows.Scan(&storageID, &rawMsg); err != nil {
			t.Fatal(err)
		}
		v, err := jsonx.Parse([]byte(rawMsg))
		if err != nil {
			t.Fatalf("parse message json: %v", err)
		}
		mo, ok := jsonx.AsObject(v)
		if !ok {
			t.Fatalf("message not object")
		}
		role, _ := mo.Val("role").(string)
		uiID, _ := mo.Val("id").(string)
		parts, _ := mo.Val("parts").([]any)
		out = append(out, TurnMessage{ID: uiID, Role: role, Parts: parts})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return TurnMemory{
		ThreadID:  threadID,
		MessageID: targetID,
		HostZone:  "UTC",
		Messages: func(context.Context, string) ([]TurnMessage, error) {
			return out, nil
		},
	}
}

type ovActiveMsg struct {
	Role   string `json:"role"`
	TurnID string `json:"turn_id"`
	Parts  []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"parts"`
}

func (m ovActiveMsg) text() string {
	var ss []string
	for _, p := range m.Parts {
		if p.Type == "text" {
			ss = append(ss, p.Text)
		}
	}
	return strings.Join(ss, "\n")
}

func ovActiveMessages(t *testing.T, baseURL, key, sid string) ([]ovActiveMsg, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, body, err := ovRawHTTP(ctx, http.MethodGet, baseURL, key, "/api/v1/sessions/"+url.PathEscape(sid)+"/context", nil, nil)
	if err != nil {
		t.Fatalf("GET session context: %v", err)
	}
	if st != http.StatusOK {
		return nil, st
	}
	res, _ := body["result"].(map[string]any)
	rawMsgs, _ := res["messages"].([]any)
	out := make([]ovActiveMsg, 0, len(rawMsgs))
	for _, rm := range rawMsgs {
		rb, err := json.Marshal(rm)
		if err != nil {
			t.Fatal(err)
		}
		var m ovActiveMsg
		if err := json.Unmarshal(rb, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out, st
}

func ovTableExists(db *sql.DB, name string) bool {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func ovReceiptCountInDB(t *testing.T, db *sql.DB, sid string) int {
	t.Helper()
	table := ""
	if ovTableExists(db, "openviking_v2_receipts") {
		table = "openviking_v2_receipts"
	} else if ovTableExists(db, "openviking_appended_messages") {
		table = "openviking_appended_messages"
	}
	if table == "" {
		return 0
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM `+table+` WHERE session_id = ?`, sid).Scan(&n); err != nil {
		t.Fatalf("count receipts: %v", err)
	}
	return n
}

func ovPendingCountAndBytes(t *testing.T, db *sql.DB, sid string) (int, int) {
	t.Helper()
	if ovTableExists(db, "openviking_v2_pending") {
		var n, b int
		if err := db.QueryRow(`SELECT count(*), COALESCE(SUM(LENGTH(content)), 0) FROM openviking_v2_pending WHERE session_id = ?`, sid).Scan(&n, &b); err != nil {
			t.Fatalf("v2 pending stats: %v", err)
		}
		return n, b
	}
	if ovTableExists(db, "openviking_pending_appends") {
		var raw string
		err := db.QueryRow(`SELECT items_json FROM openviking_pending_appends WHERE session_id = ?`, sid).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0
		}
		if err != nil {
			t.Fatal(err)
		}
		var arr []any
		_ = json.Unmarshal([]byte(raw), &arr)
		return len(arr), len(raw)
	}
	return 0, 0
}

func ovExpectedTurnID(scopeBaseURL, accountID, userID, sourceRowID string) string {
	sk := strings.TrimRight(scopeBaseURL, "/") + "\n" + accountID + "\n" + userID
	sum := sha256.Sum256([]byte("ovturn1:" + sk + ":" + sourceRowID))
	return hex.EncodeToString(sum[:])
}

func TestOVFixIncognitoGapNeverLeaksB(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	s, db, _, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	threadID := "thr-inc-gap-" + ovRandHex(3)
	tok := "incgap" + ovRandHex(4)
	botID := "bot-inc-gap"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	sid := paths.SessionID(botID, threadID)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)

	ovInsertThreadRow(t, db, threadID, false, "")
	ovInsertChatRow(t, db, threadID, "u1", "user", "turn A user "+tok, 1)
	ovInsertChatRow(t, db, threadID, "a1", "assistant", "turn A assistant "+tok, 2)
	if patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a1")); err != nil || patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("turn A AfterTurn patch=%v err=%v, want confirmed patch", patch, err)
	}

	if _, err := db.Exec(`UPDATE chat_threads SET is_incognito = 1 WHERE id = ?`, threadID); err != nil {
		t.Fatal(err)
	}
	ovInsertChatRow(t, db, threadID, "u2", "user", "incognito B secret question "+tok, 3)
	ovInsertChatRow(t, db, threadID, "a2", "assistant", "incognito B secret answer BSECRET_"+tok, 4)
	if patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a2")); err != nil || patch == nil {
		t.Fatalf("incognito B AfterTurn patch=%v err=%v", patch, err)
	}

	if _, err := db.Exec(`UPDATE chat_threads SET is_incognito = 0 WHERE id = ?`, threadID); err != nil {
		t.Fatal(err)
	}
	ovInsertChatRow(t, db, threadID, "u3", "user", "turn C user "+tok, 5)
	ovInsertChatRow(t, db, threadID, "a3", "assistant", "turn C assistant "+tok, 6)
	if patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a3")); err != nil || patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("turn C AfterTurn patch=%v err=%v", patch, err)
	}

	active, st := ovActiveMessages(t, rawURL, key, sid)
	if st != http.StatusOK {
		t.Fatalf("direct OV context status=%d", st)
	}
	var joined strings.Builder
	for _, m := range active {
		joined.WriteString(m.text())
		joined.WriteByte('\n')
	}
	if !strings.Contains(joined.String(), "turn A user "+tok) || !strings.Contains(joined.String(), "turn C assistant "+tok) {
		t.Fatalf("OV session missing A or C text: %q", joined.String())
	}
	if strings.Contains(joined.String(), "BSECRET_"+tok) {
		t.Fatalf("incognito turn B text leaked into OV session after next non-incognito turn:\n%s", joined.String())
	}
	if len(active) != 4 {
		t.Fatalf("OV active message count = %d, want 4 (A pair + C pair only)", len(active))
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("AfterTurn called local Embed %d times", embedCalls.Load())
	}
}

func TestOVFixDisabledGapNeverLeaksB(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	for _, mode := range []string{"autoSummarize", "enabled"} {
		t.Run(mode, func(t *testing.T) {
			s, db, _, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
			ovEnsureChatTables(t, db)
			threadID := "thr-toggle-gap-" + ovRandHex(3)
			tok := "tgl" + ovRandHex(4)
			botID := "bot-toggle-" + mode
			s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
			sid := paths.SessionID(botID, threadID)
			trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)
			ovInsertThreadRow(t, db, threadID, false, "")

			ovInsertChatRow(t, db, threadID, "u1", "user", "toggle A user "+tok, 1)
			ovInsertChatRow(t, db, threadID, "a1", "assistant", "toggle A assistant "+tok, 2)
			s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a1"))

			settingsOff := ovBaseSettings(rawURL, key)
			settingsOff[mode] = false
			if err := ovWriteSettings(db, settingsOff); err != nil {
				t.Fatal(err)
			}
			ovInsertChatRow(t, db, threadID, "u2", "user", "toggle-off B user "+tok, 3)
			ovInsertChatRow(t, db, threadID, "a2", "assistant", "TOGGLE_B_SECRET_"+tok, 4)
			s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a2"))

			if err := ovWriteSettings(db, ovBaseSettings(rawURL, key)); err != nil {
				t.Fatal(err)
			}
			ovInsertChatRow(t, db, threadID, "u3", "user", "toggle C user "+tok, 5)
			ovInsertChatRow(t, db, threadID, "a3", "assistant", "toggle C assistant "+tok, 6)
			s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a3"))

			active, httpSt := ovActiveMessages(t, rawURL, key, sid)
			if httpSt != http.StatusOK {
				t.Fatalf("context status=%d", httpSt)
			}
			var joined strings.Builder
			for _, m := range active {
				joined.WriteString(m.text())
				joined.WriteByte('\n')
			}
			if strings.Contains(joined.String(), "TOGGLE_B_SECRET_"+tok) {
				t.Fatalf("%s=false turn B text backfilled into OV after re-enable:\n%s", mode, joined.String())
			}
			if len(active) != 4 || !strings.Contains(joined.String(), "toggle A assistant "+tok) || !strings.Contains(joined.String(), "toggle C assistant "+tok) {
				t.Fatalf("OV active messages after toggle restore = %d texts (%q), want A and C only (4)", len(active), joined.String())
			}
		})
	}
}

func TestOVFixOutOfOrderCompletionCompositeIDAndStreamingTail(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	s, db, _, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	threadID := "thr-ooo-" + ovRandHex(3)
	tok := "ooo" + ovRandHex(4)
	botID := "bot-ooo"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	sid := paths.SessionID(botID, threadID)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)
	ovInsertThreadRow(t, db, threadID, false, "")

	ovInsertChatRow(t, db, threadID, "u1", "user", "first turn user "+tok, 1)
	ovInsertChatRow(t, db, threadID, "a1", "assistant", "first turn answer "+tok, 2)
	ovInsertChatRow(t, db, threadID, "u2", "user", "second turn user "+tok, 3)
	ovInsertChatRow(t, db, threadID, "a2", "assistant", "second turn answer "+tok, 4)
	ovInsertChatRow(t, db, threadID, "u3", "user", "third turn user already persisted "+tok, 5)
	ovInsertChatRow(t, db, threadID, "a3", "assistant", "STREAMING_PARTIAL_"+tok, 6)

	a2Done := make(chan struct{})
	var wg sync.WaitGroup
	var errA2, errA1 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		in := ovTurnInputFromDB(t, db, threadID, threadID+"--a2")
		_, errA2 = s.AfterTurn(ctx, in)
		close(a2Done)
	}()
	go func() {
		defer wg.Done()
		<-a2Done
		in := ovTurnInputFromDB(t, db, threadID, threadID+"--a1")
		_, errA1 = s.AfterTurn(ctx, in)
	}()
	wg.Wait()
	if errA2 != nil || errA1 != nil {
		t.Fatalf("out-of-order AfterTurn errors: %v %v", errA2, errA1)
	}

	active, _ := ovActiveMessages(t, rawURL, key, sid)
	var sb strings.Builder
	for _, m := range active {
		sb.WriteString(m.text())
		sb.WriteByte('\n')
	}
	all := sb.String()
	for _, want := range []string{"first turn user " + tok, "first turn answer " + tok, "second turn user " + tok, "second turn answer " + tok} {
		if strings.Count(all, want) != 1 {
			t.Fatalf("out-of-order OV session missing or duplicated %q (count=%d):\n%s", want, strings.Count(all, want), all)
		}
	}
	for _, notWant := range []string{"third turn user already persisted " + tok, "STREAMING_PARTIAL_" + tok} {
		if strings.Contains(all, notWant) {
			t.Fatalf("older completion prematurely receipted newer turn content %q:\n%s", notWant, all)
		}
	}

	if _, err := db.Exec(`UPDATE chat_messages SET message = ? WHERE id = ?`,
		jsonx.MarshalString(map[string]any{"id": "a3", "role": "assistant", "parts": []any{map[string]any{"type": "text", "text": "FINAL_THIRD_ANSWER_" + tok}}}),
		threadID+"--a3"); err != nil {
		t.Fatal(err)
	}
	patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a3"))
	if err != nil || patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("turn 3 completion AfterTurn patch=%v err=%v", patch, err)
	}
	after3, _ := ovActiveMessages(t, rawURL, key, sid)
	var sb3 strings.Builder
	for _, m := range after3 {
		sb3.WriteString(m.text())
		sb3.WriteByte('\n')
	}
	if !strings.Contains(sb3.String(), "FINAL_THIRD_ANSWER_"+tok) {
		t.Fatalf("turn 3 was never appended after completion (was prematurely receipted):\n%s", sb3.String())
	}
}

func TestOVFixMissingTargetMessageNeverFallsBackToTail(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	s, db, _, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	threadID := "thr-missing-" + ovRandHex(3)
	tok := "mis" + ovRandHex(4)
	botID := "bot-missing"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	sid := paths.SessionID(botID, threadID)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)
	ovInsertThreadRow(t, db, threadID, false, "")
	ovInsertChatRow(t, db, threadID, "u1", "user", "user one "+tok, 1)
	ovInsertChatRow(t, db, threadID, "a1", "assistant", "assistant one "+tok, 2)

	patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--does-not-exist"))
	if err != nil {
		t.Fatalf("missing target AfterTurn err=%v (want nil with no append)", err)
	}
	if patch != nil && patch.Val("memoryExtracted") == true {
		t.Fatalf("missing target marked memoryExtracted=true: %v", patch)
	}
	active, _ := ovActiveMessages(t, rawURL, key, sid)
	if len(active) != 0 {
		t.Fatalf("missing target appended tail messages to OV: %+v", active)
	}
	if n := ovReceiptCountInDB(t, db, sid); n != 0 {
		t.Fatalf("missing target wrote %d receipts, want 0", n)
	}

	if patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--a1")); err != nil || patch == nil {
		t.Fatalf("real target AfterTurn failed: patch=%v err=%v", patch, err)
	}
	active2, _ := ovActiveMessages(t, rawURL, key, sid)
	if len(active2) != 2 {
		t.Fatalf("after real target OV message count = %d, want 2", len(active2))
	}
}

func TestOVFixLostResponseDelayedOriginalNoDuplicate(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	_, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sid := "delay-orig-" + ovRandHex(5)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)

	batch1Received := make(chan struct{})
	releaseOriginal := make(chan struct{})
	originalDelivered := make(chan struct{})
	var seenMu sync.Mutex
	var batchBodies [][]byte

	up := &http.Client{Timeout: 15 * time.Second}
	pxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isBatch := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch")
		seenMu.Lock()
		if isBatch {
			batchBodies = append(batchBodies, append([]byte(nil), body...))
		}
		idx := len(batchBodies)
		seenMu.Unlock()

		if isBatch && idx == 1 {
			close(batch1Received)
			select {
			case <-releaseOriginal:
			case <-time.After(20 * time.Second):
			}
			upReq, _ := http.NewRequestWithContext(context.Background(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
			upReq.Header.Set("X-API-Key", r.Header.Get("X-API-Key"))
			upReq.Header.Set("Content-Type", "application/json")
			resp, err := up.Do(upReq)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			close(originalDelivered)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok","result":{"added":0}}`))
			return
		}

		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		upReq.Header.Set("X-API-Key", r.Header.Get("X-API-Key"))
		upReq.Header.Set("Content-Type", "application/json")
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rb)
	}))
	defer pxSrv.Close()

	countPosts := func() int {
		seenMu.Lock()
		defer seenMu.Unlock()
		return len(batchBodies)
	}

	tok := "deliv" + ovRandHex(4)
	items := make([]ovAppendItem, 3)
	for i := range items {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		items[i] = ovAppendItem{ID: fmt.Sprintf("deliv-src-%d-%s", i, tok), Role: role, Content: fmt.Sprintf("delayed-original marker %d %s", i, tok)}
	}

	dbPath := t.TempDir() + "/delayed.db"
	db1 := ovOpenTestDB(t, dbPath)
	s1, err := buildOVService(db1, pxSrv.URL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	err1 := s1.appendOpenVikingItems(ctx1, sid, items)
	cancel1()
	select {
	case <-batch1Received:
	case <-time.After(2 * time.Second):
		t.Fatal("first batch never reached proxy")
	}
	_ = db1.Close()
	t.Logf("call 1 (client timeout while original held at proxy) err=%v batchPosts=%d", err1, countPosts())

	db2 := ovOpenTestDB(t, dbPath)
	s2, err := buildOVService(db2, pxSrv.URL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 8*time.Second)
	err2 := s2.appendOpenVikingItems(ctx2, sid, items)
	cancel2()
	postsAfterCall2 := countPosts()
	t.Logf("call 2 (flush while original still held at proxy) err=%v batchPosts=%d", err2, postsAfterCall2)
	if postsAfterCall2 > 1 {
		close(releaseOriginal)
		t.Fatalf("client blind-retried while original delivery still in flight: batch POSTs = %d, want <= 1", postsAfterCall2)
	}

	close(releaseOriginal)
	select {
	case <-originalDelivered:
	case <-time.After(10 * time.Second):
		t.Fatal("held original batch never landed on real OV")
	}
	_ = db2.Close()

	db3 := ovOpenTestDB(t, dbPath)
	defer db3.Close()
	s3, err := buildOVService(db3, pxSrv.URL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel3()
	if err := s3.appendOpenVikingItems(ctx3, sid, items); err != nil {
		t.Fatalf("post-delivery reconcile flush failed: %v", err)
	}

	tot, found := ovSessionTotal(t, c, sid)
	if !found || tot != len(items) {
		t.Fatalf("final OV total_message_count = %d (found=%v), want %d (delayed original + retries must land exactly once)", tot, found, len(items))
	}
	sessMsgs := ovReadSessionMessages(t, c, paths, sid)
	var allText strings.Builder
	for _, m := range sessMsgs {
		allText.WriteString(m["text"])
		allText.WriteByte('\n')
	}
	for i := range items {
		marker := fmt.Sprintf("marker %d %s", i, tok)
		if n := strings.Count(allText.String(), marker); n != 1 {
			t.Fatalf("delayed delivery marker %q count = %d, want 1", marker, n)
		}
	}
	idA, _ := c.Identity(ctx3)
	serverTurnIDs, serr := c.SessionTurnIDs(ctx3, sid)
	if serr != nil {
		t.Fatalf("SessionTurnIDs after delivery: %v", serr)
	}
	for _, it := range items {
		wantTurnID := ovExpectedTurnID(pxSrv.URL, idA.AccountID, idA.UserID, it.ID)
		if !serverTurnIDs[wantTurnID] {
			t.Fatalf("server missing expected deterministic turn_id %s for item %s", wantTurnID, it.ID)
		}
	}
}

func TestOVFixDelayedDeliveryConcurrentReleaseExactlyOnce(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	_, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sid := "delay-race-" + ovRandHex(5)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)

	var mu sync.Mutex
	var batchBodies [][]byte
	heldFirst := make(chan struct{})
	releaseHeld := make(chan struct{})
	up := &http.Client{Timeout: 15 * time.Second}

	pxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isBatch := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch")
		if isBatch {
			mu.Lock()
			batchBodies = append(batchBodies, body)
			n := len(batchBodies)
			mu.Unlock()
			if n == 1 {
				close(heldFirst)
				<-releaseHeld
				upReq, _ := http.NewRequestWithContext(context.Background(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
				upReq.Header.Set("X-API-Key", r.Header.Get("X-API-Key"))
				upReq.Header.Set("Content-Type", "application/json")
				resp, err := up.Do(upReq)
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"ok","result":{"added":1}}`))
				return
			}
		}
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		upReq.Header.Set("X-API-Key", r.Header.Get("X-API-Key"))
		upReq.Header.Set("Content-Type", "application/json")
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rb)
	}))
	defer pxSrv.Close()

	tok := "race" + ovRandHex(4)
	xItems := []ovAppendItem{
		{ID: "race-x-1-" + tok, Role: "user", Content: "race X user " + tok},
		{ID: "race-x-2-" + tok, Role: "assistant", Content: "race X assistant " + tok},
	}
	yItems := []ovAppendItem{
		{ID: "race-y-1-" + tok, Role: "user", Content: "race Y new turn " + tok},
	}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 400*time.Millisecond)
	svcA, _, _, _, _ := ovNewTestService(t, pxSrv.URL, key, nil, ovServiceOpts{})
	errFirst := svcA.appendOpenVikingItems(ctx1, sid, xItems)
	cancel1()
	<-heldFirst
	_ = errFirst

	startRace := make(chan struct{})
	releaseOriginalDone := make(chan struct{})
	go func() {
		<-startRace
		close(releaseHeld)
		close(releaseOriginalDone)
	}()

	ctxR, cancelR := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelR()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-startRace
		_ = svcA.appendOpenVikingItems(ctxR, sid, yItems)
	}()
	close(startRace)
	<-releaseOriginalDone
	wg.Wait()

	idInfo, _ := c.Identity(ctxR)
	for i := 0; i < 4; i++ {
		_ = svcA.appendOpenVikingItems(ctxR, sid, nil)
		ids, serr := c.SessionTurnIDs(ctxR, sid)
		if serr == nil {
			allThere := true
			for _, it := range append(append([]ovAppendItem(nil), xItems...), yItems...) {
				tid := ovExpectedTurnID(pxSrv.URL, idInfo.AccountID, idInfo.UserID, it.ID)
				if !ids[tid] {
					allThere = false
				}
			}
			if allThere {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
	}

	tot, found := ovSessionTotal(t, c, sid)
	if !found || tot != 3 {
		t.Fatalf("concurrent delayed-release final OV total = %d (found=%v), want exactly 3 (2 original X + 1 new Y, no duplicate X)", tot, found)
	}
	sessMsgs := ovReadSessionMessages(t, c, paths, sid)
	var sb strings.Builder
	for _, m := range sessMsgs {
		sb.WriteString(m["text"])
		sb.WriteByte('\n')
	}
	for _, marker := range []string{"race X user " + tok, "race X assistant " + tok, "race Y new turn " + tok} {
		if n := strings.Count(sb.String(), marker); n != 1 {
			t.Fatalf("marker %q appears %d times on OV after concurrent delayed release, want 1:\n%s", marker, n, sb.String())
		}
	}
}

func TestOVFixEndpointScopeIsolationTwoInstances(t *testing.T) {
	cA, rawA, keyA, pathsA := liveOVTestEnv(t)
	cB, rawB, keyB, pathsB := liveOVTestEnvB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	var failA atomic.Bool
	failA.Store(true)
	proxyA := newOVForwardProxy(t, rawA, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if failA.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch") {
			ovWriteBlock502(w, "SCOPE_TEST_A_DOWN")
			return true
		}
		return false
	})

	s, db, _, _, _ := ovNewTestService(t, proxyA.srv.URL, keyA, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	botID := "bot-scope-iso"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	threadID := "thr-shared-across-endpoints"
	sid := pathsA.SessionID(botID, threadID)
	if pathsB.SessionID(botID, threadID) != sid {
		t.Fatal("expected identical remote session_id across endpoints for same bot+thread")
	}
	trackOVCleanSession(t, cA, rawA, keyA, pathsA.UserID, sid)
	trackOVCleanSession(t, cB, rawB, keyB, pathsB.UserID, sid)
	ovInsertThreadRow(t, db, threadID, false, "")

	tokA := "epA" + ovRandHex(4)
	ovInsertChatRow(t, db, threadID, "ua", "user", "endpoint A private turn "+tokA, 1)
	ovInsertChatRow(t, db, threadID, "aa", "assistant", "endpoint A private reply "+tokA, 2)
	s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--aa"))

	if actA, _ := ovActiveMessages(t, rawA, keyA, sid); len(actA) != 0 {
		t.Fatalf("precondition failed: OV A stored %d messages while batch fault active, want 0", len(actA))
	}
	if n, _ := ovPendingCountAndBytes(t, db, sid); n == 0 {
		t.Fatalf("precondition failed: endpoint A failure left 0 pending items")
	}

	settingsB := ovBaseSettings(rawB, keyB)
	if err := ovWriteSettings(db, settingsB); err != nil {
		t.Fatal(err)
	}
	tokC := "epC" + ovRandHex(4)
	ovInsertChatRow(t, db, threadID, "uc", "user", "endpoint B turn "+tokC, 3)
	ovInsertChatRow(t, db, threadID, "ac", "assistant", "endpoint B reply "+tokC, 4)
	if patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--ac")); err != nil || patch == nil {
		t.Fatalf("turn on endpoint B AfterTurn patch=%v err=%v", patch, err)
	}

	actB, stB := ovActiveMessages(t, rawB, keyB, sid)
	if stB != http.StatusOK || len(actB) != 2 {
		t.Fatalf("OV B active messages = %d (status=%d), want 2 (only B's own turn)", len(actB), stB)
	}
	var bText strings.Builder
	for _, m := range actB {
		bText.WriteString(m.text())
		bText.WriteByte('\n')
	}
	if strings.Contains(bText.String(), tokA) {
		t.Fatalf("endpoint A pending text leaked to endpoint B session:\n%s", bText.String())
	}
	if !strings.Contains(bText.String(), tokC) {
		t.Fatalf("endpoint B did not receive its own turn text:\n%s", bText.String())
	}

	failA.Store(false)
	settingsADirect := ovBaseSettings(proxyA.srv.URL, keyA)
	if err := ovWriteSettings(db, settingsADirect); err != nil {
		t.Fatal(err)
	}
	tokD := "epD" + ovRandHex(4)
	ovInsertChatRow(t, db, threadID, "ud", "user", "endpoint A second turn "+tokD, 5)
	ovInsertChatRow(t, db, threadID, "ad", "assistant", "endpoint A second reply "+tokD, 6)
	if patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--ad")); err != nil || patch == nil {
		t.Fatalf("turn on endpoint A after switch-back patch=%v err=%v", patch, err)
	}

	actA, _ := ovActiveMessages(t, rawA, keyA, sid)
	var aText strings.Builder
	for _, m := range actA {
		aText.WriteString(m.text())
		aText.WriteByte('\n')
	}
	if strings.Count(aText.String(), tokA) != 2 || !strings.Contains(aText.String(), tokD) {
		t.Fatalf("switching back to A did not deliver A's own preserved pending (%d A-token occurrences, want 2; D present=%v): %q",
			strings.Count(aText.String(), tokA), strings.Contains(aText.String(), tokD), aText.String())
	}
	if strings.Contains(aText.String(), tokC) {
		t.Fatalf("endpoint B turn text was later sent to endpoint A:\n%s", aText.String())
	}
	actB2, _ := ovActiveMessages(t, rawB, keyB, sid)
	if len(actB2) != 2 {
		t.Fatalf("endpoint B session changed after switching back to A: len=%d, want 2", len(actB2))
	}
}

func TestOVFixTurnIDArchivePreflightSurvivesReceiptLoss(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	proxy := newOVForwardProxy(t, rawURL, nil)
	s, db, _, _, _ := ovNewTestService(t, proxy.srv.URL, key, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	botID := "bot-arch-dedup"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	threadID := "thr-arch-" + ovRandHex(3)
	sid := paths.SessionID(botID, threadID)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)
	ovInsertThreadRow(t, db, threadID, false, "")
	tok := "arch" + ovRandHex(4)
	ovInsertChatRow(t, db, threadID, "u1", "user", "archive-dedup user "+tok, 1)
	ovInsertChatRow(t, db, threadID, "a1", "assistant", "archive-dedup assistant "+tok, 2)

	in := ovTurnInputFromDB(t, db, threadID, threadID+"--a1")
	if patch, err := s.AfterTurn(ctx, in); err != nil || patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("initial AfterTurn patch=%v err=%v", patch, err)
	}

	st, commitRes, err := ovRawHTTP(ctx, http.MethodPost, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid)+"/commit", nil, map[string]any{})
	if err != nil || st != http.StatusOK {
		t.Fatalf("test fixture /commit failed: st=%d err=%v body=%v", st, err, commitRes)
	}
	var archiveMsgs []any
	for i := 0; i < 60; i++ {
		ast, ares, aerr := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid)+"/archives/archive_001", nil, nil)
		if aerr == nil && ast == http.StatusOK {
			if res, ok := ares["result"].(map[string]any); ok {
				if ms, ok := res["messages"].([]any); ok && len(ms) >= 2 {
					archiveMsgs = ms
					break
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if len(archiveMsgs) == 0 {
		t.Fatal("archive_001 messages never became readable on real OV")
	}

	idInfo, _ := c.Identity(ctx)
	archBytes, _ := json.Marshal(archiveMsgs)
	var parsedArch []struct {
		TurnID string `json:"turn_id"`
	}
	_ = json.Unmarshal(archBytes, &parsedArch)
	wantTurn1 := ovExpectedTurnID(proxy.srv.URL, idInfo.AccountID, idInfo.UserID, threadID+"--u1")
	wantTurn2 := ovExpectedTurnID(proxy.srv.URL, idInfo.AccountID, idInfo.UserID, threadID+"--a1")
	foundTurnIDs := 0
	for _, m := range parsedArch {
		if m.TurnID == wantTurn1 || m.TurnID == wantTurn2 {
			foundTurnIDs++
		}
	}
	t.Logf("archive_001 parsed turn_id matches for deterministic formula: %d/2", foundTurnIDs)

	totBefore, foundBefore := ovSessionTotal(t, c, sid)
	batchBefore := proxy.countBatchPosts()
	idsBeforeFresh, serr := c.SessionTurnIDs(ctx, sid)
	if serr != nil || !idsBeforeFresh[wantTurn1] || !idsBeforeFresh[wantTurn2] {
		t.Fatalf("SessionTurnIDs must include archived turn_ids before fresh-state turn: found=%v/%v err=%v", idsBeforeFresh[wantTurn1], idsBeforeFresh[wantTurn2], serr)
	}

	freshDB := ovOpenTestDB(t, t.TempDir()+"/fresh-reinstall.db")
	defer freshDB.Close()
	ovEnsureChatTables(t, freshDB)
	if err := ovWriteSettings(freshDB, ovBaseSettings(proxy.srv.URL, key)); err != nil {
		t.Fatal(err)
	}
	ovInsertThreadRow(t, freshDB, threadID, false, "")
	ovInsertChatRow(t, freshDB, threadID, "u1", "user", "archive-dedup user "+tok, 1)
	ovInsertChatRow(t, freshDB, threadID, "a1", "assistant", "archive-dedup assistant "+tok, 2)
	sFresh, err := buildOVService(freshDB, proxy.srv.URL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	sFresh.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	patch, err := sFresh.AfterTurn(ctx, ovTurnInputFromDB(t, freshDB, threadID, threadID+"--a1"))
	if err != nil || patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("fresh-state AfterTurn against archived session patch=%v err=%v", patch, err)
	}

	for _, r := range proxy.snapshot() {
		if strings.Contains(r.Path, "/commit") {
			t.Fatalf("Alma client called /commit through proxy: %s", r.Path)
		}
	}

	totAfter, _ := ovSessionTotal(t, c, sid)
	batchAfter := proxy.countBatchPosts()
	if !foundBefore || totBefore != 2 || totAfter != totBefore || batchAfter != batchBefore {
		t.Fatalf("fresh-state AfterTurn resent archived items: total_message_count %d -> %d (want %d unchanged), batch POSTs %d -> %d (want unchanged)",
			totBefore, totAfter, totBefore, batchBefore, batchAfter)
	}
	if rc := ovReceiptCountInDB(t, freshDB, sid); rc != 2 {
		t.Fatalf("fresh service harvested %d receipts from SessionTurnIDs preflight, want 2", rc)
	}
}

func TestOVFixRecallUnreadyLocalVectorStoreStillRecallsOV(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tok := "unready" + ovRandHex(4)
	uri := paths.ExplicitDirURI() + "unready-" + ovRandHex(4) + ".md"
	if _, err := c.WriteFile(ctx, uri, "Recall while local vector store unready "+tok+" markerUNREADY_OK\n", "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })

	for _, nilEmbed := range []bool{false, true} {
		s, _, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
		s.Ready = func(context.Context) (bool, error) {
			return false, errors.New("local vector store not ready / rebuilding")
		}
		s.Rewrite = nil
		if nilEmbed {
			s.Embed = nil
		}
		reg2 := router.New("")
		s.Register(reg2)
		_ = reg

		res, err := s.retrieve(ctx, retrieveRequest{Message: "unready " + tok, ThreadID: "t-unready"}, func(string, string, []Memory, ...any) {})
		if err != nil {
			t.Fatalf("nilEmbed=%v retrieve in OV mode returned err=%v (must not require local Ready/Embed/Rewrite)", nilEmbed, err)
		}
		if !strings.Contains(res.context, "markerUNREADY_OK") {
			t.Fatalf("nilEmbed=%v OV recall missing OV memory while local store unready: %q", nilEmbed, res.context)
		}

		var events []*jsonx.Object
		s.RunRetrieval(ctx, []byte(`{"message":"unready `+tok+`","threadId":"t-unready"}`), func(o *jsonx.Object) { events = append(events, o) })
		wireRes := ovLastResultEvent(t, events)
		if wctx, _ := wireRes.Val("context").(string); !strings.Contains(wctx, "markerUNREADY_OK") {
			t.Fatalf("nilEmbed=%v RunRetrieval context missing OV memory: %s", nilEmbed, wireRes)
		}
		if embedCalls.Load() != 0 {
			t.Fatalf("OV recall with local store unready called Embed %d times", embedCalls.Load())
		}
	}
}

func TestOVFixRecallSearchOnlyTimeoutAndSelectiveHangs(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	_ = c
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	t.Run("health-succeeds-context-search-hangs", func(t *testing.T) {
		proxy := newOVForwardProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/search/search" {
				var m map[string]any
				_ = json.Unmarshal(body, &m)
				if m["mode"] == "context" {
					<-r.Context().Done()
					return true
				}
			}
			return false
		})
		s, _, _, embedCalls, rewriteCalls := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
			m["openviking"].(map[string]any)["recallTimeoutMs"] = float64(450)
		}, ovServiceOpts{})

		start := time.Now()
		res, err := s.retrieve(ctx, retrieveRequest{Message: "selective context hang query", ThreadID: "t-hang-ctx"}, func(string, string, []Memory, ...any) {})
		elapsed := time.Since(start)
		if err != nil || res.context != "" || len(res.used) != 0 {
			t.Fatalf("context search hang: err=%v context=%q used=%d, want nil err and empty", err, res.context, len(res.used))
		}
		sawHealth200 := false
		sawContextSearch := false
		for _, r := range proxy.snapshot() {
			if r.Path == "/health" && r.Status == http.StatusOK {
				sawHealth200 = true
			}
			if r.Path == "/api/v1/search/search" {
				sawContextSearch = true
			}
		}
		if !sawHealth200 || !sawContextSearch {
			t.Fatalf("selective fault proxy did not see both /health 200 and context search: health200=%v search=%v", sawHealth200, sawContextSearch)
		}
		if elapsed < 300*time.Millisecond || elapsed > 1500*time.Millisecond {
			t.Fatalf("recall with search hang and recallTimeoutMs=450 took %s, want ~450ms bounded window", elapsed)
		}
		if embedCalls.Load() != 0 || rewriteCalls.Load() != 0 {
			t.Fatalf("OV timeout recall used local embed/rewrite: %d/%d", embedCalls.Load(), rewriteCalls.Load())
		}
	})

	t.Run("health-succeeds-tag-lookup-hangs", func(t *testing.T) {
		tok := "taghang" + ovRandHex(4)
		uri := paths.ExplicitDirURI() + "taghang-" + ovRandHex(4) + ".md"
		fut := fmt.Sprint(time.Now().Add(time.Hour).Unix())
		if _, err := c.WriteFile(ctx, uri, "User enjoys sencha green tea in the quiet afternoon for calm focus and ritual "+tok+"\n", "replace", []string{"source=alma", "durability=temporary", "expires_at=" + fut}, true, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = c.DeleteFile(context.Background(), uri, false)
		})

		proxy := newOVForwardProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/search/search" {
				var m map[string]any
				_ = json.Unmarshal(body, &m)
				if m["mode"] == "list" {
					<-r.Context().Done()
					return true
				}
			}
			return false
		})
		s, _, _, embedCalls, _ := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
			m["openviking"].(map[string]any)["recallTimeoutMs"] = float64(500)
			m["maxRetrievedMemories"] = float64(10)
		}, ovServiceOpts{})

		start := time.Now()
		res, err := s.retrieve(ctx, retrieveRequest{Message: "sencha green tea afternoon ritual " + tok, ThreadID: "t-hang-tags"}, func(string, string, []Memory, ...any) {})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("tag hang retrieve err=%v", err)
		}
		sawContext := false
		sawList := false
		for _, r := range proxy.snapshot() {
			if r.Path != "/api/v1/search/search" {
				continue
			}
			if strings.Contains(r.Body, `"context"`) {
				sawContext = true
			}
			if strings.Contains(r.Body, `"list"`) {
				sawList = true
			}
		}
		if !sawContext || !sawList {
			t.Fatalf("tag-lookup hang test never reached both context and tag list searches: context=%v list=%v", sawContext, sawList)
		}
		if elapsed > 1600*time.Millisecond {
			t.Fatalf("tag lookup exceeded recallTimeoutMs=500 budget: elapsed=%s", elapsed)
		}
		if len(res.used) != 0 {
			t.Fatalf("tag lookup failed under budget yet recall returned items without verified tags: %+v", res.used)
		}
		if embedCalls.Load() != 0 {
			t.Fatalf("tag hang recall called Embed %d times", embedCalls.Load())
		}
	})

	t.Run("recall-issues-zero-sweep-and-hung-sweep-never-blocks", func(t *testing.T) {
		tok := "nosweep" + ovRandHex(4)
		uri := paths.ExplicitDirURI() + "nosweep-" + ovRandHex(4) + ".md"
		if _, err := c.WriteFile(ctx, uri, "Recall must not sweep "+tok+" sweepfreeOK\n", "replace", []string{"source=alma"}, true, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })

		var sweepHits atomic.Int32
		sweepStarted := make(chan struct{})
		var startOnce sync.Once
		proxy := newOVForwardProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/search/search" {
				var m map[string]any
				_ = json.Unmarshal(body, &m)
				if m["mode"] == "list" {
					targets, _ := m["target_uri"].([]any)
					isRootList := false
					for _, tu := range targets {
						if s, ok := tu.(string); ok && s == paths.MemoriesRootURI() {
							isRootList = true
						}
					}
					if len(targets) == 0 || isRootList {
						sweepHits.Add(1)
						startOnce.Do(func() { close(sweepStarted) })
						time.Sleep(1500 * time.Millisecond)
						ovWriteBlock502(w, "HUNG_SWEEP_LIST")
						return true
					}
				}
			}
			return false
		})
		s, _, _, embedCalls, _ := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
			m["openviking"].(map[string]any)["recallTimeoutMs"] = float64(400)
		}, ovServiceOpts{})

		start := time.Now()
		res, err := s.retrieve(ctx, retrieveRequest{Message: "nosweep " + tok, ThreadID: "t-nosweep"}, func(string, string, []Memory, ...any) {})
		elapsed := time.Since(start)
		if err != nil || !strings.Contains(res.context, "sweepfreeOK") {
			t.Fatalf("recall with sweep-stalling proxy failed to return private memory: err=%v context=%q", err, res.context)
		}
		if elapsed > time.Second {
			t.Fatalf("recall blocked by sweep work: took %s with recallTimeoutMs=400", elapsed)
		}
		if n := sweepHits.Load(); n != 0 {
			t.Fatalf("recall issued %d sweep HTTP requests, want 0", n)
		}

		sweepCtx, sweepCancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer sweepCancel()
		sweepDone := make(chan struct{})
		go func() {
			defer close(sweepDone)
			_, _ = s.sweepOVTemporaryMemories(sweepCtx, time.Now())
		}()
		select {
		case <-sweepStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("explicit background sweep never started against stalling proxy")
		}
		beforeSecond := sweepHits.Load()
		start2 := time.Now()
		res2, err2 := s.retrieve(ctx, retrieveRequest{Message: "nosweep " + tok, ThreadID: "t-nosweep"}, func(string, string, []Memory, ...any) {})
		elapsed2 := time.Since(start2)
		<-sweepDone
		if err2 != nil || !strings.Contains(res2.context, "sweepfreeOK") {
			t.Fatalf("recall during in-flight hung sweep lost memory: err=%v context=%q", err2, res2.context)
		}
		if elapsed2 > time.Second {
			t.Fatalf("recall blocked by concurrent in-flight hung sweep: elapsed=%s", elapsed2)
		}
		if after := sweepHits.Load(); after != beforeSecond {
			t.Fatalf("recall triggered extra sweep requests while sweep already in flight: %d -> %d", beforeSecond, after)
		}
		if embedCalls.Load() != 0 {
			t.Fatalf("recall with hung sweep called local Embed %d times", embedCalls.Load())
		}
	})
}

func TestOVFixTTLSweepNeverDeletesNewlyPermanentMemory(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	past := fmt.Sprint(time.Now().Add(-time.Hour).Unix())
	uri := paths.ExplicitDirURI() + "ttl-lock-" + ovRandHex(4) + ".md"
	if _, err := c.WriteFile(ctx, uri, "Temporary item promoted to permanent during sweep "+ovRandHex(3), "replace", []string{"source=alma", "durability=temporary", "expires_at=" + past}, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })
	id := memscope.EncodeMemoryID(uri)

	snapshotReady := make(chan struct{})
	releaseSweep := make(chan struct{})
	var holdOnce sync.Once
	up := &http.Client{Timeout: 15 * time.Second}
	pxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isSweepList := false
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/search/search" {
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if m["mode"] == "list" {
				if targets, ok := m["target_uri"].([]any); ok {
					for _, tu := range targets {
						if s, ok := tu.(string); ok && s == paths.MemoriesRootURI() {
							isSweepList = true
						}
					}
				}
			}
		}
		upReq, _ := http.NewRequestWithContext(r.Context(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
		for k, vs := range r.Header {
			if strings.EqualFold(k, "content-length") || strings.EqualFold(k, "connection") {
				continue
			}
			upReq.Header[k] = append([]string(nil), vs...)
		}
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		if isSweepList {
			isHolder := false
			holdOnce.Do(func() { isHolder = true })
			if isHolder {
				close(snapshotReady)
				<-releaseSweep
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rb)
	}))
	defer pxSrv.Close()

	s, _, reg, _, _ := ovNewTestService(t, pxSrv.URL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	sweepResult := make(chan error, 1)
	go func() {
		n, serr := s.sweepOVTemporaryMemories(ctx, time.Now())
		t.Logf("sweep finished deleted=%d err=%v", n, serr)
		sweepResult <- serr
	}()

	select {
	case <-snapshotReady:
	case <-time.After(10 * time.Second):
		t.Fatal("sweep list snapshot never taken")
	}

	st, rawPut, _ := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{
		"metadata": map[string]any{"durability": "permanent"},
	})
	if st != http.StatusOK {
		close(releaseSweep)
		t.Fatalf("concurrent PUT durability permanent failed: status=%d body=%s", st, rawPut)
	}
	close(releaseSweep)
	select {
	case serr := <-sweepResult:
		if serr != nil {
			t.Fatalf("sweep returned error: %v", serr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("sweep did not finish after release")
	}

	_, found, serr := c.StatFile(ctx, uri)
	if serr != nil || !found {
		t.Fatalf("TTL sweep deleted memory that PUT set permanent before sweep finished: found=%v err=%v", found, serr)
	}
}

func TestOVFixPutReadbackFailureNeverOverwritesConcurrentEdit(t *testing.T) {
	c, rawURL, key, _ := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	paths := memscope.Paths{UserID: "alma-test-user"}
	idInfo, _ := c.Identity(ctx)
	paths.UserID = idInfo.UserID
	uri := paths.ExplicitDirURI() + "put-race-" + ovRandHex(4) + ".md"
	if _, err := c.WriteFile(ctx, uri, "seed original content", "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })
	id := memscope.EncodeMemoryID(uri)

	var writeCount atomic.Int32
	var postWriteReads atomic.Int32
	bWritten := make(chan struct{})
	aWriteAcked := make(chan struct{})
	up := &http.Client{Timeout: 15 * time.Second}

	pxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isWrite := r.Method == http.MethodPost && r.URL.Path == "/api/v1/content/write"
		isRead := r.Method == http.MethodGet && r.URL.Path == "/api/v1/content/read"

		if isRead && writeCount.Load() >= 1 {
			rn := postWriteReads.Add(1)
			if rn <= 2 {
				select {
				case <-bWritten:
				case <-time.After(8 * time.Second):
				}
				ovWriteBlock502(w, "READBACK_INJECTED_502")
				return
			}
		}

		upReq, _ := http.NewRequestWithContext(r.Context(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
		for k, vs := range r.Header {
			if strings.EqualFold(k, "content-length") || strings.EqualFold(k, "connection") {
				continue
			}
			upReq.Header[k] = append([]string(nil), vs...)
		}
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		if isWrite {
			wn := writeCount.Add(1)
			if wn == 1 {
				close(aWriteAcked)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rb)
	}))
	defer pxSrv.Close()

	_, _, reg, _, _ := ovNewTestService(t, pxSrv.URL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	type putResult struct {
		st  int
		raw []byte
	}
	aDone := make(chan putResult, 1)
	go func() {
		st, raw, _ := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{"content": "CONTENT_FROM_A"})
		aDone <- putResult{st: st, raw: raw}
	}()

	select {
	case <-aWriteAcked:
	case <-time.After(10 * time.Second):
		close(bWritten)
		t.Fatal("editor A write never acknowledged on real OV")
	}

	bFC, bFound, bErr := c.ReadFile(ctx, uri)
	if bErr != nil || !bFound || bFC.Content != "CONTENT_FROM_A" {
		close(bWritten)
		t.Fatalf("pre-B state unexpected: found=%v content=%q err=%v", bFound, bFC.Content, bErr)
	}
	verB := bFC.TimestampVersion
	if _, err := c.WriteFile(ctx, uri, "CONTENT_FROM_B", "replace", nil, true, &verB); err != nil {
		close(bWritten)
		t.Fatalf("editor B direct OV write failed: %v", err)
	}
	close(bWritten)

	var resA putResult
	select {
	case resA = <-aDone:
	case <-time.After(20 * time.Second):
		t.Fatal("PUT A timed out")
	}

	finalFC, found, err := c.ReadFile(ctx, uri)
	if err != nil || !found {
		t.Fatalf("final ReadFile failed: found=%v err=%v", found, err)
	}
	t.Logf("PUT A status=%d writeCountOnAProxy=%d finalOVContent=%q", resA.st, writeCount.Load(), finalFC.Content)
	if writeCount.Load() != 1 {
		t.Fatalf("editor A wrote content/write %d times after acknowledged write + readback failure, want exactly 1 (never overwrite concurrent edit B)", writeCount.Load())
	}
	if finalFC.Content != "CONTENT_FROM_B" {
		t.Fatalf("editor B's committed content overwritten by editor A stale body: final=%q want %q", finalFC.Content, "CONTENT_FROM_B")
	}
	if resA.st != http.StatusOK && resA.st != http.StatusAccepted && resA.st != http.StatusServiceUnavailable && resA.st != http.StatusBadGateway {
		t.Fatalf("unexpected PUT A status when both readbacks failed: %d body=%s", resA.st, resA.raw)
	}
}

func TestOVFixSingleGetMemoryRoute(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	_, db, reg, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	exec(t, db, `INSERT INTO memories (id, content, metadata, thread_id, message_id, created_at, updated_at, user_id) VALUES ('local-builtin-get', 'LOCAL_ONLY_SECRET_BODY', '{"source":"manual"}', NULL, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', NULL)`)

	st, raw, created := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{"content": "single get OV item content"})
	if st != http.StatusCreated || created == nil {
		t.Fatalf("create OV item status=%d body=%s", st, raw)
	}
	ovID := created.Val("id").(string)
	uri, err := paths.DecodeAllowedMemoryID(ovID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })

	stGet, rawGet, got := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/"+url.PathEscape(ovID), nil)
	if stGet != http.StatusOK || got == nil || got.Val("id") != ovID {
		t.Fatalf("GET /api/memories/<ov_id> status=%d body=%s, want 200 with same ov_ id", stGet, rawGet)
	}
	if cstr, _ := got.Val("content").(string); !strings.Contains(cstr, "single get OV item content") {
		t.Fatalf("GET single OV item content mismatch: %s", rawGet)
	}

	stLocal, rawLocal, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/local-builtin-get", nil)
	if stLocal != http.StatusNotFound {
		t.Fatalf("GET builtin local ID in OV mode status=%d body=%s, want 404 (must never read local SQLite)", stLocal, rawLocal)
	}
	stNonOV, _, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/plain-non-ov-id", nil)
	if stNonOV != http.StatusNotFound {
		t.Fatalf("GET non-ov ID in OV mode status=%d, want 404", stNonOV)
	}
}

func TestOVFixBotAndProjectTagsSearchAndRecall(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	s, db, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, func(m map[string]any) {
		m["maxRetrievedMemories"] = float64(20)
	}, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	exec(t, db, `INSERT INTO workspaces (id, name, is_temporary, is_session, is_worktree, parent_workspace_id) VALUES
		('projA', 'AlphaWorkspace', 0, 0, 0, NULL),
		('projB', 'BetaWorkspace', 0, 0, 0, NULL),
		('wtA', 'AlphaWorktree', 0, 0, 1, 'projA')`)

	botsByThread := map[string]string{"t-botA": "botA", "t-botB": "botB", "t-def": ""}
	s.ThreadBot = func(_ context.Context, tid string) (string, string) { return botsByThread[tid], "" }

	ovInsertThreadRow(t, db, "t-botA", false, "projA")
	ovInsertThreadRow(t, db, "t-botB", false, "projB")
	ovInsertThreadRow(t, db, "t-def", false, "")

	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	qword := "zephyrbot"
	tok := ovRandHex(4)
	mk := func(threadID, marker string) (string, string) {
		st, raw, o := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{
			"content":  qword + " shared query word " + marker + "_" + tok,
			"threadId": threadID,
		})
		if st != http.StatusCreated || o == nil {
			t.Fatalf("create %s failed: %d %s", marker, st, raw)
		}
		id := o.Val("id").(string)
		uri, err := paths.DecodeAllowedMemoryID(id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })
		return id, uri
	}
	idA, uriA := mk("t-botA", "BOT_A_ONLY")
	idB, uriB := mk("t-botB", "BOT_B_ONLY")
	idDef, uriDef := mk("t-def", "DEFAULT_POOL_ONLY")

	allEntries := ovSearchAllOV(t, c, paths)
	eA, okA := ovFindOVEntry(allEntries, uriA)
	eB, okB := ovFindOVEntry(allEntries, uriB)
	eDef, okDef := ovFindOVEntry(allEntries, uriDef)
	if !okA || !okB || !okDef {
		t.Fatalf("seeded items missing in OV list search: %v %v %v", okA, okB, okDef)
	}
	t.Logf("OV tags A=%v B=%v Def=%v", eA.Tags, eB.Tags, eDef.Tags)
	if !containsStr(eA.Tags, "project=projA") || !containsStr(eB.Tags, "project=projB") {
		t.Fatalf("explicit OV create missing project=<id> tag from thread: A=%v B=%v", eA.Tags, eB.Tags)
	}
	if !containsStr(eA.Tags, "bot=botA") || !containsStr(eB.Tags, "bot=botB") {
		t.Fatalf("explicit OV create bot tags wrong: A=%v B=%v", eA.Tags, eB.Tags)
	}

	searchIDs := func(body map[string]any) []string {
		st, raw, o := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/search", body)
		if st != http.StatusOK || o == nil {
			t.Fatalf("search failed: %d %s", st, raw)
		}
		arr, _ := o.Val("results").([]any)
		var ids []string
		for _, item := range arr {
			if ro, ok := jsonx.AsObject(item); ok {
				if id, ok := ro.Val("id").(string); ok {
					ids = append(ids, id)
				}
			}
		}
		return ids
	}

	idsBotB := searchIDs(map[string]any{"query": qword, "botId": "botB", "limit": 20})
	if !containsStr(idsBotB, idB) || containsStr(idsBotB, idA) || containsStr(idsBotB, idDef) {
		t.Fatalf("botId=botB search ids = %v, want only bot B id (%s), never bot A or default", idsBotB, idB)
	}
	idsDefault := searchIDs(map[string]any{"query": qword, "botId": "alma", "limit": 20})
	if !containsStr(idsDefault, idDef) || containsStr(idsDefault, idA) || containsStr(idsDefault, idB) {
		t.Fatalf("botId=alma search ids = %v, want only default untagged id (%s) per builtin rule", idsDefault, idDef)
	}
	idsProjA := searchIDs(map[string]any{"query": qword, "projectId": "projA", "limit": 20})
	if !containsStr(idsProjA, idA) || containsStr(idsProjA, idB) || containsStr(idsProjA, idDef) {
		t.Fatalf("projectId=projA search ids = %v, want only projA item %s", idsProjA, idA)
	}
	idsProjName := searchIDs(map[string]any{"query": qword, "projectId": "AlphaWorkspace", "limit": 20})
	if !containsStr(idsProjName, idA) || containsStr(idsProjName, idB) {
		t.Fatalf("projectId by name AlphaWorkspace ids = %v, want projA item %s only", idsProjName, idA)
	}
	idsWorktree := searchIDs(map[string]any{"query": qword, "projectId": "wtA", "limit": 20})
	if !containsStr(idsWorktree, idA) || containsStr(idsWorktree, idB) {
		t.Fatalf("projectId worktree wtA ids = %v, want parent project projA item %s only", idsWorktree, idA)
	}
	idsUnscoped := searchIDs(map[string]any{"query": qword, "limit": 20})
	if !containsStr(idsUnscoped, idA) || !containsStr(idsUnscoped, idB) {
		t.Fatalf("unscoped search without botId should keep builtin botScoped=false behavior, got %v", idsUnscoped)
	}

	resBotB, err := s.retrieve(ctx, retrieveRequest{Message: qword, ThreadID: "t-botB"}, func(string, string, []Memory, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resBotB.context, "BOT_B_ONLY_"+tok) || strings.Contains(resBotB.context, "BOT_A_ONLY_"+tok) || strings.Contains(resBotB.context, "DEFAULT_POOL_ONLY_"+tok) {
		t.Fatalf("bot B auto recall violated builtin bot scope (bot B present=%v, bot A leaked=%v, default leaked=%v):\n%s",
			strings.Contains(resBotB.context, "BOT_B_ONLY_"+tok),
			strings.Contains(resBotB.context, "BOT_A_ONLY_"+tok),
			strings.Contains(resBotB.context, "DEFAULT_POOL_ONLY_"+tok), resBotB.context)
	}
	resDef, err := s.retrieve(ctx, retrieveRequest{Message: qword, ThreadID: "t-def"}, func(string, string, []Memory, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resDef.context, "DEFAULT_POOL_ONLY_"+tok) || strings.Contains(resDef.context, "BOT_A_ONLY_"+tok) || strings.Contains(resDef.context, "BOT_B_ONLY_"+tok) {
		t.Fatalf("default bot auto recall violated builtin bot scope:\n%s", resDef.context)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("bot/project tests called local Embed %d times", embedCalls.Load())
	}
}

func TestOVFixStatsSourceMappingUnknownExternal(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	_, _, reg, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	manualBefore := func() (float64, float64, float64) {
		st, raw, o := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/stats", nil)
		if st != http.StatusOK || o == nil {
			t.Fatalf("stats status=%d body=%s", st, raw)
		}
		bs, _ := jsonx.AsObject(o.Val("bySource"))
		m, _ := bs.Val("manual").(float64)
		u, _ := bs.Val("unknown").(float64)
		a, _ := bs.Val("auto").(float64)
		return m, u, a
	}
	m0, u0, _ := manualBefore()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	u1URI := paths.ExplicitDirURI() + "ext-untagged-" + ovRandHex(4) + ".md"
	u2URI := paths.ExplicitDirURI() + "ext-other-" + ovRandHex(4) + ".md"
	if _, err := c.WriteFile(ctx, u1URI, "external tool untagged memory", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteFile(ctx, u2URI, "external tool other source tag memory", "replace", []string{"source=other-tool"}, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.DeleteFile(context.Background(), u1URI, false)
		_ = c.DeleteFile(context.Background(), u2URI, false)
	})
	var rows []map[string]any
	for i := 0; i < 20; i++ {
		st, raw, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?limit=1000&offset=0", nil)
		if st == http.StatusOK {
			rows = ovDecodeRows(t, raw)
		}
		foundBoth := false
		ids := ovRowIDs(rows)
		if containsStr(ids, memscope.EncodeMemoryID(u1URI)) && containsStr(ids, memscope.EncodeMemoryID(u2URI)) {
			foundBoth = true
			break
		}
		_ = foundBoth
		time.Sleep(100 * time.Millisecond)
	}

	m1, u1, _ := manualBefore()
	if u1-u0 < 2 {
		t.Fatalf("bySource.unknown delta = %v (want >=2 for untagged and non-Alma source tags)", u1-u0)
	}
	if m1-m0 != 0 {
		t.Fatalf("bySource.manual increased by %v after writing 2 untagged/external memories, want 0", m1-m0)
	}
	wantID1 := memscope.EncodeMemoryID(u1URI)
	foundRow1 := false
	for _, r := range rows {
		if r["id"] == wantID1 {
			foundRow1 = true
			meta, _ := r["metadata"].(map[string]any)
			if meta == nil {
				if mobj, ok := jsonx.AsObject(r["metadata"]); ok {
					if s, ok := mobj.Val("source").(string); !ok || s != "unknown" {
						t.Fatalf("untagged external item metadata.source = %v, want unknown", mobj.Val("source"))
					}
				}
			} else if meta["source"] != "unknown" {
				t.Fatalf("untagged external item metadata.source = %v, want unknown", meta["source"])
			}
		}
	}
	if !foundRow1 {
		t.Fatalf("external untagged item %s not found in OV list rows", wantID1)
	}
}

func TestOVFixNodeCompletionHTTPRouteAndAfterturnOrchestrator(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	t.Setenv("ALMA_NODE_GEN_FINALIZE", "1")

	s, db, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	botID := "bot-node-path"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	threadID := "thr-node-http-" + ovRandHex(3)
	sid := paths.SessionID(botID, threadID)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)
	ovInsertThreadRow(t, db, threadID, false, "")
	tok := "nodepath" + ovRandHex(4)
	ovInsertChatRow(t, db, threadID, "ui-u1", "user", "node-completed user question "+tok, 1)
	ovInsertChatRow(t, db, threadID, "ui-a1", "assistant", "node-completed assistant answer "+tok, 2)

	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	body := map[string]any{"threadId": threadID, "messageId": threadID + "--ui-a1"}
	st, raw, o := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/ov-afterturn", body)
	if st != http.StatusOK || o == nil || o.Val("memoryExtracted") != true {
		t.Fatalf("POST /api/memories/ov-afterturn status=%d body=%s, want 200 {memoryExtracted:true} running Go OV writer", st, raw)
	}
	active, _ := ovActiveMessages(t, rawURL, key, sid)
	if len(active) != 2 {
		t.Fatalf("OV active count after Node-handoff route = %d, want 2", len(active))
	}
	if _, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, threadID, threadID+"--ui-a1")); err != nil {
		t.Fatalf("repeat handoff err: %v", err)
	}
	stRepeat, _, _ := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/ov-afterturn", body)
	activeRepeat, _ := ovActiveMessages(t, rawURL, key, sid)
	if stRepeat != http.StatusOK || len(activeRepeat) != 2 {
		t.Fatalf("repeat Node-handoff duplicated session messages: status=%d active=%d want 2", stRepeat, len(activeRepeat))
	}

	builtinSettings := ovBaseSettings(rawURL, key)
	builtinSettings["source"] = "builtin"
	if err := ovWriteSettings(db, builtinSettings); err != nil {
		t.Fatal(err)
	}
	stB, rawB, _ := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/ov-afterturn", body)
	if stB != http.StatusBadRequest {
		t.Fatalf("ov-afterturn with source=builtin status=%d body=%s, want 400 refusal (never local extraction or defer)", stB, rawB)
	}
	if activeB, _ := ovActiveMessages(t, rawURL, key, sid); len(activeB) != 2 {
		t.Fatalf("non-OV ov-afterturn changed OV session count to %d", len(activeB))
	}
	if err := ovWriteSettings(db, ovBaseSettings(rawURL, key)); err != nil {
		t.Fatal(err)
	}

	regOff := router.New("-memories")
	s.Register(regOff)
	if rt := regOff.Lookup(httptest.NewRequest(http.MethodPost, "/api/memories/ov-afterturn", nil)); rt != nil {
		t.Fatalf("expected -memories kill switch to route ov-afterturn to Node group handling, got Go route")
	}

	ovInsertChatRow(t, db, threadID, "ui-u2", "user", "go-finish user turn2 "+tok, 3)
	ovInsertChatRow(t, db, threadID, "ui-a2", "assistant", "go-finish assistant turn2 "+tok, 4)
	baseIn := ovTurnInputFromDB(t, db, threadID, threadID+"--ui-a2")
	at := &nodebridge.TurnAfterTurn{MessageID: threadID + "--ui-a2", HostZone: "UTC", Steps: []string{afterturn.StepMemory}}

	var nodeCalls, writeCalls atomic.Int32
	wrote := make(chan *jsonx.Object, 1)
	ats := &afterturn.Service{
		Write: func(_ context.Context, _ string, patch *jsonx.Object) (bool, error) {
			writeCalls.Add(1)
			wrote <- patch
			return true, nil
		},
		WriteWith: func(_ context.Context, _ string, build func(current any) (*jsonx.Object, error)) (bool, error) {
			return true, nil
		},
		Node: func(_ context.Context, _ *jsonx.Object) (*jsonx.Object, error) {
			nodeCalls.Add(1)
			return obj("ok", true), nil
		},
		Memory: func(ctx context.Context, tid string, at *nodebridge.TurnAfterTurn) (*jsonx.Object, error) {
			return s.AfterTurn(ctx, TurnMemory{
				ThreadID: tid, MessageID: at.MessageID, HostZone: at.HostZone, TimeSamples: at.TimeSamples,
				Messages: baseIn.Messages,
			})
		},
	}
	ats.Run(threadID, at, []string{afterturn.StepMemory})
	select {
	case patch := <-wrote:
		if patch == nil || patch.Val("memoryExtracted") != true {
			t.Fatalf("afterturn orchestrator wrote unexpected patch: %v", patch)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("afterturn orchestrator never wrote memoryExtracted patch (nodeCalls=%d writes=%d)", nodeCalls.Load(), writeCalls.Load())
	}
	if nodeCalls.Load() != 0 {
		t.Fatalf("afterturn orchestrator woke Node %d times in OV mode, want 0", nodeCalls.Load())
	}
	activeFinal, _ := ovActiveMessages(t, rawURL, key, sid)
	if len(activeFinal) != 4 {
		t.Fatalf("final OV session active count after Go finish turn2 = %d, want 4", len(activeFinal))
	}
	var allFinal strings.Builder
	for _, m := range activeFinal {
		allFinal.WriteString(m.text())
		allFinal.WriteByte('\n')
	}
	if !strings.Contains(allFinal.String(), "go-finish assistant turn2 "+tok) || !strings.Contains(allFinal.String(), "node-completed assistant answer "+tok) {
		t.Fatalf("final OV session missing turn 1 or turn 2 text: %s", allFinal.String())
	}
	var localRows int
	_ = db.QueryRow(`SELECT count(*) FROM memories`).Scan(&localRows)
	if localRows != 0 || embedCalls.Load() != 0 {
		t.Fatalf("OV handoff touched local SQLite memories or Embed: rows=%d embed=%d", localRows, embedCalls.Load())
	}
}

func TestOVFixLocalWriteGuardsRestoreAndActivityPush(t *testing.T) {
	_, rawURL, key, _ := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, db, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	exec(t, db, `INSERT INTO memory_archive (id, original_id, content, metadata, thread_id, message_id, user_id, original_created_at, original_updated_at, archived_at, archived_reason, archived_by, merged_into)
		VALUES ('arc-ov-guard', 'orig-1', 'archived local content', '{"source":"manual"}', NULL, NULL, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z', 'manual', 'user', NULL)`)
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	st, raw, _ := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/archive/arc-ov-guard/restore", map[string]any{})
	if st != http.StatusBadRequest {
		t.Fatalf("OV archive restore status=%d body=%s, want 400 refusal", st, raw)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("OV archive restore called local Embed %d times before refusal, want 0", embedCalls.Load())
	}
	var arcLeft, memRows int
	_ = db.QueryRow(`SELECT count(*) FROM memory_archive WHERE id = 'arc-ov-guard'`).Scan(&arcLeft)
	_ = db.QueryRow(`SELECT count(*) FROM memories`).Scan(&memRows)
	if arcLeft != 1 || memRows != 0 {
		t.Fatalf("OV archive restore touched local tables: archiveLeft=%d memories=%d", arcLeft, memRows)
	}

	pushBody := json.RawMessage(`{"sessionId":"act-s1","model":"openai:gpt-test","candidates":[{"type":"user","content":"activity fact candidate"}]}`)

	t.Run("activity-push-guard-and-builtin-positive-control", func(t *testing.T) {
		sEmbed, _, _, embSpy, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
		var nodeCalls, localEmbedCalls atomic.Int32
		pushOV := sEmbed.ActivityMemoryPush(
			func(context.Context, string) ([]float32, error) {
				localEmbedCalls.Add(1)
				return []float32{0.1, 0.2}, nil
			},
			func(error) bool { return false },
			func(context.Context, json.RawMessage) error {
				nodeCalls.Add(1)
				return nil
			},
		)
		if err := pushOV(ctx, pushBody); err != nil {
			t.Fatalf("OV ActivityMemoryPush returned err=%v, want nil ack with no push", err)
		}
		if nodeCalls.Load() != 0 || localEmbedCalls.Load() != 0 || embSpy.Load() != 0 {
			t.Fatalf("OV ActivityMemoryPush fell back or embedded locally: node=%d localEmbed=%d sEmbed=%d, want all 0",
				nodeCalls.Load(), localEmbedCalls.Load(), embSpy.Load())
		}

		sBuiltin, _, _, _, _ := ovNewTestService(t, rawURL, key, func(m map[string]any) { m["source"] = "builtin" }, ovServiceOpts{})
		var bNode atomic.Int32
		pushB := sBuiltin.ActivityMemoryPush(
			func(context.Context, string) ([]float32, error) { return []float32{0.1}, nil },
			func(error) bool { return false },
			func(context.Context, json.RawMessage) error { bNode.Add(1); return nil },
		)
		_ = pushB(ctx, pushBody)
		if bNode.Load() != 1 {
			t.Fatalf("builtin ActivityMemoryPush positive control expected node bridge call=1, got %d", bNode.Load())
		}
	})
}

func TestOVFixSchemaInitRetryAfterBusyAndStats(t *testing.T) {
	_, rawURL, key, _ := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	t.Run("ddl-retries-after-busy-lock-release", func(t *testing.T) {
		dbPath := t.TempDir() + "/busy.db"
		db := ovOpenTestDB(t, dbPath)
		defer db.Close()
		ovEnsureChatTables(t, db)
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`PRAGMA busy_timeout = 50`); err != nil {
			t.Fatal(err)
		}
		s, err := buildOVService(db, rawURL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
		if err != nil {
			t.Fatal(err)
		}

		db2, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()
		db2.SetMaxOpenConns(1)
		conn2, err := db2.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn2.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			conn2.Close()
			t.Fatalf("BEGIN IMMEDIATE lock holder failed: %v", err)
		}

		errFirst := s.ensureOVTables(db)
		t.Logf("first ensureOVTables under write lock err=%v (expected non-nil)", errFirst)

		if _, err := conn2.ExecContext(ctx, "ROLLBACK"); err != nil {
			conn2.Close()
			t.Fatal(err)
		}
		conn2.Close()

		errRetry := s.ensureOVTables(db)
		if err1Err := errFirst; err1Err == nil && errRetry != nil {
			t.Fatalf("unexpected: first succeeded but retry failed: %v", errRetry)
		}
		if errRetry != nil {
			t.Fatalf("ensureOVTables cached first busy error permanently and never retried DDL after lock release: %v", errRetry)
		}
	})

	t.Run("init-failure-surfaced-in-stats-extraction", func(t *testing.T) {
		dbPath := t.TempDir() + "/busy-stats.db"
		db := ovOpenTestDB(t, dbPath)
		defer db.Close()
		ovEnsureChatTables(t, db)
		ovInsertThreadRow(t, db, "thr-busy-stat", false, "")
		ovInsertChatRow(t, db, "thr-busy-stat", "u1", "user", "busy user question", 1)
		ovInsertChatRow(t, db, "thr-busy-stat", "a1", "assistant", "busy assistant answer", 2)
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`PRAGMA busy_timeout = 50`); err != nil {
			t.Fatal(err)
		}
		s, err := buildOVService(db, rawURL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
		if err != nil {
			t.Fatal(err)
		}
		reg := router.New("")
		s.Register(reg)
		srv := httptest.NewServer(ovHTTPHandler(reg))
		defer srv.Close()

		db2, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()
		db2.SetMaxOpenConns(1)
		conn2, err := db2.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn2.Close()
		if _, err := conn2.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		defer conn2.ExecContext(context.Background(), "ROLLBACK")

		patch, err := s.AfterTurn(ctx, ovTurnInputFromDB(t, db, "thr-busy-stat", "thr-busy-stat--a1"))
		if err != nil || (patch != nil && patch.Val("memoryExtracted") == true) {
			t.Fatalf("AfterTurn during DDL busy marked success or errored: patch=%v err=%v", patch, err)
		}
		st, raw, stats := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/stats", nil)
		if st != http.StatusOK || stats == nil || stats.Val("extraction") == nil {
			t.Fatalf("stats did not surface SQLite table init failure under extraction health: status=%d body=%s", st, raw)
		}
	})
}

func TestOVFixPendingAndCacheBounds(t *testing.T) {
	c, rawURL, key, _ := liveOVTestEnv(t)
	_ = c
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	proxy := newOVForwardProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch") {
			ovWriteBlock502(w, "PENDING_BOUNDS_502")
			return true
		}
		return false
	})
	s, db, _, _, _ := ovNewTestService(t, proxy.srv.URL, key, nil, ovServiceOpts{})
	sid := "bounds-sess-" + ovRandHex(4)

	t.Run("pending-bytes-and-count-capped", func(t *testing.T) {
		bigItems := make([]ovAppendItem, 3)
		bigText := strings.Repeat("x", 100*1024)
		for i := 0; i < 3; i++ {
			bigItems[i] = ovAppendItem{ID: fmt.Sprintf("big-%d-%s", i, sid), Role: "user", Content: bigText + fmt.Sprint(i)}
		}
		_ = s.appendOpenVikingItems(ctx, sid, bigItems)
		n, b := ovPendingCountAndBytes(t, db, sid)
		if n == 0 || b > 256*1024 {
			t.Fatalf("pending queue after 300KB enqueue: items=%d bytes=%d, want 0 < items <= 500 and bytes <= 262144", n, b)
		}

		many := make([]ovAppendItem, 600)
		for i := range many {
			many[i] = ovAppendItem{ID: fmt.Sprintf("tiny-%d-%s", i, sid), Role: "user", Content: fmt.Sprintf("tiny body %d", i)}
		}
		_ = s.appendOpenVikingItems(ctx, sid, many)
		n2, b2 := ovPendingCountAndBytes(t, db, sid)
		if n2 == 0 || n2 > 500 || b2 > 256*1024 {
			t.Fatalf("pending queue after 600 extra items: items=%d bytes=%d, want 0 < items <= 500 and bytes <= 262144", n2, b2)
		}
	})

	t.Run("idle-session-lock-map-bounded", func(t *testing.T) {
		sBare := &Service{}
		for i := 0; i < 300; i++ {
			un := sBare.lockOVSession(fmt.Sprintf("scope-sess-key-%d", i))
			un()
		}
		sBare.ovSessMu.Lock()
		n := len(sBare.ovSessLocks)
		sBare.ovSessMu.Unlock()
		if n > 32 {
			t.Fatalf("idle session mutex map retained %d entries after all locks released, want bounded <= 32", n)
		}
	})
}

func TestOVFixDroppedBeforeServerTimeoutEventuallyLandsOnce(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)

	oldWindow, oldAge := ovUncertainSettleWindow, ovUncertainResendAfter
	ovUncertainSettleWindow = 250 * time.Millisecond
	ovUncertainResendAfter = 200 * time.Millisecond
	t.Cleanup(func() {
		ovUncertainSettleWindow = oldWindow
		ovUncertainResendAfter = oldAge
	})

	sid := "drop-before-" + ovRandHex(5)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)

	var attempts atomic.Int32
	up := &http.Client{Timeout: 15 * time.Second}
	pxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isBatch := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch")
		if isBatch && attempts.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, rawURL+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		upReq.Header.Set("X-API-Key", r.Header.Get("X-API-Key"))
		upReq.Header.Set("Content-Type", "application/json")
		resp, err := up.Do(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rb)
	}))
	defer pxSrv.Close()

	s, _, _, _, _ := ovNewTestService(t, pxSrv.URL, key, nil, ovServiceOpts{})
	tok := "dropb" + ovRandHex(4)
	items := []ovAppendItem{
		{ID: "db-src-1-" + tok, Role: "user", Content: "dropped-before-server user " + tok},
		{ID: "db-src-2-" + tok, Role: "assistant", Content: "dropped-before-server assistant " + tok},
	}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 350*time.Millisecond)
	err1 := s.appendOpenVikingItems(ctx1, sid, items)
	cancel1()
	if err1 == nil {
		t.Fatal("first send should report unconfirmed error after proxy held request until timeout")
	}
	if tot, found := ovSessionTotal(t, c, sid); found && tot != 0 {
		t.Fatalf("precondition: dropped-before-server item already on OV: tot=%d", tot)
	}

	time.Sleep(300 * time.Millisecond)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	if err := s.appendOpenVikingItems(ctx2, sid, items); err != nil {
		t.Fatalf("subsequent flush after settle failed to deliver genuinely dropped items: %v", err)
	}
	tot, found := ovSessionTotal(t, c, sid)
	if !found || tot != 2 {
		t.Fatalf("OV total after retry of dropped-before-server items = %d, want exactly 2", tot)
	}
	sess := ovReadSessionMessages(t, c, paths, sid)
	for _, m := range sess {
		if strings.Count(m["text"], tok) != 1 {
			t.Fatalf("unexpected duplicated content on retry: %q", m["text"])
		}
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected at least 2 batch attempts (1 dropped, 1 delivered), got %d", attempts.Load())
	}
}

func TestOVFixClientCacheBoundedPure(t *testing.T) {
	var m map[ovCacheKey]*ovBackend
	for i := 0; i < 300; i++ {
		k := ovCacheKey{baseURL: fmt.Sprintf("http://127.0.0.1:%d", 20000+i)}
		m = ovPutClientCache(m, k, &ovBackend{scopeKey: fmt.Sprintf("sk-%d", i)})
	}
	if len(m) > ovMaxCachedClients {
		t.Fatalf("ovClients cache grew to %d entries, cap is %d", len(m), ovMaxCachedClients)
	}
}

func TestOVFixTurnStateAgePrunePure(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/prune.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Service{DB: func() *sql.DB { return db }}
	if err := s.ensureOVTables(db); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-ovTurnStateMaxAge).UnixMilli()

	ins := func(scope, id string, ts int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO openviking_v2_turn_state(scope_key, thread_id, message_id, eligible, status, position, updated_at) VALUES (?, 't', ?, 1, 'queued', 1, ?)`, scope, id, ts); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		ins("scope-old", fmt.Sprintf("old-%d", i), cutoff-int64(1000*(i+1)))
	}
	ins("scope-old", "boundary-exact-cutoff", cutoff)
	for i := 0; i < 3; i++ {
		ins("scope-old", fmt.Sprintf("recent-%d", i), cutoff+int64(3600000))
	}
	ins("scope-other", "other-scope-old", cutoff-1000000)

	s.maybePruneOldTurnState(db, now)

	var oldLeft, boundaryLeft, recentLeft, otherLeft int
	if err := db.QueryRow(`SELECT count(*) FROM openviking_v2_turn_state WHERE scope_key='scope-old' AND message_id LIKE 'old-%'`).Scan(&oldLeft); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM openviking_v2_turn_state WHERE message_id = 'boundary-exact-cutoff'`).Scan(&boundaryLeft); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM openviking_v2_turn_state WHERE message_id LIKE 'recent-%'`).Scan(&recentLeft); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM openviking_v2_turn_state WHERE scope_key = 'scope-other'`).Scan(&otherLeft); err != nil {
		t.Fatal(err)
	}
	if oldLeft != 0 || boundaryLeft != 1 || recentLeft != 3 || otherLeft != 0 {
		t.Fatalf("turn_state age prune counts: oldLeft=%d (want 0) boundaryLeft=%d (want 1) recentLeft=%d (want 3) otherOldLeft=%d (want 0, table-wide age cutoff)",
			oldLeft, boundaryLeft, recentLeft, otherLeft)
	}
}
