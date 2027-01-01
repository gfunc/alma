package memories

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/openviking"
)

func TestOVFilterOpenVikingRecallEntriesPure(t *testing.T) {
	in := []openviking.SearchEntry{
		{URI: "viking://user/u/memories/a.md", Text: "alpha private", Origin: "self"},
		{URI: "viking://user/u/peers/p1/memories/b.md", Text: "peer secret", Origin: "other_peer"},
		{URI: "viking://user/u/memories/c.md", Text: "gamma private", Origin: "self"},
		{URI: "viking://user/u/peers/p2/memories/d.md", Text: "peer two", Origin: "other_peer"},
		{URI: "viking://user/u/memories/e.md", Text: "epsilon unannotated", Origin: ""},
	}
	got := filterOpenVikingRecallEntries(in)
	wantURIs := []string{in[0].URI, in[2].URI, in[4].URI}
	if len(got) != len(wantURIs) {
		t.Fatalf("filterOpenVikingRecallEntries kept %d entries (%+v), want %d", len(got), got, len(wantURIs))
	}
	for i, uri := range wantURIs {
		if got[i].URI != uri {
			t.Fatalf("kept[%d].URI = %q, want %q (order must be preserved)", i, got[i].URI, uri)
		}
		if got[i].Origin == "other_peer" {
			t.Fatalf("kept other_peer entry: %+v", got[i])
		}
	}
}

func ovLastResultEvent(t *testing.T, events []*jsonx.Object) *jsonx.Object {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("RunRetrieval emitted no events")
	}
	last := events[len(events)-1]
	if last.Val("type") != "result" {
		t.Fatalf("last retrieval event type = %v (%s), want result (must never fall back to Node local memory)", last.Val("type"), jsonx.MarshalString(last))
	}
	res, ok := jsonx.AsObject(last.Val("result"))
	if !ok || res == nil {
		t.Fatalf("result event missing result object: %s", jsonx.MarshalString(last))
	}
	return res
}

func TestOVRecallRealOVPrivatePeerAndTTL(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tok := "ovrec" + ovRandHex(5)
	now := time.Now().Unix()

	privURI := cl.trackFile(paths.ExplicitDirURI() + "rec-priv-" + ovRandHex(4) + ".md")
	if _, err := c.WriteFile(ctx, privURI, "Private tea preference "+tok+" user loves sencha from Uji\n", "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatalf("write private memory: %v", err)
	}
	peerRoot := cl.trackFile(paths.PeersRootURI() + "/peer-" + ovRandHex(4))
	peerURI := cl.trackFile(peerRoot + "/memories/secret.md")
	if _, err := c.WriteFile(ctx, peerURI, "Other peer secret "+tok+" peer-only passphrase zephyr99\n", "replace", nil, true, nil); err != nil {
		t.Fatalf("write peer memory: %v", err)
	}
	expURI := cl.trackFile(paths.ExplicitDirURI() + "rec-exp-" + ovRandHex(4) + ".md")
	if _, err := c.WriteFile(ctx, expURI, "Expired note "+tok+" markerEXPIRED999\n", "replace", []string{"durability=temporary", "expires_at=" + strconv.FormatInt(now-3600, 10)}, true, nil); err != nil {
		t.Fatalf("write expired temp memory: %v", err)
	}
	freshURI := cl.trackFile(paths.ExplicitDirURI() + "rec-fresh-" + ovRandHex(4) + ".md")
	if _, err := c.WriteFile(ctx, freshURI, "Fresh temporary note "+tok+" markerFRESH777\n", "replace", []string{"durability=temporary", "expires_at=" + strconv.FormatInt(now+3600, 10)}, true, nil); err != nil {
		t.Fatalf("write fresh temp memory: %v", err)
	}

	proxy := newOVFaultProxy(t, rawURL)
	s, _, _, embedCalls, rewriteCalls := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
		m["maxRetrievedMemories"] = float64(20)
	}, ovServiceOpts{incognito: map[string]bool{"inc-thread": true}})

	var stages []string
	res, err := s.retrieve(ctx, retrieveRequest{Message: tok + " tea preference", ThreadID: "thread-recall-1"}, func(stage, message string, used []Memory, note ...any) {
		stages = append(stages, stage)
	})
	if err != nil {
		t.Fatalf("retrieve returned error %v, want nil in openviking mode", err)
	}
	if !strings.HasPrefix(res.context, "## Relevant Memories") {
		t.Fatalf("recall context missing ## Relevant Memories header:\n%s", res.context)
	}
	if !strings.Contains(res.context, "sencha from Uji") {
		t.Fatalf("recall context missing private OV memory:\n%s", res.context)
	}
	if strings.Contains(res.context, "zephyr99") || strings.Contains(res.context, "peer-only passphrase") {
		t.Fatalf("recall context leaked peer memory:\n%s", res.context)
	}
	if strings.Contains(res.context, "markerEXPIRED999") {
		t.Fatalf("recall context included expired temporary memory:\n%s", res.context)
	}
	if !strings.Contains(res.context, "markerFRESH777") {
		t.Fatalf("recall context dropped fresh temporary memory:\n%s", res.context)
	}
	if !strings.Contains(res.context, `alma memory search "<query>"`) || !strings.Contains(res.context, `alma memory add "<fact>"`) {
		t.Fatalf("recall context missing CLI guidance:\n%s", res.context)
	}
	if strings.Contains(res.context, "viking://") || strings.Contains(res.context, "<memory") {
		t.Fatalf("recall context contains raw URIs or XML wrappers:\n%s", res.context)
	}
	if len(res.used) == 0 {
		t.Fatal("retrieval.used is empty while context has memories")
	}
	for _, u := range res.used {
		if !strings.HasPrefix(u.ID, "ov_") || strings.TrimSpace(u.Content) == "" {
			t.Fatalf("unexpected used memory shape: %+v", u)
		}
	}
	if len(stages) < 2 || stages[0] != "retrieving" || stages[len(stages)-1] != "ready" {
		t.Fatalf("progress stages = %v, want retrieving ... ready", stages)
	}
	if embedCalls.Load() != 0 || rewriteCalls.Load() != 0 {
		t.Fatalf("local embed/rewrite called in OV retrieval: embed=%d rewrite=%d", embedCalls.Load(), rewriteCalls.Load())
	}

	var events []*jsonx.Object
	s.RunRetrieval(ctx, []byte(`{"message":"`+tok+` tea","threadId":"thread-recall-1"}`), func(o *jsonx.Object) { events = append(events, o) })
	wireRes := ovLastResultEvent(t, events)
	wctx, _ := wireRes.Val("context").(string)
	if !strings.Contains(wctx, "sencha from Uji") || strings.Contains(wctx, "zephyr99") {
		t.Fatalf("RunRetrieval result context wrong: %s", wctx)
	}
	usedAny, _ := wireRes.Val("usedMemories").([]any)
	if len(usedAny) != len(res.used) {
		t.Fatalf("RunRetrieval usedMemories count = %d, want %d", len(usedAny), len(res.used))
	}

	countSearch := func() int {
		n := 0
		for _, r := range proxy.snapshot() {
			if r.Path == "/api/v1/search/search" {
				n++
			}
		}
		return n
	}
	baseCount := countSearch()

	for _, tc := range []struct {
		name   string
		thread string
		patch  func(map[string]any)
	}{
		{"incognito", "inc-thread", nil},
		{"disabled", "thread-off", func(m map[string]any) { m["enabled"] = false }},
		{"autoRetrieve off", "thread-off", func(m map[string]any) { m["autoRetrieve"] = false }},
	} {
		sx, _, _, embx, _ := ovNewTestService(t, proxy.srv.URL, key, tc.patch, ovServiceOpts{incognito: map[string]bool{"inc-thread": true}})
		rx, err := sx.retrieve(ctx, retrieveRequest{Message: tok, ThreadID: tc.thread}, func(string, string, []Memory, ...any) {})
		if err != nil || rx.context != "" || len(rx.used) != 0 {
			t.Fatalf("%s retrieve = (%q, %v), want empty nil", tc.name, rx.context, err)
		}
		if embx.Load() != 0 {
			t.Fatalf("%s called Embed %d times", tc.name, embx.Load())
		}
	}
	if after := countSearch(); after != baseCount {
		t.Fatalf("gated OV retrievals still issued OV searches: before=%d after=%d", baseCount, after)
	}
}

func TestOVRecallTimeoutFallsBackWithoutLocalEmbed(t *testing.T) {
	blackhole := ovNewBlackholeTCP(t)
	s, _, _, embedCalls, rewriteCalls := ovNewTestService(t, blackhole, "unused-blackhole-key", func(m map[string]any) {
		ovObj := m["openviking"].(map[string]any)
		ovObj["recallTimeoutMs"] = float64(400)
	}, ovServiceOpts{})

	start := time.Now()
	res, err := s.retrieve(context.Background(), retrieveRequest{Message: "anything", ThreadID: "t-timeout"}, func(string, string, []Memory, ...any) {})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("timeout retrieve returned err = %v, want nil (turn must proceed without memories)", err)
	}
	if res.context != "" || len(res.used) != 0 {
		t.Fatalf("timeout retrieve returned memories context=%q used=%v, want empty", res.context, res.used)
	}
	if embedCalls.Load() != 0 || rewriteCalls.Load() != 0 {
		t.Fatalf("timeout retrieve called local embed/rewrite: embed=%d rewrite=%d", embedCalls.Load(), rewriteCalls.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout retrieve took %s with recallTimeoutMs=400, want well under 2s", elapsed)
	}
	t.Logf("blackhole timeout recall returned cleanly in %s with zero local embeddings", elapsed.Round(time.Millisecond))
}

func TestOVBuiltinAndMCPSourceDoNotUseOpenViking(t *testing.T) {
	_, rawURL, key, _ := liveOVTestEnv(t)
	proxy := newOVFaultProxy(t, rawURL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, src := range []string{"", "builtin"} {
		patch := func(m map[string]any) {
			if src == "" {
				delete(m, "source")
			} else {
				m["source"] = src
			}
		}
		s, _, reg, embedCalls, _ := ovNewTestService(t, proxy.srv.URL, key, patch, ovServiceOpts{})
		srv := httptest.NewServer(ovHTTPHandler(reg))
		st, raw, _ := ovDoHTTP(t, srv, "POST", "/api/memories", map[string]any{"content": "builtin local espresso preference"})
		if st != 201 {
			t.Fatalf("source=%q POST /api/memories status = %d body=%s, want 201", src, st, raw)
		}
		res, err := s.retrieve(ctx, retrieveRequest{Message: "espresso preference", ThreadID: "t-builtin"}, func(string, string, []Memory, ...any) {})
		srv.Close()
		if err != nil {
			t.Fatalf("source=%q builtin retrieve err = %v", src, err)
		}
		if !strings.Contains(res.context, "builtin local espresso preference") {
			t.Fatalf("source=%q builtin retrieve context missing local memory:\n%s", src, res.context)
		}
		if embedCalls.Load() == 0 {
			t.Fatalf("source=%q builtin retrieval did not use local embedder", src)
		}
	}
	if n := len(proxy.snapshot()); n != 0 {
		t.Fatalf("builtin source made %d OpenViking HTTP requests, want 0", n)
	}

	sMCP, _, _, _, _ := ovNewTestService(t, proxy.srv.URL, key, func(m map[string]any) {
		m["source"] = "mcp"
		m["mcpServer"] = "magpie"
	}, ovServiceOpts{})
	resMCP, err := sMCP.retrieve(ctx, retrieveRequest{Message: "hi", ThreadID: "t1"}, func(string, string, []Memory, ...any) {})
	if err == nil {
		t.Fatalf("mcp source with nil MCP host should defer as before, got result %+v", resMCP)
	}
	if n := len(proxy.snapshot()); n != 0 {
		t.Fatalf("mcp source made %d OpenViking HTTP requests, want 0", n)
	}
}
