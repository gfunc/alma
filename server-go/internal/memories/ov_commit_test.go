package memories

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOV is the OpenViking surface the commit path talks to, recording the
// order requests arrive in.
type fakeOV struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []fakeOVReq

	batchFail      atomic.Bool
	commitArchived atomic.Bool // false: /commit answers status "skipped", archived false
	commitDelayNS  atomic.Int64
	commitDone     atomic.Bool // /commit wrote its answer
	commitCanceled atomic.Bool // /commit saw the client go away while it was held
}

type fakeOVReq struct{ method, path, body string }

func newFakeOV(t *testing.T) *fakeOV {
	t.Helper()
	f := &fakeOV{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen = append(f.seen, fakeOVReq{r.Method, r.URL.Path, string(raw)})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		write := func(st int, body string) { w.WriteHeader(st); _, _ = io.WriteString(w, body) }
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		sid := ""
		if len(parts) > 3 {
			sid = parts[3]
		}
		switch {
		case r.URL.Path == "/health":
			write(http.StatusOK, `{"status":"ok","account_id":"acct_fake","user_id":"user_fake"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/commit"):
			if d := time.Duration(f.commitDelayNS.Load()); d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					f.commitCanceled.Store(true)
					return
				}
			}
			f.commitDone.Store(true)
			if !f.commitArchived.Load() {
				write(http.StatusOK, `{"status":"ok","result":{"session_id":"`+sid+`","status":"skipped","task_id":null,"archive_uri":null,"archived":false,"reason":"no_messages"}}`)
				return
			}
			write(http.StatusOK, `{"status":"ok","result":{"session_id":"`+sid+`","status":"accepted","task_id":"task_fake_1","archive_uri":"viking://user/user_fake/sessions/`+sid+`/history/archive_001","archived":true}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch"):
			if f.batchFail.Load() {
				write(http.StatusInternalServerError, `{"status":"error","error":{"code":"INTERNAL","message":"injected"}}`)
				return
			}
			var body struct {
				Messages []json.RawMessage `json:"messages"`
			}
			_ = json.Unmarshal(raw, &body)
			write(http.StatusOK, `{"status":"ok","result":{"added":`+strconv.Itoa(len(body.Messages))+`}}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/context"):
			write(http.StatusOK, `{"status":"ok","result":{"messages":[]}}`)
		case r.URL.Path == "/api/v1/fs/ls":
			write(http.StatusOK, `{"status":"ok","result":[]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/sessions/"):
			write(http.StatusOK, `{"status":"ok","result":{"session_id":"`+sid+`","user":{"account_id":"acct_fake","user_id":"user_fake"},"message_count":0,"total_message_count":0}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions":
			write(http.StatusOK, `{"status":"ok","result":{"session_id":"created"}}`)
		default:
			write(http.StatusNotFound, `{"status":"error","error":{"code":"NOT_FOUND","message":"fake ov has no such route"}}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOV) requests() []fakeOVReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeOVReq(nil), f.seen...)
}

func (f *fakeOV) paths() []string {
	out := make([]string, 0)
	for _, r := range f.requests() {
		out = append(out, r.method+" "+r.path)
	}
	return out
}

// commitFixture is a Service on the fake with OpenViking as the memory
// source. The backend (which asks the fake /health once) is resolved lazily,
// so a test that proves OpenViking is never contacted stays at zero requests.
type commitFixture struct {
	t    *testing.T
	ov   *fakeOV
	s    *Service
	db   *sql.DB
	srv  *httptest.Server
	ctx  context.Context
	once sync.Once
	b    *ovBackend
	bErr error
}

func newCommitFixture(t *testing.T, ov *fakeOV, opts ovServiceOpts) *commitFixture {
	t.Helper()
	s, db, reg, _, _ := ovNewTestService(t, ov.srv.URL, "fake-key", nil, opts)
	ovEnsureChatTables(t, db)
	srv := httptest.NewServer(ovHTTPHandler(reg))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	if err := s.ensureOVTables(db); err != nil {
		t.Fatalf("ensureOVTables: %v", err)
	}
	return &commitFixture{t: t, ov: ov, s: s, db: db, srv: srv, ctx: ctx}
}

func (f *commitFixture) backend() *ovBackend {
	f.once.Do(func() {
		f.b, f.bErr = f.s.ovBackendFor(f.ctx, f.db)
	})
	if f.bErr != nil {
		f.t.Fatalf("ovBackendFor: %v", f.bErr)
	}
	return f.b
}

func (f *commitFixture) session(threadID string) string {
	return f.backend().paths.SessionID("", threadID)
}

func (f *commitFixture) seedPending(threadID string, n int) {
	f.t.Helper()
	sid := f.session(threadID)
	for i := 0; i < n; i++ {
		id := "m" + strconv.Itoa(i+1)
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if _, err := f.db.Exec(`INSERT INTO openviking_v2_pending(scope_key, session_id, message_id, turn_id, role, content, position, uncertain, queued_at, last_attempt_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, 0)`, f.b.scopeKey, sid, id, "turn-"+id, role, "text "+id, i+1); err != nil {
			f.t.Fatalf("seed pending: %v", err)
		}
	}
}

func (f *commitFixture) seedReceipt(threadID string) {
	f.t.Helper()
	if _, err := f.db.Exec(`INSERT INTO openviking_v2_receipts(scope_key, session_id, message_id, turn_id, appended_at) VALUES (?, ?, 'seen', 'turn-seen', 1)`,
		f.backend().scopeKey, f.session(threadID)); err != nil {
		f.t.Fatalf("seed receipt: %v", err)
	}
}

func (f *commitFixture) pendingCount(threadID string) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ?`, f.backend().scopeKey, f.session(threadID)).Scan(&n); err != nil {
		f.t.Fatalf("count pending: %v", err)
	}
	return n
}

func (f *commitFixture) post(threadID string) (int, []byte, map[string]any) {
	f.t.Helper()
	st, raw, _ := ovDoHTTP(f.t, f.srv, http.MethodPost, "/api/memories/openviking/commit", map[string]any{"threadId": threadID})
	var o map[string]any
	_ = json.Unmarshal(raw, &o)
	return st, raw, o
}

func TestOVCommitHTTPFlushesOutboxThenCommits(t *testing.T) {
	ov := newFakeOV(t)
	ov.commitArchived.Store(true)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-commit-flush"
	f.seedPending(threadID, 2)

	st, raw, o := f.post(threadID)
	if st != http.StatusOK {
		t.Fatalf("POST /api/memories/openviking/commit status=%d body=%s, want 200", st, raw)
	}
	sid := f.session(threadID)
	if o["ok"] != true || o["committed"] != true || o["skipped"] != false || o["sessionId"] != sid {
		t.Fatalf("commit body=%s, want ok:true committed:true skipped:false sessionId:%s", raw, sid)
	}
	var batchAt, commitAt = -1, -1
	for i, r := range ov.requests() {
		switch {
		case strings.HasSuffix(r.path, "/messages/batch"):
			batchAt = i
		case r.path == "/api/v1/sessions/"+sid+"/commit":
			commitAt = i
		}
	}
	if batchAt < 0 || commitAt < 0 || batchAt > commitAt {
		t.Fatalf("OpenViking requests=%v, want /messages/batch before /commit of session %s", ov.paths(), sid)
	}
	if got := strings.Count(ov.requests()[batchAt].body, `"role"`); got != 2 {
		t.Fatalf("batch carried %d messages, want the 2 pending rows", got)
	}
	if n := f.pendingCount(threadID); n != 0 {
		t.Fatalf("pending rows after commit=%d, want 0", n)
	}
}

func TestOVCommitHTTPNeverCommitsPastUnsentOutbox(t *testing.T) {
	ov := newFakeOV(t)
	ov.batchFail.Store(true)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-commit-blocked"
	f.seedPending(threadID, 2)

	st, raw, _ := f.post(threadID)
	if st != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502 when the outbox cannot flush", st, raw)
	}
	for _, r := range ov.requests() {
		if strings.HasSuffix(r.path, "/commit") {
			t.Fatalf("/commit reached OpenViking although the outbox flush failed: %v", ov.paths())
		}
	}
	if n := f.pendingCount(threadID); n != 2 {
		t.Fatalf("pending rows after a failed flush=%d, want 2 kept for retry", n)
	}
}

func TestOVCommitHTTPReportsSkippedWithoutError(t *testing.T) {
	ov := newFakeOV(t) // commitArchived false: OpenViking answers "skipped"/"no_messages"
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const sent = "th-commit-sent"
	const fresh = "th-commit-fresh"
	f.seedReceipt(sent)

	st, raw, o := f.post(sent)
	if st != http.StatusOK || o["ok"] != true || o["committed"] != false || o["skipped"] != true || o["sessionId"] != f.session(sent) {
		t.Fatalf("sent thread: status=%d body=%s, want 200 ok:true committed:false skipped:true", st, raw)
	}
	st, raw, o = f.post(fresh)
	if st != http.StatusOK || o["ok"] != true || o["committed"] != false || o["skipped"] != true {
		t.Fatalf("never-sent thread: status=%d body=%s, want 200 ok:true committed:false skipped:true", st, raw)
	}
	commits := 0
	for _, r := range ov.requests() {
		if strings.HasSuffix(r.path, "/commit") {
			commits++
			if !strings.HasSuffix(r.path, "/sessions/"+f.session(sent)+"/commit") {
				t.Fatalf("commit went to %s, want the sent thread's session", r.path)
			}
		}
	}
	if commits != 1 {
		t.Fatalf("OpenViking saw %d commits, want exactly 1 (a thread never sent to is skipped without a request): %v", commits, ov.paths())
	}
}

func TestOVCommitHTTPSkipsWhenSourceIsNotOpenViking(t *testing.T) {
	ov := newFakeOV(t)
	f := newCommitFixture(t, ov, ovServiceOpts{source: "local"})

	st, raw, o := f.post("th-commit-local")
	if st != http.StatusOK || o["ok"] != true || o["committed"] != false || o["skipped"] != true {
		t.Fatalf("status=%d body=%s, want 200 ok:true committed:false skipped:true", st, raw)
	}
	if n := len(ov.requests()); n != 0 {
		t.Fatalf("OpenViking received %d requests with another memory source: %v", n, ov.paths())
	}
}

func TestOVCommitHTTPRejectsBadBodies(t *testing.T) {
	ov := newFakeOV(t)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	for _, body := range []string{`{}`, `{"threadId":""}`, `{"threadId":"   "}`, `{"threadId":123}`, `{"threadId":["a"]}`, `not json`} {
		st, raw, _ := ovDoHTTP(t, f.srv, http.MethodPost, "/api/memories/openviking/commit", body)
		if st != http.StatusBadRequest {
			t.Errorf("body %q: status=%d body=%s, want 400", body, st, raw)
		}
	}
	if n := len(ov.requests()); n != 0 {
		t.Fatalf("OpenViking received %d requests for rejected bodies: %v", n, ov.paths())
	}
}

func TestOVCommitHTTPCommitsTheSessionAfterTurnAppendedTo(t *testing.T) {
	ov := newFakeOV(t)
	ov.commitArchived.Store(true)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-commit-afterturn"
	ovInsertThreadRow(t, f.db, threadID, false, "")
	last := ovInsertChatRow(t, f.db, threadID, "u1", "user", "first question", 1)
	last = ovInsertChatRow(t, f.db, threadID, "a1", "assistant", "first answer", 2)
	if _, err := f.s.AfterTurn(f.ctx, TurnMemory{ThreadID: threadID, MessageID: last, HostZone: "UTC"}); err != nil {
		t.Fatalf("AfterTurn: %v", err)
	}
	var appendedTo string
	for _, r := range ov.requests() {
		if strings.HasSuffix(r.path, "/messages/batch") {
			appendedTo = strings.TrimSuffix(strings.TrimPrefix(r.path, "/api/v1/sessions/"), "/messages/batch")
		}
	}
	if appendedTo == "" {
		t.Fatalf("after-turn appended nothing: %v", ov.paths())
	}

	st, raw, o := f.post(threadID)
	if st != http.StatusOK || o["committed"] != true {
		t.Fatalf("status=%d body=%s, want 200 committed:true", st, raw)
	}
	if o["sessionId"] != appendedTo {
		t.Fatalf("commit session %v differs from the session after-turn appended to (%s): %s", o["sessionId"], appendedTo, raw)
	}
}

func TestOVCommitConcurrentCallsFlushTheOutboxOnce(t *testing.T) {
	ov := newFakeOV(t)
	ov.commitArchived.Store(true)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-commit-concurrent"
	f.seedPending(threadID, 2)

	const callers = 8
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.s.commitOpenViking(f.ctx, threadID)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent commit: %v", err)
		}
	}
	var batches, commits int
	for _, r := range ov.requests() {
		switch {
		case strings.HasSuffix(r.path, "/messages/batch"):
			batches++
			if got := strings.Count(r.body, `"role"`); got != 2 {
				t.Fatalf("batch carried %d messages, want the 2 pending rows once", got)
			}
		case strings.HasSuffix(r.path, "/commit"):
			commits++
		}
	}
	if batches != 1 {
		t.Fatalf("OpenViking saw %d batches for %d concurrent commits, want 1 (the session lock serializes the flush)", batches, callers)
	}
	if commits != callers {
		t.Fatalf("OpenViking saw %d commits, want %d", commits, callers)
	}
	if n := f.pendingCount(threadID); n != 0 {
		t.Fatalf("pending rows=%d, want 0", n)
	}
}

func TestOVCommitConcurrentWithAfterTurnAppendsEverythingOnce(t *testing.T) {
	ov := newFakeOV(t)
	ov.commitArchived.Store(true)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-commit-mixed"
	ovInsertThreadRow(t, f.db, threadID, false, "")
	f.seedReceipt(threadID) // the session is known to OpenViking, so every commit goes through
	const turns = 6
	var lastIDs []string
	for i := 1; i <= turns; i++ {
		ovInsertChatRow(t, f.db, threadID, "u"+strconv.Itoa(i), "user", "question "+strconv.Itoa(i), i*2)
		lastIDs = append(lastIDs, ovInsertChatRow(t, f.db, threadID, "a"+strconv.Itoa(i), "assistant", "answer "+strconv.Itoa(i), i*2+1))
	}
	var wg sync.WaitGroup
	for i, id := range lastIDs {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			patch, err := f.s.AfterTurn(f.ctx, TurnMemory{ThreadID: threadID, MessageID: id, HostZone: "UTC"})
			if err != nil || patch == nil || patch.Val("memoryExtracted") != true {
				t.Errorf("AfterTurn %d: patch=%v err=%v", i+1, patch, err)
			}
		}(i, id)
	}
	const committers = 3
	for i := 0; i < committers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.s.commitOpenViking(f.ctx, threadID); err != nil {
				t.Errorf("commit: %v", err)
			}
		}()
	}
	wg.Wait()

	var messages, commits int
	for _, r := range ov.requests() {
		switch {
		case strings.HasSuffix(r.path, "/messages/batch"):
			messages += strings.Count(r.body, `"role"`)
		case strings.HasSuffix(r.path, "/commit"):
			commits++
		}
	}
	if messages != turns*2 {
		t.Fatalf("OpenViking received %d messages, want %d exactly once each", messages, turns*2)
	}
	if commits != committers {
		t.Fatalf("OpenViking saw %d commits, want %d", commits, committers)
	}
	if n := f.pendingCount(threadID); n != 0 {
		t.Fatalf("pending rows=%d, want 0", n)
	}
}

func TestPreCompactOpenVikingReturnsWithinBudgetAndLetsTheCommitFinish(t *testing.T) {
	ov := newFakeOV(t)
	ov.commitArchived.Store(true)
	ov.commitDelayNS.Store(int64(1500 * time.Millisecond))
	oldWait := ovPreCompactWait
	ovPreCompactWait = 200 * time.Millisecond
	t.Cleanup(func() { ovPreCompactWait = oldWait })
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-precompact-slow"
	f.seedReceipt(threadID)

	start := time.Now()
	f.s.PreCompactOpenViking(threadID)
	if d := time.Since(start); d > ovPreCompactWait+300*time.Millisecond {
		t.Fatalf("PreCompactOpenViking returned after %v, past its %v budget", d, ovPreCompactWait)
	}
	if n := len(ov.requests()); n == 0 {
		t.Fatal("the commit request never left before the hook returned")
	}
	// OpenViking finishes the held commit after the hook has returned, and
	// the wait running out did not cancel it.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !ov.commitDone.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if !ov.commitDone.Load() {
		t.Fatal("the held /commit never completed on OpenViking")
	}
	if ov.commitCanceled.Load() {
		t.Fatal("the hook's wait running out canceled the in-flight commit")
	}
	if n := f.pendingCount(threadID); n != 0 {
		t.Fatalf("pending rows=%d, want 0", n)
	}
}

func TestPreCompactOpenVikingWithFastCommitWaitsForIt(t *testing.T) {
	ov := newFakeOV(t)
	ov.commitArchived.Store(true)
	f := newCommitFixture(t, ov, ovServiceOpts{})
	const threadID = "th-precompact-fast"
	f.seedPending(threadID, 2)

	f.s.PreCompactOpenViking(threadID)
	// Returned with the commit done: /commit was answered before the hook gave the compaction back.
	if !ov.commitDone.Load() {
		t.Fatalf("fast commit not finished when the hook returned; requests=%v", ov.paths())
	}
	if n := f.pendingCount(threadID); n != 0 {
		t.Fatalf("pending rows=%d, want 0", n)
	}
}

func TestPreCompactOpenVikingSkipsOtherMemorySourcesAndFailedFlushes(t *testing.T) {
	ov := newFakeOV(t)
	other := newCommitFixture(t, ov, ovServiceOpts{source: "local"})
	other.s.PreCompactOpenViking("th-precompact-local")
	if n := len(ov.requests()); n != 0 {
		t.Fatalf("OpenViking received %d requests with another memory source: %v", n, ov.paths())
	}

	ov.batchFail.Store(true)
	ovc := newCommitFixture(t, ov, ovServiceOpts{})
	ovc.seedPending("th-precompact-blocked", 2)
	start := time.Now()
	ovc.s.PreCompactOpenViking("th-precompact-blocked")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("a failed flush held the hook for %v", d)
	}
	for _, r := range ov.requests() {
		if strings.HasSuffix(r.path, "/commit") {
			t.Fatalf("/commit reached OpenViking although the flush failed: %v", ov.paths())
		}
	}
	if n := ovc.pendingCount("th-precompact-blocked"); n != 2 {
		t.Fatalf("pending rows after a failed flush=%d, want 2 kept", n)
	}
}
