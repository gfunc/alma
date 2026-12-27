package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/wecom"
)

func TestU5FixFeishuDingtalkWecomChainOncePerPUT(t *testing.T) {
	t.Setenv("ALMA_NODE_FEISHU", "")
	s, base, client := u5NewTCPWecomServer(t, "", `{"wecom":{"enabled":false}}`, "")
	if s.FeishuBrain == nil || !s.FeishuBrain.BotInGo() {
		t.Fatalf("FeishuBrain BotInGo required for chain test: nil=%v", s.FeishuBrain == nil)
	}

	var dtCalls, fsCalls, wcApplies atomic.Int32
	s.dingtalkWrittenFn = func(p, c *jsonx.Object) { dtCalls.Add(1) }
	s.feishuWrittenFn = func(p, c *jsonx.Object) { fsCalls.Add(1) }
	s.applyWecomSettings = func(ctx context.Context) error {
		wcApplies.Add(1)
		return nil
	}

	for i := 0; i < 2; i++ {
		want := int32(i + 1)
		code, body, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", `{"chat":{"defaultModel":"m`+strings.Repeat("x", i+1)+`"}}`)
		if code != 200 {
			t.Fatalf("PUT %d = %d %s", i, code, body)
		}
		if !u5Poll(5*time.Second, func() bool {
			return dtCalls.Load() == want && fsCalls.Load() == want && wcApplies.Load() == want
		}) {
			t.Fatalf("after PUT %d counters dt=%d fs=%d wcApply=%d, want %d each", i, dtCalls.Load(), fsCalls.Load(), wcApplies.Load(), want)
		}
	}
	for i := 0; i < 5; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if dtCalls.Load() != 2 || fsCalls.Load() != 2 || wcApplies.Load() != 2 {
		t.Fatalf("after settle counters dt=%d fs=%d wcApply=%d, want exactly 2 each", dtCalls.Load(), fsCalls.Load(), wcApplies.Load())
	}
}

func TestU5FixWecomWorkerReadinessCoalesceAndShutdown(t *testing.T) {
	gw := newU5FakeGW(t)
	s, _, _ := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")

	s.requestWecomApply()
	if !u5Poll(5*time.Second, func() bool { return s.wecomApplyCount.Load() >= 1 }) {
		t.Fatal("boot apply worker never ran initial apply")
	}
	for i := 0; i < 5; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	baseline := s.wecomApplyCount.Load()

	if _, err := s.DB().Exec(`ALTER TABLE app_settings RENAME TO app_settings_hold`); err != nil {
		t.Fatal(err)
	}
	s.requestWecomApply()
	blockedClean := true
	for i := 0; i < 10; i++ {
		if s.wecomApplyCount.Load() != baseline {
			blockedClean = false
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !blockedClean || s.wecomApplyCount.Load() != baseline {
		t.Fatalf("worker applied settings while app_settings unavailable (count moved from %d to %d)", baseline, s.wecomApplyCount.Load())
	}

	enSettings := `{"wecom":` + u5WecomSection(true) + `}`
	if _, err := s.DB().Exec(`UPDATE app_settings_hold SET settings_data = ? WHERE id = 'default'`, enSettings); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`ALTER TABLE app_settings_hold RENAME TO app_settings`); err != nil {
		t.Fatal(err)
	}

	if !u5Poll(8*time.Second, func() bool { return s.Wecom.Status().State == wecom.StateConnected }) {
		t.Fatalf("bot did not auto-connect once DB/settings became ready without new PUT (state=%s)", s.Wecom.Status().State)
	}

	s.stopWecomApplyWorker()
	if s.wecomApplyTask == nil || !s.wecomApplyTask.stopped() {
		t.Fatal("stopWecomApplyWorker did not mark worker stopped")
	}
	joined := make(chan struct{})
	go func() {
		s.wecomApplyTask.wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("worker goroutine still running after stopWecomApplyWorker")
	}
	countAfterStop := s.wecomApplyCount.Load()
	s.requestWecomApply()
	time.Sleep(60 * time.Millisecond)
	if s.wecomApplyCount.Load() != countAfterStop {
		t.Error("apply count increased after worker stopped")
	}

	gw2 := newU5FakeGW(t)
	s2, _, _ := u5NewTCPWecomServer(t, gw2.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")
	s2.stopWecomApplyWorker()
	s2.wecomApplyOnce = sync.Once{}
	s2.wecomApplyTask = nil
	var applied atomic.Int32
	s2.applyWecomSettings = func(ctx context.Context) error {
		applied.Add(1)
		return nil
	}
	for i := 0; i < 20; i++ {
		s2.requestWecomApply()
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		last := applied.Load()
		time.Sleep(80 * time.Millisecond)
		if applied.Load() == last && applied.Load() >= 1 {
			break
		}
	}
	n := applied.Load()
	if n < 1 || n > 4 {
		t.Errorf("20 rapid requestWecomApply produced %d apply runs, want small coalesced count (1-4)", n)
	}
	s2.stopWecomApplyWorker()
}

func TestU5FixMigrationAdmissionCoalescesRapidSaves(t *testing.T) {
	var bhMu sync.Mutex
	var conns []net.Conn
	stopBH := make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bhURL := "http://" + ln.Addr().String()
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			bhMu.Lock()
			conns = append(conns, c)
			bhMu.Unlock()
			go func() {
				<-stopBH
				_ = c.Close()
			}()
		}
	}()

	root := `{"memory":{"source":"builtin","openviking":{"baseUrl":"` + bhURL + `","apiKey":"bh-key"}}}`
	s, base, client := u5NewTCPWecomServer(t, "", root, "-mcp-client")
	home := os.Getenv("HOME")
	sourceKey := filepath.Clean(filepath.Join(home, ".config", "alma"))

	inFlightNow := func() bool {
		firstSwitchAdmission.Lock()
		defer firstSwitchAdmission.Unlock()
		return firstSwitchAdmission.inFlight[sourceKey]
	}

	putBody := `{"memory":{"enabled":true,"source":"openviking","openviking":{"baseUrl":"` + bhURL + `","apiKey":"bh-key"}}}`
	code, body, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", putBody)
	if code != 200 {
		t.Fatalf("PUT openviking switch = %d %s", code, body)
	}
	if s.firstSwitchSpawned.Load() != 1 || !inFlightNow() {
		t.Fatalf("after first PUT spawned=%d inFlight=%v, want 1 and true", s.firstSwitchSpawned.Load(), inFlightNow())
	}

	cur, _ := jsonx.Parse([]byte(putBody))
	for i := 0; i < 5; i++ {
		s.maybeTriggerFirstSwitchOVMigration(cur.(*jsonx.Object))
	}
	for i := 0; i < 5; i++ {
		u5HTTP(client, http.MethodPut, base+"/api/settings", putBody)
	}
	if got := s.firstSwitchSpawned.Load(); got != 1 {
		close(stopBH)
		_ = ln.Close()
		t.Fatalf("10 repeat triggers spawned %d workers, want 1 coalesced admission", got)
	}

	close(stopBH)
	_ = ln.Close()
	bhMu.Lock()
	for _, c := range conns {
		_ = c.Close()
	}
	bhMu.Unlock()

	if !u5Poll(10*time.Second, func() bool { return !inFlightNow() }) {
		t.Fatal("inFlight admission not released after blackhole server closed")
	}
	_, stBody, _ := u5HTTP(client, http.MethodGet, base+"/api/memories/ov-migrate/status", "")
	if !strings.Contains(stBody, `"running":false`) || strings.Contains(stBody, `"lastError":""`) {
		t.Fatalf("expected lastError surfaced after blackhole close, status=%s", stBody)
	}
}

func TestU5FixManagedMCPReconcilesSettingsChanges(t *testing.T) {
	ovURL, ovKey := u5OVEnv(t)
	target, err := url.Parse(ovURL)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	var keyMu sync.Mutex
	var seenKeys []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyMu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("X-API-Key"))
		keyMu.Unlock()
		rp.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	s, base, client := u5NewTCPWecomServer(t, "", `{"wecom":{"enabled":false}}`, "")
	if s.MCP == nil {
		t.Fatal("s.MCP nil")
	}
	s.MCP.Publish = nil
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s.MCP.Initialize(ctx)

	ovToolCount := func() int {
		for _, sv := range s.MCP.View().Servers {
			if sv.Name == "openviking" {
				return len(sv.Tools)
			}
		}
		return 0
	}
	sawKey := func(want string) bool {
		keyMu.Lock()
		defer keyMu.Unlock()
		for _, k := range seenKeys {
			if k == want {
				return true
			}
		}
		return false
	}

	if ovToolCount() != 0 {
		t.Fatalf("initial openviking tools = %d without settings entry, want 0", ovToolCount())
	}

	put1 := `{"memory":{"openviking":{"baseUrl":"` + proxy.URL + `","apiKey":"` + ovKey + `"}}}`
	if code, b, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", put1); code != 200 {
		t.Fatalf("PUT OV creds = %d %s", code, b)
	}
	if !u5Poll(25*time.Second, func() bool { return ovToolCount() == 9 && sawKey(ovKey) }) {
		t.Fatalf("openviking MCP did not connect with 9 tools after saving creds: count=%d sawKey=%v", ovToolCount(), sawKey(ovKey))
	}

	if _, err := s.MCP.CallTool(ctx, "openviking", "remember", map[string]any{"text": "x"}, true); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("real manager CallTool openviking remember error = %v, want allowlist refusal", err)
	}
	if _, err := s.MCP.CallTool(ctx, "openviking", "search", map[string]any{"query": "u5fix-nonexistent-token-xyz"}, true); err != nil {
		t.Errorf("real manager CallTool openviking search failed against real OV: %v", err)
	}

	rotated := "rotated-api-key-abcdef123"
	put2 := `{"memory":{"openviking":{"baseUrl":"` + proxy.URL + `","apiKey":"` + rotated + `"}}}`
	if code, b, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", put2); code != 200 {
		t.Fatalf("PUT rotated apiKey = %d %s", code, b)
	}
	if !u5Poll(25*time.Second, func() bool { return sawKey(rotated) }) {
		t.Fatal("manager did not reconnect with new X-API-Key header after apiKey PUT")
	}

	put3 := `{"memory":{"openviking":{"baseUrl":"` + proxy.URL + `","apiKey":""}}}`
	if code, b, _ := u5HTTP(client, http.MethodPut, base+"/api/settings", put3); code != 200 {
		t.Fatalf("PUT clear apiKey = %d %s", code, b)
	}
	if !u5Poll(15*time.Second, func() bool {
		for _, sv := range s.MCP.View().Servers {
			if sv.Name == "openviking" {
				return false
			}
		}
		return true
	}) {
		t.Fatal("openviking server not removed/disconnected after apiKey cleared")
	}
}
