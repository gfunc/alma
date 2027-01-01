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
	pushed  time.Time // callback frame left gateway
	turned  time.Time // /ws/threads took this turn's generate_response
	first   time.Time // first stream command (finish:false) on this callback req_id
	ready   time.Time // assistant content ready at harness (excludes model think time)
	emitted time.Time // completion emitted to /ws/threads
	last    time.Time // final finish:true stream frame on this callback req_id
}

func streamFrameFlags(f GWFrame) (isStream bool, finish bool) {
	s, ok := f.Body()["stream"].(map[string]any)
	if !ok {
		return false, false
	}
	b, _ := s["finish"].(bool)
	return true, b
}

func oneTurn(t *testing.T, r *rig, id string) (c turnCost) {
	t.Helper()
	beforeGens := len(r.th.Frames("generate_response"))
	reqID, pushed := r.g.PushAt(t, dm(testOwner, id, "perf "+id))
	c.pushed = pushed

	waitFor(t, func() bool { return len(r.th.Frames("generate_response")) > beforeGens }, "this turn's generate_response")
	c.turned = r.th.Times()[beforeGens]

	waitFor(t, func() bool {
		for _, f := range r.g.Frames(cmdRespond) {
			if f.F.Headers.ReqID != reqID {
				continue
			}
			if ok, fin := streamFrameFlags(f); ok && !fin {
				c.first = f.AtReal
				return true
			}
		}
		return false
	}, "first stream command on callback req_id "+reqID)

	threadID := r.threadID(t, mustGenData(r, beforeGens))
	c.ready = time.Now()
	c.emitted = r.completeAt(t, threadID, "a-"+id, "done "+id)

	waitFor(t, func() bool {
		for _, f := range r.g.Frames(cmdRespond) {
			if f.F.Headers.ReqID != reqID {
				continue
			}
			if ok, fin := streamFrameFlags(f); ok && fin {
				c.last = f.AtReal
				return true
			}
		}
		return false
	}, "final finish:true stream frame on callback req_id "+reqID)
	return c
}

func mustGenData(r *rig, idx int) map[string]any {
	frames := r.th.Frames("generate_response")
	d, _ := frames[idx]["data"].(map[string]any)
	return d
}

func spread(xs []time.Duration) (median, p95 time.Duration) {
	sorted := append([]time.Duration{}, xs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[len(sorted)/2], sorted[(len(sorted)*95+99)/100-1]
}

func TestPerfBridgeOverhead(t *testing.T) {
	const n = 50
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.s.perChat = rateLimit{perMin: 1 << 30, perHour: 1 << 30}
	r.start(t)
	oneTurn(t, r, "warm")
	costs := make([]turnCost, 0, n)
	for i := 0; i < n; i++ {
		costs = append(costs, oneTurn(t, r, fmt.Sprintf("p%d", i)))
	}

	if turns := len(r.th.Frames("generate_response")); turns != n+1 {
		t.Fatalf("%d turns started, want %d", turns, n+1)
	}
	finishes := map[string]int{}
	opens := map[string]int{}
	for _, f := range r.g.Frames(cmdRespond) {
		ok, fin := streamFrameFlags(f)
		if !ok {
			t.Fatalf("non-stream aibot_respond_msg during perf run: %s", f.Raw)
		}
		if fin {
			finishes[f.F.Headers.ReqID]++
		} else {
			opens[f.F.Headers.ReqID]++
		}
	}
	if len(finishes) != n+1 || r.g.Count(cmdSend) != 0 {
		t.Fatalf("%d distinct finished req_ids, %d proactive sends; want %d and 0", len(finishes), r.g.Count(cmdSend), n+1)
	}
	finTotal := 0
	for _, cnt := range finishes {
		finTotal += cnt
	}
	if finTotal != n+1 {
		t.Fatalf("%d finish:true frames total, want %d (one per turn)", finTotal, n+1)
	}
	for req, cnt := range finishes {
		if cnt != 1 || opens[req] < 1 {
			t.Fatalf("req %s has %d finishes and %d opens, want 1 finish and >=1 open", req, cnt, opens[req])
		}
	}
	if st := r.s.Status(); st.State != StateConnected {
		t.Fatalf("state = %s after the run, want connected", st.State)
	}

	bridge := make([]time.Duration, 0, n)
	first := make([]time.Duration, 0, n)      // callback out -> first stream command on this req_id
	readyFinal := make([]time.Duration, 0, n) // assistant content ready -> finish:true on this req_id
	emitFinal := make([]time.Duration, 0, n)  // completion emitted -> finish:true on this req_id
	cbFinal := make([]time.Duration, 0, n)    // callback out -> finish:true (informational)
	for _, c := range costs {
		if c.first.IsZero() || c.last.IsZero() || c.first.Before(c.pushed) || c.last.Before(c.ready) {
			t.Fatalf("unmatched turn timestamps: %+v", c)
		}
		bridge = append(bridge, c.turned.Sub(c.pushed))
		first = append(first, c.first.Sub(c.pushed))
		readyFinal = append(readyFinal, c.last.Sub(c.ready))
		emitFinal = append(emitFinal, c.last.Sub(c.emitted))
		cbFinal = append(cbFinal, c.last.Sub(c.pushed))
	}
	bMed, bP95 := spread(bridge)
	fMed, fP95 := spread(first)
	rfMed, rfP95 := spread(readyFinal)
	efMed, efP95 := spread(emitFinal)
	cfMed, cfP95 := spread(cbFinal)
	t.Logf("N=%d turns, loopback TCP + WebSocket, req_id-correlated stub turns: callback → first stream median %v P95 %v (→ generate_response on /ws/threads %v P95 %v); content-ready → final finish:true median %v P95 %v; completion-emit → final median %v P95 %v; callback → final median %v P95 %v",
		n, fMed, fP95, bMed, bP95, rfMed, rfP95, efMed, efP95, cfMed, cfP95)

	sel := medians(t, r, 50)
	t.Logf("per turn, SQLite mapping + model selects take %v + %v; bridge median %v",
		sel[0], sel[1], bMed)
	if out := os.Getenv("WECOM_PERF_OUT"); out != "" {
		if f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintf(f, "turns=%d race=%v first_median_ms=%.3f first_p95_ms=%.3f first_min_ms=%.3f first_max_ms=%.3f bridge_median_ms=%.3f bridge_p95_ms=%.3f final_median_ms=%.3f final_p95_ms=%.3f final_min_ms=%.3f final_max_ms=%.3f emit_final_median_ms=%.3f emit_final_p95_ms=%.3f callback_final_median_ms=%.3f callback_final_p95_ms=%.3f sqlite_mapping_select_median_us=%.1f sqlite_model_select_median_us=%.1f\n",
				n, raceOn, ms(fMed), ms(fP95), ms(minOf(first)), ms(maxOf(first)), ms(bMed), ms(bP95),
				ms(rfMed), ms(rfP95), ms(minOf(readyFinal)), ms(maxOf(readyFinal)), ms(efMed), ms(efP95), ms(cfMed), ms(cfP95),
				float64(sel[0].Microseconds()), float64(sel[1].Microseconds()))
			f.Close()
		}
	}

	budget := 30 * time.Millisecond
	if raceOn {
		budget *= 5
	}
	if fMed > budget {
		t.Fatalf("callback → first stream median %v, over the %v budget", fMed, budget)
	}
	if rfMed > budget {
		t.Fatalf("content-ready → final finish:true median %v, over the %v budget", rfMed, budget)
	}
}

func medians(t *testing.T, r *rig, n int) [2]time.Duration {
	t.Helper()
	var a, b []time.Duration
	frames := r.th.Frames("generate_response")
	d, _ := frames[len(frames)-1]["data"].(map[string]any)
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
