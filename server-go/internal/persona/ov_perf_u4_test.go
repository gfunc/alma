package persona

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

type perfU4Stats struct {
	N                   int       `json:"n"`
	Warmup              int       `json:"warmup"`
	Errors              int       `json:"errors"`
	LoadOVMedianMs      float64   `json:"loadov_median_ms"`
	LoadOVP95Ms         float64   `json:"loadov_p95_ms"`
	LoadOVMinMs         float64   `json:"loadov_min_ms"`
	LoadOVMaxMs         float64   `json:"loadov_max_ms"`
	LoadOVRunsMs        []float64 `json:"loadov_runs_ms"`
	LoadBuiltinMedianMs float64   `json:"load_builtin_median_ms"`
	LoadBuiltinMinMs    float64   `json:"load_builtin_min_ms"`
	LoadBuiltinMaxMs    float64   `json:"load_builtin_max_ms"`
	BHRunsMs            []float64 `json:"blackhole_runs_ms"`
	BHMinMs             float64   `json:"blackhole_min_ms"`
	BHMaxMs             float64   `json:"blackhole_max_ms"`
	BlackholeByteIdent  bool      `json:"blackhole_byte_identical"`
}

func medianOf(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func TestPerfU4LoadOVProbe(t *testing.T) {
	if os.Getenv("OV_PERF_PROBE") != "1" {
		t.Skip("set OV_PERF_PROBE=1 to run U4 LoadOV perf probe")
	}
	c, _, key, paths := personaTestOV(t)
	_, dataDir := setupOVIsolatedHome(t)
	botID := "botperfu4" + strconv.Itoa(int(time.Now().UnixNano()%10000000))
	scopeBot := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	userURI, _ := paths.ArchiveFileURI(scopeBot, "USER.md")
	memURI, _ := paths.ArchiveFileURI(scopeBot, "MEMORY.md")
	today, yesterday := "2026-12-27", "2026-12-26"
	todayURI, _ := paths.ArchiveFileURI(scopeBot, "memory/"+today+".md")
	yestURI, _ := paths.ArchiveFileURI(scopeBot, "memory/"+yesterday+".md")
	t.Cleanup(func() { deleteOVTestURIs(t, c, userURI, memURI, todayURI, yestURI) })

	marker := "PERF_U4_MARKER_" + botID
	seedFiles := map[string]string{
		userURI:  "---\nname: PerfOwner\n---\n" + marker + " user profile body\n",
		memURI:   "curated perf memory " + marker + " body line one\nbody line two\n",
		todayURI: "today note entry for " + marker + "\n",
		yestURI:  "yesterday note entry for " + marker + "\n",
	}
	for u, content := range seedFiles {
		writeOVArchiveTestFile(t, c, u, content)
	}

	cacheDir := ArchiveScopeCacheDir(dataDir, scopeBot)
	deps := OVDeps{Reader: NewOVBatchReader(c), Paths: paths, Timeout: 800 * time.Millisecond, CacheDir: cacheDir}
	req := Request{BotID: botID, Today: today, Yesterday: yesterday}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	const nWarm = 5
	const nSamples = 50
	for i := 0; i < nWarm; i++ {
		res, err := LoadOV(ctx, req, deps)
		if err != nil || res.Degraded || !strings.Contains(res.Context.UserContext, marker) {
			t.Fatalf("warmup %d failed: err=%v degraded=%v", i, err, res.Degraded)
		}
	}

	out := perfU4Stats{N: nSamples, Warmup: nWarm}
	for i := 0; i < nSamples; i++ {
		t0 := time.Now()
		res, err := LoadOV(ctx, req, deps)
		dt := time.Since(t0).Seconds() * 1000
		if err != nil || res.Degraded || res.Context == nil || !strings.Contains(res.Context.UserContext, marker) || !strings.Contains(res.Context.FileMemoryContext, marker) {
			out.Errors++
			t.Fatalf("timed sample %d invalid work (error or timeout or missing content): err=%v degraded=%v", i, err, res.Degraded)
		}
		out.LoadOVRunsMs = append(out.LoadOVRunsMs, dt)
	}

	sortedOV := append([]float64(nil), out.LoadOVRunsMs...)
	sort.Float64s(sortedOV)
	out.LoadOVMinMs = sortedOV[0]
	out.LoadOVMaxMs = sortedOV[len(sortedOV)-1]
	out.LoadOVMedianMs = medianOf(sortedOV)
	p95Idx := int(math.Ceil(0.95*float64(len(sortedOV)))) - 1
	if p95Idx < 0 {
		p95Idx = 0
	}
	out.LoadOVP95Ms = sortedOV[p95Idx]

	bHome := t.TempDir()
	bCfg := filepath.Join(bHome, ".config", "alma")
	if err := os.MkdirAll(filepath.Join(bCfg, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, content := range map[string]string{
		filepath.Join(bCfg, "USER.md"):                 "---\nname: LocalPerf\n---\nlocal builtin user profile text\n",
		filepath.Join(bCfg, "SOUL.md"):                 "local soul text for benchmark\n",
		filepath.Join(bCfg, "MEMORY.md"):               "local long-term memory content for perf probe benchmark\n",
		filepath.Join(bCfg, "memory", today+".md"):     "local today note for perf benchmark\n",
		filepath.Join(bCfg, "memory", yesterday+".md"): "local yesterday note for perf benchmark\n",
	} {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	savedHomeDir := homeDir
	homeDir = func() (string, error) { return bHome, nil }
	defer func() { homeDir = savedHomeDir }()
	bReq := Request{Today: today, Yesterday: yesterday}
	for i := 0; i < nWarm; i++ {
		lc, err := Load(bReq)
		if err != nil || lc == nil || lc.UserContext == "" || lc.FileMemoryContext == "" {
			t.Fatalf("builtin Load warmup failed: err=%v", err)
		}
	}
	var bRuns []float64
	for i := 0; i < nSamples; i++ {
		t0 := time.Now()
		lc, err := Load(bReq)
		dt := time.Since(t0).Seconds() * 1000
		if err != nil || lc == nil || !strings.Contains(lc.UserContext, "local builtin user profile text") || !strings.Contains(lc.FileMemoryContext, "local long-term memory") {
			out.Errors++
			t.Fatalf("builtin Load timed sample %d invalid: err=%v", i, err)
		}
		bRuns = append(bRuns, dt)
	}
	sort.Float64s(bRuns)
	out.LoadBuiltinMinMs = bRuns[0]
	out.LoadBuiltinMaxMs = bRuns[len(bRuns)-1]
	out.LoadBuiltinMedianMs = medianOf(bRuns)
	homeDir = savedHomeDir

	bhURL := blackholeURLForPersona(t)
	bhClient, err := openviking.New(openviking.Config{BaseURL: bhURL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	bhDeps := OVDeps{Reader: NewOVBatchReader(bhClient), Paths: paths, Timeout: 0, CacheDir: cacheDir}
	out.BlackholeByteIdent = true
	for i := 0; i < 5; i++ {
		t0 := time.Now()
		res, err := LoadOV(ctx, req, bhDeps)
		dt := time.Since(t0).Seconds() * 1000
		if err != nil || !res.Degraded || res.Context == nil || *res.Context != *outWarmCheck(t, ctx, req, deps) {
			out.BlackholeByteIdent = false
			t.Fatalf("blackhole sample %d must be degraded and byte-identical to warm: err=%v degraded=%v", i, err, res.Degraded)
		}
		if dt > 850 {
			t.Fatalf("blackhole LoadOV sample %d elapsed %.3f ms > 850ms", i, dt)
		}
		out.BHRunsMs = append(out.BHRunsMs, dt)
	}
	sort.Float64s(out.BHRunsMs)
	out.BHMinMs = out.BHRunsMs[0]
	out.BHMaxMs = out.BHRunsMs[len(out.BHRunsMs)-1]

	b, _ := json.Marshal(out)
	t.Logf("PERF_U4_JSON=%s", string(b))
	if out.LoadOVMedianMs > 100 || out.LoadOVP95Ms > 200 {
		t.Fatalf("LoadOV perf budget failed: median=%.3fms (>100) p95=%.3fms (>200)", out.LoadOVMedianMs, out.LoadOVP95Ms)
	}
}

func outWarmCheck(t *testing.T, ctx context.Context, req Request, deps OVDeps) *Context {
	t.Helper()
	r, err := LoadOV(ctx, req, deps)
	if err != nil || r.Context == nil {
		t.Fatalf("warm check LoadOV failed: %v", err)
	}
	return r.Context
}
