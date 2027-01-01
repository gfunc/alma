package memories

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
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

	t.Logf("OV recall perf summary: N=%d warmup=5 errors=%d median_ms=%.3f p95_ms=%.3f min_ms=%.3f max_ms=%.3f threshold_median_ms<=300 recall_timeout_ms=3000 embed_calls=%d",
		N, errorsCount, median, p95, minV, maxV, embedCalls.Load())
	if median > 300 {
		t.Fatalf("OV recall median %.3f ms exceeds 300 ms budget", median)
	}
	if maxV > 3000 {
		t.Fatalf("OV recall max %.3f ms exceeds recallTimeoutMs budget 3000 ms", maxV)
	}
}

func u5PerfProbeOwnOV(t *testing.T) (*openviking.Client, string, string, memscope.Paths) {
	t.Helper()
	script := strings.TrimSpace(os.Getenv("ALMA_OV_TEST_SCRIPT"))
	if script == "" || !filepath.IsAbs(script) {
		if _, file, _, ok := runtime.Caller(0); ok {
			if abs, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", "..", "..", "scripts", "ov-test-docker.sh")); err == nil {
				script = abs
			}
		}
	}
	inst := fmt.Sprintf("u5hp%05d", os.Getpid()%100000)
	clean := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = osexec.CommandContext(ctx, "/bin/bash", script, "clean", inst).Run()
	}
	clean()
	startOne := func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		cmd := osexec.CommandContext(ctx, "/bin/bash", script, "start", inst)
		cmd.Env = os.Environ()
		b, _ := cmd.CombinedOutput()
		return string(b)
	}
	out := startOne()
	if !strings.Contains(out, "URL=") {
		clean()
		out = startOne()
	}
	t.Cleanup(clean)
	kv := map[string]string{}
	for _, ln := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok {
			kv[k] = v
		}
	}
	rawURL := strings.TrimRight(strings.TrimSpace(kv["URL"]), "/")
	key := ""
	if b, err := os.ReadFile(kv["CLIENT_ENV"]); err == nil {
		for _, ln := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(ln, "="); ok && k == "ALMA_TEST_OV_API_KEY" {
				key = strings.TrimSpace(v)
			}
		}
	}
	u, err := ovParseTestURL(rawURL)
	if err != nil || key == "" {
		t.Fatalf("own probe OV invalid url=%q keySet=%v", rawURL, key != "")
	}
	c, err := openviking.New(openviking.Config{BaseURL: u.String(), APIKey: key})
	if err != nil {
		t.Fatalf("openviking.New own probe: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("own probe OV Identity: %v", err)
	}
	return c, strings.TrimRight(u.String(), "/"), key, memscope.Paths{UserID: id.UserID}
}

func TestPerfU1HungSweepProbe(t *testing.T) {
	if os.Getenv("OV_PERF_PROBE") != "1" {
		t.Skip("set OV_PERF_PROBE=1 to run hung-sweep recall probe")
	}
	c, rawURL, key, paths := u5PerfProbeOwnOV(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tok := "hungsweepperf" + ovRandHex(4)
	uri := paths.ExplicitDirURI() + "hung-sweep-" + ovRandHex(4) + ".md"
	if _, err := c.WriteFile(ctx, uri, "Hung sweep recall budget proof "+tok+" hungSweepMarkerOK\n", "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), uri, false) })

	proxy := newOVForwardProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/search/search" {
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if m["mode"] == "list" {
				targets, _ := m["target_uri"].([]any)
				if len(targets) == 0 {
					time.Sleep(1500 * time.Millisecond)
					ovWriteBlock502(w, "HUNG_SWEEP_PROBE")
					return true
				}
				isRoot := false
				for _, tu := range targets {
					if s, ok := tu.(string); ok && s == paths.MemoriesRootURI() {
						isRoot = true
					}
				}
				if isRoot {
					time.Sleep(1500 * time.Millisecond)
					ovWriteBlock502(w, "HUNG_SWEEP_PROBE")
					return true
				}
			}
		}
		return false
	})
	s, db, _, _, _ := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
		m["openviking"].(map[string]any)["recallTimeoutMs"] = float64(400)
	}, ovServiceOpts{})

	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		t.Fatalf("warm OV backend: %v", err)
	}
	var warmSearchErr error
	for attempt := 0; attempt < 3; attempt++ {
		warmCtx, warmCancel := context.WithTimeout(ctx, 15*time.Second)
		_, warmSearchErr = b.client.Search(warmCtx, openviking.SearchContextRequest{
			Mode: "context", ContextType: "memory", Query: "Hung sweep recall budget proof " + tok,
			QueryExpansion: "off", Limit: 3, MaxTokens: 400, ExcludeURIs: []string{b.paths.PeersRootURI()},
		})
		warmCancel()
		if warmSearchErr == nil {
			break
		}
	}
	if warmSearchErr != nil {
		t.Fatalf("warm OV search: %v", warmSearchErr)
	}

	var warmTagErr error
	for attempt := 0; attempt < 3; attempt++ {
		warmTagCtx, warmTagCancel := context.WithTimeout(ctx, 15*time.Second)
		_, warmTagErr = ovFetchTagsForURIs(warmTagCtx, b.client, []string{uri})
		warmTagCancel()
		if warmTagErr == nil {
			break
		}
	}
	if warmTagErr != nil {
		t.Fatalf("warm tag lookup: %v", warmTagErr)
	}

	start := time.Now()
	res, err := s.retrieve(ctx, retrieveRequest{Message: "hung sweep recall " + tok, ThreadID: "perf-hung-sweep"}, func(string, string, []Memory, ...any) {})
	elapsed := float64(time.Since(start).Nanoseconds()) / 1e6
	if err != nil || !strings.Contains(res.context, "hungSweepMarkerOK") {
		t.Fatalf("recall under hung sweep failed to return private memory: err=%v context=%q", err, res.context)
	}
	t.Logf("hung sweep recall probe: recallTimeoutMs=400 elapsed_ms=%.3f threshold_ms<1000 memory_returned=true", elapsed)
	if elapsed >= 1000 {
		t.Fatalf("recall took %.3f ms under hung sweep with recallTimeoutMs=400, want <1000 ms", elapsed)
	}
}
