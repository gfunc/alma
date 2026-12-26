package openviking_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"testing"
	"time"
)

func runBashEcho() (time.Duration, error) {
	start := time.Now()
	out, err := exec.Command("/bin/bash", "-c", "echo ok").CombinedOutput()
	d := time.Since(start)
	if err != nil {
		return d, err
	}
	if string(out) != "ok\n" {
		return d, fmt.Errorf("unexpected bash output %q", string(out))
	}
	return d, nil
}

func BenchmarkLocalBashEcho(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if _, err := runBashEcho(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBashEchoBaselineProbe(t *testing.T) {
	if os.Getenv("OV_PERF_PROBE") != "1" {
		t.Skip("set OV_PERF_PROBE=1 to run bash spawn baseline probe")
	}
	for i := 0; i < 5; i++ {
		if _, err := runBashEcho(); err != nil {
			t.Fatalf("warmup run %d: %v", i, err)
		}
	}
	const n = 50
	samples := make([]float64, 0, n)
	errs := 0
	for i := 0; i < n; i++ {
		d, err := runBashEcho()
		if err != nil {
			errs++
		}
		samples = append(samples, float64(d)/float64(time.Millisecond))
	}
	if errs > 0 {
		t.Fatalf("bash echo failed %d/%d times", errs, n)
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	median := (sorted[n/2-1] + sorted[n/2]) / 2
	p95Idx := (95*n+99)/100 - 1
	p95 := sorted[p95Idx]
	res := map[string]any{
		"metric":        "bash_echo_local",
		"command":       []string{"/bin/bash", "-c", "echo ok"},
		"warmup_runs":   5,
		"samples":       n,
		"errors":        errs,
		"median_ms":     median,
		"p95_ms":        p95,
		"min_ms":        sorted[0],
		"max_ms":        sorted[n-1],
		"p95_method":    "nearest-rank ceil(0.95*N)",
		"median_method": "mean of sorted indices N/2-1 and N/2",
	}
	bb, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("BASH_ECHO_PROBE_JSON=%s\n", bb)
}
