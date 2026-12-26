package memories

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/afterturn"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/nodebridge"
)

func TestOVSleepRebuildAndRouteFallbackGuards(t *testing.T) {
	_, rawURL, key, _ := liveOVTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s, db, _, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	s.Sleep = &Sleep{svc: s}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/memories/rebuild", nil)
	if err := s.rebuild(rec, req, nil, false); err != nil {
		t.Fatalf("rebuild handler returned err %v, want direct response (never defer to Node local rebuild)", err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("OV rebuild status = %d, want 400", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "openviking") {
		t.Fatalf("rebuild refusal body lacks reason: %s", body)
	}

	if _, err := s.Sleep.RunCycle(ctx, "manual"); err == nil || !strings.Contains(err.Error(), "openviking") {
		t.Fatalf("Sleep.RunCycle in OV mode err = %v, want unsupported openviking error", err)
	}
	if _, err := s.Sleep.Preview(ctx); err == nil || !strings.Contains(err.Error(), "openviking") {
		t.Fatalf("Sleep.Preview in OV mode err = %v, want unsupported openviking error", err)
	}
	s.Sleep.tick(ctx)
	var runs int
	if err := db.QueryRow(`SELECT count(*) FROM memory_sleep_runs`).Scan(&runs); err != nil || runs != 0 {
		t.Fatalf("memory_sleep_runs written in OV mode: count=%d err=%v", runs, err)
	}
}

func TestOVAfterTurnThroughAfterturnServiceNeverWakesNode(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)

	s, _, _, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	botID := "bot-at-svc"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	threadID := "thr-at-svc-" + ovRandHex(3)
	sid := paths.SessionID(botID, threadID)
	cl.trackSession(sid)

	msgs := []TurnMessage{
		ovTurnMsg("su-1", "user", ovTextPart("afterturn service user text")),
		ovTurnMsg("sa-1", "assistant", ovTextPart("afterturn service assistant text")),
	}
	at := &nodebridge.TurnAfterTurn{MessageID: "sa-1", HostZone: "UTC", Steps: []string{afterturn.StepMemory}}

	var nodeCalls atomic.Int32
	wrote := make(chan *jsonx.Object, 4)
	var writeCount atomic.Int32
	ats := &afterturn.Service{
		Write: func(_ context.Context, _ string, patch *jsonx.Object) (bool, error) {
			writeCount.Add(1)
			wrote <- patch
			return true, nil
		},
		WriteWith: func(_ context.Context, _ string, build func(current any) (*jsonx.Object, error)) (bool, error) {
			o, err := build(nil)
			wrote <- o
			return true, err
		},
		Node: func(_ context.Context, _ *jsonx.Object) (*jsonx.Object, error) {
			nodeCalls.Add(1)
			return obj("ok", true), nil
		},
		Memory: func(ctx context.Context, tid string, at *nodebridge.TurnAfterTurn) (*jsonx.Object, error) {
			return s.AfterTurn(ctx, TurnMemory{
				ThreadID: tid, MessageID: at.MessageID, HostZone: at.HostZone, TimeSamples: at.TimeSamples,
				Messages: func(context.Context, string) ([]TurnMessage, error) { return msgs, nil },
			})
		},
	}
	ats.Run(threadID, at, []string{afterturn.StepMemory})
	select {
	case patch := <-wrote:
		if patch == nil || patch.Val("memoryExtracted") != true {
			t.Fatalf("afterturn wrote unexpected patch: %v", patch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("afterturn did not write memoryExtracted patch in time")
	}
	if nodeCalls.Load() != 0 {
		t.Fatalf("afterturn called Node bridge %d times for OV memory step, want 0 (no after-turn-node, no after-turn-write)", nodeCalls.Load())
	}
	if tot, _ := ovSessionTotal(t, c, sid); tot != 2 {
		t.Fatalf("OV session total via afterturn = %d, want 2", tot)
	}

	closedURL := ovClosedLocalURL(t)
	sFail, _, _, _, _ := ovNewTestService(t, closedURL, key, nil, ovServiceOpts{})
	wroteBefore := writeCount.Load()
	atsFail := &afterturn.Service{
		Write: func(_ context.Context, _ string, patch *jsonx.Object) (bool, error) {
			writeCount.Add(1)
			return true, nil
		},
		Node: func(_ context.Context, _ *jsonx.Object) (*jsonx.Object, error) {
			nodeCalls.Add(1)
			return obj("ok", true), nil
		},
		Memory: func(ctx context.Context, tid string, at *nodebridge.TurnAfterTurn) (*jsonx.Object, error) {
			return sFail.AfterTurn(ctx, TurnMemory{
				ThreadID: tid, MessageID: at.MessageID, HostZone: at.HostZone,
				Messages: func(context.Context, string) ([]TurnMessage, error) { return msgs, nil },
			})
		},
	}
	doneFail := make(chan struct{})
	origMemFail := atsFail.Memory
	atsFail.Memory = func(ctx context.Context, tid string, at *nodebridge.TurnAfterTurn) (*jsonx.Object, error) {
		defer close(doneFail)
		return origMemFail(ctx, tid, at)
	}
	atsFail.Run("thr-fail-at", at, []string{afterturn.StepMemory})
	select {
	case <-doneFail:
	case <-time.After(15 * time.Second):
		t.Fatal("afterturn failing OV memory step did not return in time")
	}
	if writeCount.Load() != wroteBefore {
		t.Fatalf("failed OV append caused afterturn to write metadata patch (%d -> %d)", wroteBefore, writeCount.Load())
	}
	if nodeCalls.Load() != 0 {
		t.Fatalf("failed OV append woke Node %d times (must never ErrToNode into local double write)", nodeCalls.Load())
	}
}

func TestOVUpdateVersionConflictRetryAndReadbackRecovery(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fp := newOVFaultProxy(t, rawURL)
	_, _, reg, embedCalls, _ := ovNewTestService(t, fp.srv.URL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	st, raw, created := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{"content": "initial conflict test content"})
	if st != http.StatusCreated {
		t.Fatalf("seed create failed: %d %s", st, raw)
	}
	id := created.Val("id").(string)
	uri, err := paths.DecodeAllowedMemoryID(id)
	if err != nil {
		t.Fatal(err)
	}
	cl.trackFile(uri)

	once := false
	fp.setHook(func(_ int, method, path string, _ []byte) string {
		if method == http.MethodPost && path == "/api/v1/content/write" && !once {
			once = true
			return "block-409"
		}
		return ""
	})
	beforeWrites := countPath(fp.snapshot(), "POST", "/api/v1/content/write")
	st, raw, up := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{"content": "updated after 409 conflict"})
	if st != http.StatusOK || up == nil {
		t.Fatalf("PUT after 409 conflict status = %d body=%s, want 200", st, raw)
	}
	afterWrites := countPath(fp.snapshot(), "POST", "/api/v1/content/write")
	if afterWrites-beforeWrites != 2 {
		t.Fatalf("PUT after 409 made %d content/write POSTs, want 2 (1 conflict + 1 retry)", afterWrites-beforeWrites)
	}
	if cstr, _ := up.Val("content").(string); !strings.Contains(cstr, "updated after 409 conflict") {
		t.Fatalf("PUT response content wrong: %s", raw)
	}
	if fc, _, _ := c.ReadFile(ctx, uri); !strings.Contains(fc.Content, "updated after 409 conflict") {
		t.Fatalf("OV file after conflict retry has content %q", fc.Content)
	}

	fp.setHook(nil)
	var rbMu sync.Mutex
	failNextRead := false
	fp.setHook(func(_ int, method, path string, _ []byte) string {
		rbMu.Lock()
		defer rbMu.Unlock()
		if method == http.MethodPost && path == "/api/v1/content/write" {
			failNextRead = true
			return ""
		}
		if method == http.MethodGet && path == "/api/v1/content/read" && failNextRead {
			failNextRead = false
			return "block-502"
		}
		return ""
	})
	beforeWrites2 := countPath(fp.snapshot(), "POST", "/api/v1/content/write")
	st, raw, up2 := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{"content": "content committed before readback failure"})
	if st != http.StatusOK || up2 == nil {
		t.Fatalf("PUT with readback failure status = %d body=%s, want 200 confirmed state", st, raw)
	}
	if got := countPath(fp.snapshot(), "POST", "/api/v1/content/write") - beforeWrites2; got != 1 {
		t.Fatalf("readback recovery re-wrote content %d times, want 1 acknowledged write", got)
	}
	if fc, _, _ := c.ReadFile(ctx, uri); !strings.Contains(fc.Content, "content committed before readback failure") {
		t.Fatalf("OV file content after readback recovery = %q", fc.Content)
	}
	if cstr, _ := up2.Val("content").(string); !strings.Contains(cstr, "content committed before readback failure") {
		t.Fatalf("PUT returned unconfirmed content: %s", raw)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("PUT conflict/readback recovery called local Embed %d times", embedCalls.Load())
	}
}

func TestOVRecallWireContractParameters(t *testing.T) {
	_, rawURL, key, paths := liveOVTestEnv(t)
	proxy := newOVFaultProxy(t, rawURL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, _, _, embedCalls, _ := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
		ovm := m["openviking"].(map[string]any)
		ovm["recallTokenBudget"] = float64(1234)
		m["maxRetrievedMemories"] = float64(7)
	}, ovServiceOpts{})
	botID := "bot-wire-contract"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }

	var events []*jsonx.Object
	s.RunRetrieval(ctx, []byte(`{"message":"wire contract query","threadId":"twire-123"}`), func(o *jsonx.Object) {
		events = append(events, o)
	})
	ovLastResultEvent(t, events)

	var ctxBody map[string]any
	for _, r := range proxy.snapshot() {
		if r.Method != http.MethodPost || r.Path != "/api/v1/search/search" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(r.Body), &m); err != nil {
			t.Fatal(err)
		}
		if m["mode"] == "context" {
			ctxBody = m
			break
		}
	}
	if ctxBody == nil {
		t.Fatal("no context-mode search request reached OV through proxy")
	}
	if ctxBody["context_type"] != "memory" || ctxBody["query_expansion"] != "off" {
		t.Fatalf("context_type/query_expansion wrong: %v", ctxBody)
	}
	if ctxBody["limit"] != float64(7) || ctxBody["max_tokens"] != float64(1234) {
		t.Fatalf("limit/max_tokens wrong: limit=%v max_tokens=%v", ctxBody["limit"], ctxBody["max_tokens"])
	}
	if ctxBody["session_id"] != paths.SessionID(botID, "twire-123") {
		t.Fatalf("session_id = %v, want paths.SessionID(bot, thread)", ctxBody["session_id"])
	}
	excl, _ := ctxBody["exclude_uris"].([]any)
	hasPeersExcl := false
	for _, x := range excl {
		if x == paths.PeersRootURI() {
			hasPeersExcl = true
		}
	}
	if !hasPeersExcl {
		t.Fatalf("exclude_uris %v missing peers root %s", excl, paths.PeersRootURI())
	}
	if _, has := ctxBody["target_uri"]; has {
		t.Fatalf("context recall sent forbidden target_uri: %v", ctxBody["target_uri"])
	}
	if _, has := ctxBody["level"]; has {
		t.Fatalf("context recall sent list-only level param: %v", ctxBody["level"])
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("wire contract recall called Embed %d times", embedCalls.Load())
	}
}

func TestOVCreateValidationAndExplicitLocation(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	_, _, reg, _, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	for _, body := range []map[string]any{
		{"content": ""},
		{"content": "   \n "},
		{"content": 123},
	} {
		st, raw, o := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", body)
		if st != http.StatusBadRequest || o == nil || o.Val("error") == nil {
			t.Fatalf("invalid create body %v -> status=%d body=%s, want 400 {error}", body, st, raw)
		}
	}

	st, raw, o := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{"content": "Chinese 记忆测试 explicit path " + ovRandHex(3)})
	if st != http.StatusCreated || o == nil {
		t.Fatalf("metadata-less create failed: %d %s", st, raw)
	}
	id := o.Val("id").(string)
	uri, err := paths.DecodeAllowedMemoryID(id)
	if err != nil {
		t.Fatal(err)
	}
	cl.trackFile(uri)
	if !strings.HasPrefix(uri, paths.ExplicitDirURI()) || !strings.HasSuffix(uri, ".md") {
		t.Fatalf("explicit URI = %q, want under %s and .md", uri, paths.ExplicitDirURI())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stt, found, err := c.StatFile(ctx, uri)
	if err != nil || !found || stt.IsDir {
		t.Fatalf("created explicit file StatFile: found=%v isDir=%v err=%v", found, stt.IsDir, err)
	}
}

func countPath(reqs []ovProxiedRequest, method, path string) int {
	n := 0
	for _, r := range reqs {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}
