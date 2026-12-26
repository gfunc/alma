// perf_test.go: the bridge's own overhead. A stub turn answers at once
// (no model): what is measured is from a callback frame leaving the
// gateway's socket to the first stream command (the placeholder) coming
// back — split at the moment /ws/threads took the turn, so the number
// says where it goes — and from the completion leaving /ws/threads to
// the final frame. The first message of a chat also makes its thread
// and mapping, so one warm-up turn is measured apart. The test counts
// the work it timed: a turn, a placeholder and a final frame each.

package wecom

import (
	"database/sql"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"
)

type turnCost struct {
	pushed               time.Time // the callback frame left the gateway
	turned               time.Time // /ws/threads took generate_response
	first, emitted, last time.Time // the placeholder came back; the completion left; the final frame came back
}

func oneTurn(t *testing.T, r *rig, id string) (c turnCost) {
	t.Helper()
	_, c.pushed = r.g.PushAt(t, dm(testOwner, id, "perf "+id))
	r.gen(t)
	c.turned = r.th.Times()[len(r.th.Times())-1]
	frames := r.g.Frames(cmdRespond)
	c.first = frames[len(frames)-1].AtReal
	n := len(frames)
	c.emitted = r.completeAt(t, c.threadID(t, r), "a-"+id, "done "+id)
	waitFor(t, func() bool {
		fs := r.g.Frames(cmdRespond)
		return len(fs) > n && fs[len(fs)-1].Body()["stream"].(map[string]any)["finish"] == true
	}, "the final frame")
	fs := r.g.Frames(cmdRespond)
	c.last = fs[len(fs)-1].AtReal
	return c
}

func (c turnCost) threadID(t *testing.T, r *rig) string {
	t.Helper()
	frames := r.th.Frames("generate_response")
	d, _ := frames[len(frames)-1]["data"].(map[string]any)
	id, _ := d["threadId"].(string)
	if id == "" {
		t.Fatal("generate_response has no threadId")
	}
	return id
}

func spread(xs []time.Duration) (median, p95 time.Duration) {
	sorted := append([]time.Duration{}, xs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[len(sorted)/2], sorted[(len(sorted)*95+99)/100-1]
}

func TestPerfBridgeOverhead(t *testing.T) {
	const n = 50
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.s.perChat = rateLimit{burst: 1 << 30, every: time.Second} // the pacing is not what is measured
	r.start(t)
	oneTurn(t, r, "warm") // the chat's thread and mapping are made here
	costs := make([]turnCost, 0, n)
	for i := 0; i < n; i++ {
		costs = append(costs, oneTurn(t, r, fmt.Sprintf("p%d", i)))
	}
	// The work happened: every turn its thread's turn, its placeholder and
	// its final frame, nothing else on the wire.
	if turns := len(r.th.Frames("generate_response")); turns != n+1 {
		t.Fatalf("%d turns started, want %d", turns, n+1)
	}
	if frames := r.g.Frames(cmdRespond); len(frames) != 2*(n+1) {
		t.Fatalf("%d reply frames, want a placeholder and a final frame per turn (%d)", len(frames), 2*(n+1))
	}
	done := 0
	for _, f := range r.g.Frames(cmdRespond) {
		if f.Body()["stream"].(map[string]any)["finish"] == true {
			done++
		}
	}
	if done != n+1 || r.g.Count(cmdSend) != 0 {
		t.Fatalf("%d finished turns, %d proactive sends; want %d and 0", done, r.g.Count(cmdSend), n+1)
	}
	if st := r.s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s after the run, want connected", st.State)
	}

	bridge := make([]time.Duration, 0, n) // callback out → generate_response taken by /ws/threads
	pump := make([]time.Duration, 0, n)   // … → the placeholder back at the gateway
	first := make([]time.Duration, 0, n)  // both together
	last := make([]time.Duration, 0, n)   // completion out → final frame back
	for _, c := range costs {
		b, f := c.turned.Sub(c.pushed), c.first.Sub(c.pushed)
		bridge, pump, first, last = append(bridge, b), append(pump, f-b), append(first, f), append(last, c.last.Sub(c.emitted))
	}
	bMed, bP95 := spread(bridge)
	pMed, pP95 := spread(pump)
	fMed, fP95 := spread(first)
	lMed, lP95 := spread(last)
	t.Logf("N=%d turns, loopback TCP + WebSocket, stub turn: callback → first stream command median %v P95 %v (of which → generate_response on /ws/threads %v P95 %v, then → placeholder back %v P95 %v); completion → final frame median %v P95 %v",
		n, fMed, fP95, bMed, bP95, pMed, pP95, lMed, lP95)
	if out := os.Getenv("WECOM_PERF_OUT"); out != "" {
		f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "turns=%d race=%v first_median_ms=%.3f first_p95_ms=%.3f first_min_ms=%.3f first_max_ms=%.3f bridge_median_ms=%.3f bridge_p95_ms=%.3f pump_median_ms=%.3f pump_p95_ms=%.3f final_median_ms=%.3f final_p95_ms=%.3f\n",
				n, raceOn, ms(fMed), ms(fP95), ms(minOf(first)), ms(maxOf(first)), ms(bMed), ms(bP95), ms(pMed), ms(pP95), ms(lMed), ms(lP95))
			f.Close()
		}
	}
	// What the bridge's segment is made of, from the same run: the two
	// SQLite reads each turn makes (mapping, thread model), timed on the
	// same database.
	sel := medians(t, r, 50)
	t.Logf("per turn, the two SQLite reads take %v (mapping) + %v (thread model); the rest of the %v is the callback's WebSocket read, the allowlist check, the stream's start, and the WebSocket write to /ws/threads",
		sel[0], sel[1], bMed)
	if out := os.Getenv("WECOM_PERF_OUT"); out != "" {
		if f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintf(f, "turns=%d race=%v sqlite_mapping_select_median_us=%.1f sqlite_model_select_median_us=%.1f\n", n, raceOn, float64(sel[0].Microseconds()), float64(sel[1].Microseconds()))
			f.Close()
		}
	}
	budget := 30 * time.Millisecond
	if raceOn {
		budget *= 5 // the detector's own overhead; the logged run is without it
	}
	if fMed > budget {
		t.Fatalf("callback → first stream command median %v, over the %v budget", fMed, budget)
	}
}

// medians times the two SQLite reads of a dispatch n times each.
func medians(t *testing.T, r *rig, n int) [2]time.Duration {
	t.Helper()
	var a, b []time.Duration
	threadID := r.th.Frames("generate_response")
	d, _ := threadID[len(threadID)-1]["data"].(map[string]any)
	id, _ := d["threadId"].(string)
	for i := 0; i < n; i++ {
		start := time.Now()
		var got string
		if err := r.db.QueryRow(`SELECT thread_id FROM channel_mappings WHERE platform = ? AND external_chat_id = ? AND is_active = 1 ORDER BY updated_at DESC LIMIT 1`, Platform, testOwner).Scan(&got); err != nil {
			t.Fatal(err)
		}
		a = append(a, time.Since(start))
		start = time.Now()
		var model sql.NullString
		if err := r.db.QueryRow(`SELECT model FROM chat_threads WHERE id = ?`, id).Scan(&model); err != nil {
			t.Fatal(err)
		}
		b = append(b, time.Since(start))
	}
	ma, _ := spread(a)
	mb, _ := spread(b)
	return [2]time.Duration{ma, mb}
}

func minOf(xs []time.Duration) time.Duration {
	m := xs[0]
	for _, x := range xs[1:] {
		m = min(m, x)
	}
	return m
}

func maxOf(xs []time.Duration) time.Duration {
	m := xs[0]
	for _, x := range xs[1:] {
		m = max(m, x)
	}
	return m
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
