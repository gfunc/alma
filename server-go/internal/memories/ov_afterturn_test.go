package memories

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/openviking"
)

func ovTextPart(s string) *jsonx.Object { return obj("type", "text", "text", s) }

func ovTurnMsg(id, role string, parts ...any) TurnMessage {
	return TurnMessage{ID: id, Role: role, Parts: parts}
}

func ovTurnInput(threadID, msgID string, msgs []TurnMessage) TurnMemory {
	return TurnMemory{
		ThreadID:  threadID,
		MessageID: msgID,
		HostZone:  "UTC",
		Messages: func(context.Context, string) ([]TurnMessage, error) {
			return msgs, nil
		},
	}
}

func ovSessionTotal(t *testing.T, c *openviking.Client, sid string) (int, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, found, err := c.SessionInfo(ctx, sid)
	if err != nil {
		t.Fatalf("SessionInfo(%s): %v", sid, err)
	}
	if !found {
		return 0, false
	}
	return info.TotalMessageCount, true
}

func ovCountPolicyWrites(reqs []ovProxiedRequest) int {
	n := 0
	for _, r := range reqs {
		p := r.Path
		if r.Method == http.MethodPost && (p == "/api/v1/sessions" || p == "/api/v1/sessions/") {
			n++
		} else if r.Method == http.MethodPatch && strings.HasPrefix(p, "/api/v1/sessions/") && strings.HasSuffix(p, "/config") {
			n++
		}
	}
	return n
}

func TestOVAfterTurnAppendsPlainTextExactlyOnceAndSkipsLocalWork(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	proxy := newOVFaultProxy(t, rawURL)
	s, db, _, embedCalls, _ := ovNewTestService(t, proxy.srv.URL, key, nil, ovServiceOpts{})
	botID := "botU1A"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }

	threadID := "thread-at-" + ovRandHex(3)

	var msgs []TurnMessage
	for i := 0; i < 5; i++ {
		msgs = append(msgs,
			ovTurnMsg(fmt.Sprintf("old-u-%d", i), "user", ovTextPart(fmt.Sprintf("old-history-user-%d", i))),
			ovTurnMsg(fmt.Sprintf("old-a-%d", i), "assistant", ovTextPart(fmt.Sprintf("old-history-assistant-%d", i))),
		)
	}
	msgs = append(msgs,
		ovTurnMsg("sys-1", "system", ovTextPart("SECRET_SYSTEM_PROMPT_ZZZ")),
		ovTurnMsg("tool-1", "tool", ovTextPart("SECRET_TOOL_OUTPUT_RAW_XXX")),
		ovTurnMsg("u-cur", "user", obj("type", "reasoning", "text", "user hidden reasoning"), ovTextPart("current user plain question about tea"), obj("type", "tool-call", "toolCallId", "tc1")),
		ovTurnMsg("a-cur", "assistant",
			ovTextPart("Assistant plain reply about tea"),
			obj("type", "reasoning", "text", "SECRET_ASSISTANT_THINKING_WWW"),
			obj("type", "tool-invocation", "toolInvocation", obj("state", "output-available", "result", "SECRET_TOOL_INVOC_RESULT_VVV")),
		),
	)
	in := ovTurnInput(threadID, "a-cur", msgs)
	sid := paths.SessionID(botID, threadID)
	cl.trackSession(sid)

	patch, err := s.AfterTurn(ctx, in)
	if err != nil {
		t.Fatalf("AfterTurn returned err = %v (must not return ErrToNode or error for OV append)", err)
	}
	if patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("AfterTurn patch = %v, want memoryExtracted true", patch)
	}

	total, found := ovSessionTotal(t, c, sid)
	if !found || total != 2 {
		t.Fatalf("OV session total_message_count = %d (found=%v), want 2 (only current user+assistant turn on first run)", total, found)
	}
	sessMsgs := ovReadSessionMessages(t, c, paths, sid)
	if len(sessMsgs) != 2 || sessMsgs[0]["role"] != "user" || sessMsgs[1]["role"] != "assistant" {
		t.Fatalf("session jsonl messages = %+v, want user then assistant", sessMsgs)
	}
	joined := sessMsgs[0]["text"] + "\n" + sessMsgs[1]["text"]
	if !strings.Contains(joined, "current user plain question about tea") || !strings.Contains(joined, "Assistant plain reply about tea") {
		t.Fatalf("session messages missing plain text: %q", joined)
	}
	for _, forbidden := range []string{"SECRET_SYSTEM_PROMPT_ZZZ", "SECRET_TOOL_OUTPUT_RAW_XXX", "SECRET_ASSISTANT_THINKING_WWW", "SECRET_TOOL_INVOC_RESULT_VVV", "user hidden reasoning", "old-history-user-"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("session append leaked %q in content:\n%s", forbidden, joined)
		}
	}
	var rc int
	if err := db.QueryRow(`SELECT count(*) FROM openviking_appended_messages WHERE session_id = ?`, sid).Scan(&rc); err != nil || rc != 2 {
		t.Fatalf("receipt count after turn 1 = %d (err=%v), want 2", rc, err)
	}
	var localMem int
	_ = db.QueryRow(`SELECT count(*) FROM memories`).Scan(&localMem)
	if localMem != 0 {
		t.Fatalf("local SQLite memories table has %d rows in OV AfterTurn, want 0", localMem)
	}

	batchPostsAfter1 := proxy.countBatchPosts()
	policyWritesAfter1 := ovCountPolicyWrites(proxy.snapshot())
	if _, err := s.AfterTurn(ctx, in); err != nil {
		t.Fatalf("repeat AfterTurn err: %v", err)
	}
	if total2, _ := ovSessionTotal(t, c, sid); total2 != 2 {
		t.Fatalf("repeat AfterTurn duplicated messages: total = %d, want 2", total2)
	}
	if proxy.countBatchPosts() != batchPostsAfter1 {
		t.Fatalf("repeat AfterTurn issued new batch appends: %d -> %d", batchPostsAfter1, proxy.countBatchPosts())
	}

	// Turn 2 appends only the new pair and never re-PATCHes session policy.
	msgs = append(msgs,
		ovTurnMsg("u-t2", "user", ovTextPart("second turn user text")),
		ovTurnMsg("a-t2", "assistant", ovTextPart("second turn assistant text")),
	)
	in2 := ovTurnInput(threadID, "a-t2", msgs)
	if _, err := s.AfterTurn(ctx, in2); err != nil {
		t.Fatalf("turn 2 AfterTurn err: %v", err)
	}
	if total2, _ := ovSessionTotal(t, c, sid); total2 != 4 {
		t.Fatalf("turn 2 total_message_count = %d, want 4", total2)
	}
	if got := ovCountPolicyWrites(proxy.snapshot()); got != policyWritesAfter1 {
		t.Fatalf("turn 2 changed session policy calls: before=%d after=%d (must NOT call EnsureSessionPolicy per turn)", policyWritesAfter1, got)
	}

	// Policy change triggers exactly one EnsureSessionPolicy update.
	stRaw, rawPolicy, _ := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/sessions/"+sid, nil, nil)
	if stRaw != http.StatusOK {
		t.Fatalf("GET session raw status %d", stRaw)
	}
	beforeThresh := ovNestedFloat(t, rawPolicy, "result", "auto_commit_policy", "message_count_threshold")

	settingsNext := ovBaseSettings(proxy.srv.URL, key)
	settingsNext["openviking"].(map[string]any)["commitPolicy"].(map[string]any)["messageCountThreshold"] = float64(800)
	if err := ovWriteSettings(db, settingsNext); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs,
		ovTurnMsg("u-t3", "user", ovTextPart("third turn user text")),
		ovTurnMsg("a-t3", "assistant", ovTextPart("third turn assistant text")),
	)
	if _, err := s.AfterTurn(ctx, ovTurnInput(threadID, "a-t3", msgs)); err != nil {
		t.Fatalf("turn 3 AfterTurn err: %v", err)
	}
	if got := ovCountPolicyWrites(proxy.snapshot()); got <= policyWritesAfter1 {
		t.Fatalf("policy change did not call EnsureSessionPolicy: policyWrites still %d", got)
	}
	_, rawAfterPol, _ := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/sessions/"+sid, nil, nil)
	afterThresh := ovNestedFloat(t, rawAfterPol, "result", "auto_commit_policy", "message_count_threshold")
	if beforeThresh == afterThresh || int(afterThresh) != 800 {
		t.Fatalf("commit policy threshold on OV = %v (before %v), want 800", afterThresh, beforeThresh)
	}
	if total3, _ := ovSessionTotal(t, c, sid); total3 != 6 {
		t.Fatalf("turn 3 total_message_count = %d, want 6", total3)
	}

	for _, r := range proxy.snapshot() {
		if strings.Contains(r.Path, "/commit") {
			t.Fatalf("Alma called forbidden manual /commit endpoint: %s", r.Path)
		}
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("AfterTurn OV path invoked local Embed %d times", embedCalls.Load())
	}
}

func TestOVAfterTurnGatesMatrix(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cases := []struct {
		name      string
		incognito bool
		patch     func(map[string]any)
	}{
		{"incognito", true, nil},
		{"enabled false", false, func(m map[string]any) { m["enabled"] = false }},
		{"autoSummarize false", false, func(m map[string]any) { m["autoSummarize"] = false }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, embedCalls, _ := ovNewTestService(t, rawURL, key, tc.patch, ovServiceOpts{incognito: map[string]bool{"thr-g": tc.incognito}})
			botID := fmt.Sprintf("bot-gate-%d", i)
			s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
			sid := paths.SessionID(botID, "thr-g")
			cl.trackSession(sid)
			msgs := []TurnMessage{
				ovTurnMsg("gu-1", "user", ovTextPart("gate user text")),
				ovTurnMsg("ga-1", "assistant", ovTextPart("gate assistant text")),
			}
			_, err := s.AfterTurn(ctx, ovTurnInput("thr-g", "ga-1", msgs))
			if err != nil {
				t.Fatalf("gated AfterTurn err = %v, want nil", err)
			}
			if tot, found := ovSessionTotal(t, c, sid); found && tot != 0 {
				t.Fatalf("gated AfterTurn appended %d messages to OV session, want 0", tot)
			}
			if embedCalls.Load() != 0 {
				t.Fatalf("gated AfterTurn called Embed %d times", embedCalls.Load())
			}
		})
	}
}

func TestOVAfterTurnConcurrentSameSessionOnce(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	s, _, _, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	botID := "bot-conc"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	threadID := "thread-conc-" + ovRandHex(3)
	sid := paths.SessionID(botID, threadID)
	cl.trackSession(sid)
	msgs := []TurnMessage{
		ovTurnMsg("cu-1", "user", ovTextPart("concurrent user hello")),
		ovTurnMsg("ca-1", "assistant", ovTextPart("concurrent assistant world")),
	}
	in := ovTurnInput(threadID, "ca-1", msgs)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.AfterTurn(ctx, in)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent AfterTurn err: %v", err)
		}
	}
	if tot, _ := ovSessionTotal(t, c, sid); tot != 2 {
		t.Fatalf("concurrent AfterTurn total_message_count = %d, want exactly 2", tot)
	}
}

func TestOVAfterTurnFaultProxyPartialBatch502(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	fp := newOVFaultProxy(t, rawURL)
	s, db, _, _, _ := ovNewTestService(t, fp.srv.URL, key, nil, ovServiceOpts{})

	sid := "fault-part-" + ovRandHex(6)
	cl.trackSession(sid)
	pol := OpenVikingCommitPolicy{MessageCountThreshold: 500, PendingTokenThreshold: 50000, IdleTimeoutSeconds: 1800, MinCommitIntervalSeconds: 1200}
	if err := c.EnsureSessionPolicy(ctx, sid, pol.Map()); err != nil {
		t.Fatalf("pre-create session policy: %v", err)
	}

	tok := ovRandHex(4)
	items := make([]ovAppendItem, 105)
	for i := range items {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		items[i] = ovAppendItem{ID: fmt.Sprintf("p-%d-%s", i, tok), Role: role, Content: fmt.Sprintf("partial-batch marker %d-%s body", i, tok)}
	}

	var hookMu sync.Mutex
	batchSeen := 0
	fp.setHook(func(_ int, method, path string, _ []byte) string {
		if method != http.MethodPost || !strings.HasSuffix(path, "/messages/batch") {
			return ""
		}
		hookMu.Lock()
		defer hookMu.Unlock()
		batchSeen++
		if batchSeen == 2 {
			return "block-502" // server stores only first 100 of 105
		}
		return ""
	})

	err := s.appendOpenVikingItems(ctx, sid, items)
	if err != nil {
		t.Fatalf("appendOpenVikingItems returned err = %v, want nil after partial batch reconciliation and tail retry", err)
	}
	if tot, _ := ovSessionTotal(t, c, sid); tot != 105 {
		t.Fatalf("OV total_message_count after 2nd-batch 502 = %d, want exactly 105", tot)
	}
	if got := fp.countBatchPosts(); got != 3 {
		t.Fatalf("fault proxy saw %d /messages/batch POSTs, want 3 (batch1=100, blocked batch2=5, one tail retry=5)", got)
	}
	sessMsgs := ovReadSessionMessages(t, c, paths, sid)
	if len(sessMsgs) != 105 {
		t.Fatalf("messages.jsonl length = %d, want 105", len(sessMsgs))
	}
	var allText strings.Builder
	for _, m := range sessMsgs {
		allText.WriteString(m["text"])
		allText.WriteByte('\n')
	}
	joined := allText.String()
	for i := 0; i < 105; i++ {
		marker := fmt.Sprintf("marker %d-%s body", i, tok)
		if n := strings.Count(joined, marker); n != 1 {
			t.Fatalf("content marker %q appears %d times on OV, want exactly 1", marker, n)
		}
	}
	var rc int
	if err := db.QueryRow(`SELECT count(*) FROM openviking_appended_messages WHERE session_id = ?`, sid).Scan(&rc); err != nil || rc != 105 {
		t.Fatalf("persisted receipts count = %d (err=%v), want 105", rc, err)
	}
}

func TestOVAfterTurnFaultProxyUncertainTailNoDuplicate(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)

	for _, mode := range []string{"drop-after-forward", "replace-502-after-forward"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()

			fp := newOVFaultProxy(t, rawURL)
			s, db, _, _, _ := ovNewTestService(t, fp.srv.URL, key, nil, ovServiceOpts{})
			sid := "fault-tail-" + ovRandHex(6)
			cl.trackSession(sid)

			tok := ovRandHex(4)
			const N = 6
			items := make([]ovAppendItem, N)
			for i := range items {
				items[i] = ovAppendItem{ID: fmt.Sprintf("t-%d-%s", i, tok), Role: "user", Content: fmt.Sprintf("uncertain-tail item %d token %s", i, tok)}
			}

			var hookMu sync.Mutex
			batchSeen := 0
			fp.setHook(func(_ int, method, path string, _ []byte) string {
				if method != http.MethodPost || !strings.HasSuffix(path, "/messages/batch") {
					return ""
				}
				hookMu.Lock()
				defer hookMu.Unlock()
				batchSeen++
				if batchSeen == 1 {
					return mode // real OV stores all N first
				}
				return ""
			})

			if err := s.appendOpenVikingItems(ctx, sid, items); err != nil {
				t.Fatalf("appendOpenVikingItems with %s returned err = %v, want reconciled nil", mode, err)
			}
			if tot, _ := ovSessionTotal(t, c, sid); tot != N {
				t.Fatalf("OV total_message_count = %d, want %d (zero duplicates)", tot, N)
			}
			if got := fp.countBatchPosts(); got != 1 {
				t.Fatalf("uncertain tail caused %d batch POSTs, want exactly 1 (no blind retry)", got)
			}
			sessMsgs := ovReadSessionMessages(t, c, paths, sid)
			var sb strings.Builder
			for _, m := range sessMsgs {
				sb.WriteString(m["text"])
				sb.WriteByte('\n')
			}
			for i := 0; i < N; i++ {
				marker := fmt.Sprintf("item %d token %s", i, tok)
				if n := strings.Count(sb.String(), marker); n != 1 {
					t.Fatalf("marker %q appears %d times, want 1", marker, n)
				}
			}
			var rc int
			if err := db.QueryRow(`SELECT count(*) FROM openviking_appended_messages WHERE session_id = ?`, sid).Scan(&rc); err != nil || rc != N {
				t.Fatalf("receipts count = %d (err=%v), want %d", rc, err, N)
			}
		})
	}
}

func TestOVAfterTurnReconcileFailureSurvivesRestartWithoutDuplicate(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	fp := newOVFaultProxy(t, rawURL)
	dbPath := t.TempDir() + "/ov-restart.db"

	sid := "fault-rec-" + ovRandHex(6)
	cl.trackSession(sid)

	var phaseMu sync.Mutex
	phase := 0 // 0: drop next batch response after forwarding; 1: fail next SessionInfo GET once; 2: healthy
	fp.setHook(func(_ int, method, path string, _ []byte) string {
		phaseMu.Lock()
		defer phaseMu.Unlock()
		if phase == 0 && method == http.MethodPost && strings.HasSuffix(path, "/messages/batch") {
			phase = 1
			return "drop-after-forward"
		}
		if phase == 1 && method == http.MethodGet && path == "/api/v1/sessions/"+sid {
			phase = 2
			return "block-502"
		}
		return ""
	})

	db1 := ovOpenTestDB(t, dbPath)
	emb1 := &atomic.Int32{}
	s1, err := buildOVService(db1, fp.srv.URL, key, nil, emb1, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}

	tok := ovRandHex(4)
	const N = 3
	items := make([]ovAppendItem, N)
	for i := range items {
		items[i] = ovAppendItem{ID: fmt.Sprintf("r-%d-%s", i, tok), Role: "user", Content: fmt.Sprintf("restart-pending item %d %s", i, tok)}
	}

	err = s1.appendOpenVikingItems(ctx, sid, items)
	if err == nil {
		t.Fatal("appendOpenVikingItems returned nil when response dropped AND SessionInfo reconciliation failed, want non-nil uncertain error and no blind retry")
	}
	if got := fp.countBatchPosts(); got != 1 {
		t.Fatalf("blind retry after failed SessionInfo reconciliation: batch POST count = %d, want 1", got)
	}
	if tot, _ := ovSessionTotal(t, c, sid); tot != N {
		t.Fatalf("real OV already stored %d messages, want %d", tot, N)
	}
	_ = db1.Close() // simulate process crash/restart before local receipts were written

	db2 := ovOpenTestDB(t, dbPath)
	defer db2.Close()
	s2, err := buildOVService(db2, fp.srv.URL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	batchBeforeRecovery := fp.countBatchPosts()
	if err := s2.appendOpenVikingItems(ctx, sid, items); err != nil {
		t.Fatalf("post-restart appendOpenVikingItems reconciliation err = %v, want nil", err)
	}
	if got := fp.countBatchPosts(); got != batchBeforeRecovery {
		t.Fatalf("post-restart recovery resent already-landed items: batch POSTs %d -> %d", batchBeforeRecovery, got)
	}
	if tot, _ := ovSessionTotal(t, c, sid); tot != N {
		t.Fatalf("OV total after restart recovery = %d, want %d (no duplicates)", tot, N)
	}
	var rc int
	if err := db2.QueryRow(`SELECT count(*) FROM openviking_appended_messages WHERE session_id = ?`, sid).Scan(&rc); err != nil || rc != N {
		t.Fatalf("receipts after restart reconciliation = %d (err=%v), want %d", rc, err, N)
	}

	// Cross-restart receipt dedup through public AfterTurn.
	botID := "bot-restart"
	threadID := "thr-restart-" + ovRandHex(3)
	sid2 := paths.SessionID(botID, threadID)
	cl.trackSession(sid2)

	// Fresh db file for clean last_message_id check on second service pair.
	db3Path := t.TempDir() + "/ov-restart2.db"
	dbA := ovOpenTestDB(t, db3Path)
	sA, err := buildOVService(dbA, rawURL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	sA.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	msgs1 := []TurnMessage{
		ovTurnMsg("ru-1", "user", ovTextPart("restart turn one user "+tok)),
		ovTurnMsg("ra-1", "assistant", ovTextPart("restart turn one assistant "+tok)),
	}
	if _, err := sA.AfterTurn(ctx, ovTurnInput(threadID, "ra-1", msgs1)); err != nil {
		t.Fatalf("service A AfterTurn err: %v", err)
	}
	_ = dbA.Close()

	dbB := ovOpenTestDB(t, db3Path)
	defer dbB.Close()
	sB, err := buildOVService(dbB, rawURL, key, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	sB.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	if _, err := sB.AfterTurn(ctx, ovTurnInput(threadID, "ra-1", msgs1)); err != nil {
		t.Fatalf("rebuilt service B AfterTurn err: %v", err)
	}
	if tot, _ := ovSessionTotal(t, c, sid2); tot != 2 {
		t.Fatalf("rebuilt service re-appended already-receipted turn: total = %d, want 2", tot)
	}
	msgs2 := append(append([]TurnMessage(nil), msgs1...),
		ovTurnMsg("ru-2", "user", ovTextPart("restart turn two user "+tok)),
		ovTurnMsg("ra-2", "assistant", ovTextPart("restart turn two assistant "+tok)),
	)
	if _, err := sB.AfterTurn(ctx, ovTurnInput(threadID, "ra-2", msgs2)); err != nil {
		t.Fatalf("service B turn 2 AfterTurn err: %v", err)
	}
	if tot, _ := ovSessionTotal(t, c, sid2); tot != 4 {
		t.Fatalf("service B turn 2 total = %d, want 4", tot)
	}
}

func TestOVAfterTurnHealthAndStatsExtractionField(t *testing.T) {
	closedURL := ovClosedLocalURL(t)
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)

	s, db, reg, embedCalls, _ := ovNewTestService(t, closedURL, "key-for-closed-port", nil, ovServiceOpts{})
	s.ThreadBot = func(context.Context, string) (string, string) { return "bot-health", "" }

	var failMu sync.Mutex
	var failEvents []bool
	s.Failing = func(f *jsonx.Object) {
		failMu.Lock()
		failEvents = append(failEvents, f != nil)
		failMu.Unlock()
	}

	msgs := []TurnMessage{
		ovTurnMsg("hu-1", "user", ovTextPart("health user message")),
		ovTurnMsg("ha-1", "assistant", ovTextPart("health assistant message")),
	}
	for i := 0; i < 3; i++ {
		patch, err := s.AfterTurn(context.Background(), ovTurnInput("thr-health", "ha-1", msgs))
		if err != nil || errors.Is(err, ErrToNode) {
			t.Fatalf("OV AfterTurn on unreachable OV returned err=%v (must handle in Go, never ErrToNode)", err)
		}
		if patch != nil && patch.Val("memoryExtracted") == true {
			t.Fatalf("failed OV append marked message memoryExtracted=true: %s", jsonx.MarshalString(patch))
		}
	}
	failMu.Lock()
	sawFailure := len(failEvents) > 0 && failEvents[0]
	failMu.Unlock()
	if !sawFailure {
		t.Fatalf("Failing hook was not notified on OV session append failure streak: %v", failEvents)
	}

	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()
	st, raw, stats := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/stats", nil)
	if st != http.StatusOK || stats == nil {
		t.Fatalf("stats status = %d body=%s", st, raw)
	}
	exObj, ok := jsonx.AsObject(stats.Val("extraction"))
	if !ok || exObj == nil {
		t.Fatalf("stats.extraction missing while OV session append failing: %s", raw)
	}
	if msg, _ := exObj.Val("error").(string); msg == "" {
		t.Fatalf("stats.extraction.error empty: %s", raw)
	}
	if model, _ := exObj.Val("model").(string); model == "" {
		t.Fatalf("stats.extraction.model empty: %s", raw)
	}

	// Restore healthy OV settings: next successful append clears extraction health and notifies Failing(nil).
	settings := ovBaseSettings(rawURL, key)
	if err := ovWriteSettings(db, settings); err != nil {
		t.Fatal(err)
	}
	threadID := "thr-health-recover"
	sid := paths.SessionID("bot-health", threadID)
	cl.trackSession(sid)
	recMsgs := []TurnMessage{
		ovTurnMsg("hu-2", "user", ovTextPart("recovery user message")),
		ovTurnMsg("ha-2", "assistant", ovTextPart("recovery assistant message")),
	}
	patch, err := s.AfterTurn(context.Background(), ovTurnInput(threadID, "ha-2", recMsgs))
	if err != nil || patch == nil || patch.Val("memoryExtracted") != true {
		t.Fatalf("recovery AfterTurn failed: patch=%v err=%v", patch, err)
	}
	failMu.Lock()
	lastHealthy := len(failEvents) >= 2 && failEvents[len(failEvents)-1] == false
	failMu.Unlock()
	if !lastHealthy {
		t.Fatalf("Failing(nil) recovery was not notified after recovery: %v", failEvents)
	}
	st, raw, stats = ovDoHTTP(t, srv, http.MethodGet, "/api/memories/stats", nil)
	if st != http.StatusOK {
		t.Fatalf("post-recovery stats status = %d", st)
	}
	if stats.Val("extraction") != nil {
		t.Fatalf("stats.extraction still present after healthy append: %s", raw)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("health failure path invoked local Embed %d times", embedCalls.Load())
	}
}

func ovClosedLocalURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

func ovNestedFloat(t *testing.T, m map[string]any, keys ...string) float64 {
	t.Helper()
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("expected object at key %q, got %T (%v)", k, cur, cur)
		}
		cur = mm[k]
	}
	f, ok := cur.(float64)
	if !ok {
		t.Fatalf("expected number at %v, got %T (%v)", keys, cur, cur)
	}
	return f
}
