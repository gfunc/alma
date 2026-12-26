package memories

import (
	"context"
	"math"
	"os"
	"sort"
	"testing"
	"time"
)

func TestPerfOVRecallProbe(t *testing.T) {
	if os.Getenv("OV_PERF_PROBE") != "1" {
		t.Skip("set OV_PERF_PROBE=1 to run OV recall latency probe")
	}
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	tok := "ovperf" + ovRandHex(5)
	uris := make([]string, 0, 32)
	for i := 0; i < 32; i++ {
		uri := cl.trackFile(paths.ExplicitDirURI() + "perf-" + tok + "-" + string(rune('a'+i)) + ".md")
		uris = append(uris, uri)
		content := "User preference note number " + itoa(i) + " about cooking pasta coffee hiking tea " + tok
		if i == 0 {
			content = "User's favorite alpine espresso ritual " + tok + " is drinking espresso before hiking in the Dolomites"
		}
		if _, err := c.WriteFile(ctx, uri, content, "replace", []string{"source=alma"}, true, nil); err != nil {
			t.Fatalf("seed perf doc %d: %v", i, err)
		}
	}

	s, _, _, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	noopProgress := func(string, string, []Memory, ...any) {}

	// Warmup: 5 calls, client Identity cached on first call.
	for i := 0; i < 5; i++ {
		res, err := s.retrieve(ctx, retrieveRequest{Message: "espresso alpine hiking " + tok, ThreadID: "perf-thread"}, noopProgress)
		if err != nil || len(res.used) == 0 {
			t.Fatalf("warmup %d failed to recall work: err=%v used=%d", i, err, len(res.used))
		}
	}

	const N = 50
	samples := make([]float64, 0, N)
	errorsCount := 0
	for i := 0; i < N; i++ {
		start := time.Now()
		res, err := s.retrieve(ctx, retrieveRequest{Message: "espresso alpine hiking " + tok, ThreadID: "perf-thread"}, noopProgress)
		elapsed := float64(time.Since(start).Nanoseconds()) / 1e6
		if err != nil || len(res.used) == 0 || res.context == "" {
			errorsCount++
			t.Fatalf("timed sample %d failed or returned no work: err=%v used=%d", i, err, len(res.used))
		}
		samples = append(samples, elapsed)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("perf recall invoked local Embed %d times", embedCalls.Load())
	}

	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	median := (sorted[N/2-1] + sorted[N/2]) / 2
	p95 := sorted[int(math.Ceil(0.95*N))-1]
	minV, maxV := sorted[0], sorted[N-1]

	t.Logf("OV recall perf summary: N=%d warmup=5 errors=%d median_ms=%.3f p95_ms=%.3f min_ms=%.3f max_ms=%.3f threshold_median_ms<=300 embed_calls=%d",
		N, errorsCount, median, p95, minV, maxV, embedCalls.Load())
	if median > 300 {
		t.Fatalf("OV recall median %.3f ms exceeds 300 ms budget", median)
	}
}
