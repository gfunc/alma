package turns

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/alma/server-go/ai"
	"github.com/yetone/alma/server-go/internal/compaction"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/nodebridge"
)

// recorder is the order a test's hooks ran in.
type recorder struct {
	mu    sync.Mutex
	order []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.order = append(r.order, s)
	r.mu.Unlock()
}

func (r *recorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

// compactRecorderRunner is TestG454ManualCompact's runner with PreCompact and
// PersistCompaction recording into one order.
func compactRecorderRunner(rec *recorder, preCompact func(string)) *Runner {
	db := new(sql.DB)
	return &Runner{
		Threads: &recThreads{},
		DB:      func() *sql.DB { return db },
		NodeSummary: func(context.Context, string, string, string, string, string) (string, error) {
			return "## Summary\nthe gist", nil
		},
		PreCompact: preCompact,
		PersistCompaction: func(_ context.Context, _ *sql.DB, body []byte) ([]string, error) {
			rec.add("persist " + compactionWriteThread(body))
			return []string{"clue"}, nil
		},
		PresendPersisted: func(_ context.Context, threadID, indicatorID string, compacted, clues []string) {
			rec.add("presend-persisted " + threadID)
		},
	}
}

// compactionWriteThread is the thread a PersistCompaction body names.
func compactionWriteThread(body []byte) string {
	v, err := jsonx.Parse(body)
	if err != nil {
		return "?"
	}
	o, _ := jsonx.AsObject(v)
	if o == nil {
		return "?"
	}
	t, _ := o.Val("threadId").(string)
	return t
}

// PreCompact runs once per compaction, before its marks are written and with
// the thread it compacts; a runner without one compacts as before.
func TestManualCompactRunsPreCompactBeforePersist(t *testing.T) {
	t.Setenv("ALMA_NODE_COMPACT_MANUAL", "")
	t.Setenv("ALMA_NODE_COMPACT", "")
	t.Setenv("ALMA_NODE_COMPACT_CALLBACK", "")
	rec := &recorder{}
	r := compactRecorderRunner(rec, func(threadID string) { rec.add("pre-compact " + threadID) })
	plan, why := r.PlanManualCompact("t1", g454Input(t))
	if plan == nil {
		t.Fatalf("not planned: %s", why)
	}
	status, out := plan.Run(context.Background())
	if status != 200 || out.Val("success") != true {
		t.Fatalf("run: %d %s", status, jsonx.MarshalString(out))
	}
	want := []string{"pre-compact t1", "persist t1", "presend-persisted t1"}
	if got := rec.snapshot(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestManualCompactWithoutPreCompactIsUnchanged(t *testing.T) {
	t.Setenv("ALMA_NODE_COMPACT_MANUAL", "")
	t.Setenv("ALMA_NODE_COMPACT", "")
	t.Setenv("ALMA_NODE_COMPACT_CALLBACK", "")
	rec := &recorder{}
	r := compactRecorderRunner(rec, nil)
	plan, why := r.PlanManualCompact("t2", g454Input(t))
	if plan == nil {
		t.Fatalf("not planned: %s", why)
	}
	status, out := plan.Run(context.Background())
	if status != 200 || out.Val("success") != true {
		t.Fatalf("run: %d %s", status, jsonx.MarshalString(out))
	}
	want := []string{"persist t2", "presend-persisted t2"}
	if got := rec.snapshot(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// The Node-driven manual compaction (Node asks Go for the summary, then
// persists itself) never reaches persistCompaction, so it tells PreCompact
// as soon as it takes the call, before it knows whether Go can summarize.
func TestServeCompactManualRunsPreCompactBeforePlanning(t *testing.T) {
	t.Setenv("ALMA_NODE_COMPACT_MANUAL", "")
	t.Setenv("ALMA_NODE_COMPACT", "")
	rec := &recorder{}
	r := &Runner{PreCompact: func(threadID string) { rec.add("pre-compact " + threadID) }}
	w := httptest.NewRecorder()
	r.ServeCompactManual(w, httptest.NewRequest("POST", CompactManualPath, strings.NewReader(`{"threadId":"tn","input":{}}`)))
	if got := w.Body.String(); got != `{"node":true}` {
		t.Fatalf("an empty runner must still hand the summary back: %q", got)
	}
	if got := rec.snapshot(); strings.Join(got, "|") != "pre-compact tn" {
		t.Fatalf("hooks %v, want PreCompact(\"tn\") once", got)
	}

	t.Setenv("ALMA_NODE_COMPACT_MANUAL", "1")
	w = httptest.NewRecorder()
	r.ServeCompactManual(w, httptest.NewRequest("POST", CompactManualPath, strings.NewReader(`{"threadId":"tk","input":{}}`)))
	for _, body := range []string{`{"input":{}}`, `{`} {
		w = httptest.NewRecorder()
		r.ServeCompactManual(w, httptest.NewRequest("POST", CompactManualPath, strings.NewReader(body)))
	}
	if got := rec.snapshot(); strings.Join(got, "|") != "pre-compact tn" {
		t.Fatalf("a refused call (kill switch, no thread, bad body) must not run PreCompact: %v", got)
	}
}

func TestBridgePersistedMidTurnCompactionRunsPreCompact(t *testing.T) {
	t.Setenv("ALMA_NODE_COMPACT_APPLY", "0")
	t.Setenv("ALMA_NODE_COMPACT", "")
	fb := &fakeCompactBridge{}
	rec := &recorder{}
	c := &midTurnCompaction{
		bridge:   fb,
		turnID:   "t-bridge",
		threadID: "t-bridge",
		nodeLess: false,
		gate:     &compactGate{contextWindow: 100000, threshold: 80},
		summarize: func(_ context.Context, _ compaction.Request) (string, error) {
			return "## Summary\ngist", nil
		},
		apply: &compactApply{
			threads:               &recThreads{},
			threadID:              "t-bridge",
			turnHistoryModelCount: 10,
			keepRecent:            2,
			uiMessages:            json.RawMessage(`[{"id":"m1"},{"id":"m2"},{"id":"m3"}]`),
		},
		preCompact: func(threadID string) { rec.add("pre-compact " + threadID) },
	}
	fb.answers = append(fb.answers, func(r nodebridge.TurnCompactRequest) *nodebridge.TurnCompactResponse {
		if r.Apply == nil || r.Apply.Persist == nil {
			t.Errorf("expected Node-persisted compaction (Apply.Persist set), got %+v", r.Apply)
		}
		rec.add("bridge-persist " + r.TurnID)
		return &nodebridge.TurnCompactResponse{Kind: "compacted", State: r.State}
	})
	msgs := []ai.ModelMessage{
		{Role: "user", Parts: []ai.ModelPart{{Type: "text", Text: "first objective"}}},
		{Role: "assistant", Parts: []ai.ModelPart{{Type: "text", Text: "a1"}}},
		{Role: "user", Parts: []ai.ModelPart{{Type: "text", Text: "next request"}}},
		{Role: "assistant", Parts: []ai.ModelPart{{Type: "text", Text: "a2"}}},
		{Role: "user", Parts: []ai.ModelPart{{Type: "text", Text: "latest"}}},
	}
	v := gateVerdict{known: true, compact: true, measured: 900, current: 950}
	_, _, handled := c.applyInGo(context.Background(), ai.PrepareStepOptions{StepNumber: 1}, nodebridge.TurnCompactInput{}, msgs, nil, v, 0, false, nil)
	if !handled {
		t.Fatalf("applyInGo did not handle compaction; order=%v", rec.snapshot())
	}
	got := rec.snapshot()
	want := "pre-compact t-bridge"
	if len(got) == 0 || got[0] != want {
		t.Fatalf("order %v, want pre-compact %s before bridge persist", got, "t-bridge")
	}
}

func TestPersistLiveCompactionRunsPreCompactBeforeWrite(t *testing.T) {
	rec := &recorder{}
	r := &Runner{
		PreCompact: func(threadID string) { rec.add("pre-compact " + threadID) },
		PersistLiveCompaction: func(_ context.Context, w LiveCompactionWrite) bool {
			rec.add("persist-live " + w.ThreadID)
			return true
		},
	}
	tn := &turn{r: r, p: &nodebridge.TurnPrepareResponse{ThreadID: "t-live", TurnStartedAtMs: 1000}}
	tn.persistLiveCompaction(context.Background(), json.RawMessage(`{"summary":"sum","originalTokens":100,"compactedTokens":40}`), "b1", false)
	got := rec.snapshot()
	want := []string{"pre-compact t-live", "persist-live t-live"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("live persist order %v, want %v", got, want)
	}
}
