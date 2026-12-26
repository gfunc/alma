package openviking_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/openviking"
)

func TestNewValidatesConfig(t *testing.T) {
	cases := []openviking.Config{
		{BaseURL: "", APIKey: "k"},
		{BaseURL: "   ", APIKey: "k"},
		{BaseURL: "ftp://127.0.0.1:19331", APIKey: "k"},
		{BaseURL: "http://", APIKey: "k"},
		{BaseURL: "not a url", APIKey: "k"},
		{BaseURL: "http://127.0.0.1:19331", APIKey: ""},
		{BaseURL: "http://127.0.0.1:19331", APIKey: "  "},
	}
	for _, cfg := range cases {
		if _, err := openviking.New(cfg); err == nil {
			t.Fatalf("New(%+v) = nil error, want validation error", cfg)
		}
	}
	if _, err := openviking.New(openviking.Config{BaseURL: "http://127.0.0.1:19331/", APIKey: "k"}); err != nil {
		t.Fatalf("New with trailing slash BaseURL returned error: %v", err)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var hitsB atomic.Int32
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","result":"redirected","meta":{"timestamp_version":1}}`))
	}))
	defer srvB.Close()

	var hitsA atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		http.Redirect(w, r, srvB.URL+"/api/v1/content/read", http.StatusFound)
	}))
	defer srvA.Close()

	c, err := openviking.New(openviking.Config{
		BaseURL:    srvA.URL,
		APIKey:     "test-api-key",
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	fc, found, err := c.ReadFile(context.Background(), "viking://user/u/memories/a/b.md")
	if err == nil || found {
		t.Fatalf("ReadFile on 302: got (found=%v, fc=%+v, err=%v), want non-nil error and found=false", found, fc, err)
	}
	if hitsA.Load() != 1 {
		t.Fatalf("origin server A received %d requests, want 1 (client must actually issue the request before refusing redirect)", hitsA.Load())
	}
	if n := hitsB.Load(); n != 0 {
		t.Fatalf("redirect target server received %d requests, want 0 (redirect must not be followed)", n)
	}
}

func TestErrorNeverLeaksAPIKeyOrServerBody(t *testing.T) {
	const apiKey = "ov-test-secret-key-9f8e7d6c"
	const marker = "marker-secret-echo"
	var sawAuthHeader atomic.Bool
	var sawWrongKey atomic.Bool
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			sawAuthHeader.Store(true)
		}
		if r.Header.Get("X-API-Key") != apiKey {
			sawWrongKey.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"status":"error","error":{"code":"INTERNAL","message":%q}}`, marker+" "+apiKey)
	}))
	defer srv.Close()

	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: apiKey})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected non-nil error on HTTP 500", name)
		}
		if strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), marker) {
			t.Fatalf("%s: error leaks secret/body content: %q", name, err.Error())
		}
	}

	_, _, err = c.ReadFile(ctx, "viking://user/u/memories/a/b.md")
	check("ReadFile", err)
	_, err = c.WriteFile(ctx, "viking://user/u/memories/a/b.md", "x", "replace", nil, false, nil)
	check("WriteFile", err)
	err = c.SetTags(ctx, "viking://user/u/memories/a/b.md", []string{"k=v"})
	check("SetTags", err)
	err = c.DeleteFile(ctx, "viking://user/u/memories/a/b.md", false)
	check("DeleteFile", err)
	_, err = c.Search(ctx, openviking.SearchContextRequest{Mode: "list", Query: "q"})
	check("Search", err)
	_, err = c.Identity(ctx)
	check("Identity", err)
	err = c.EnsureSessionPolicy(ctx, "sess1", map[string]any{"message_count_threshold": 30})
	check("EnsureSessionPolicy", err)
	err = c.AppendSessionMessages(ctx, "sess1", []openviking.Message{{Role: "user", Content: "hi"}})
	check("AppendSessionMessages", err)

	if sawAuthHeader.Load() {
		t.Fatal("client sent Authorization header; spec requires X-API-Key only")
	}
	if sawWrongKey.Load() {
		t.Fatal("client did not send configured X-API-Key on requests")
	}
	if hits.Load() != 8 {
		t.Fatalf("500 server received %d HTTP requests, want 8 (one per client method under test)", hits.Load())
	}
}

func TestSearchContextRejectsTargetURIsWithoutHTTP(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","result":{"memories":[],"resources":[],"skills":[],"total":0}}`))
	}))
	defer srv.Close()

	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Search(context.Background(), openviking.SearchContextRequest{
		Mode:       "context",
		Query:      "anything",
		TargetURIs: []string{"viking://user/u/memories"},
	})
	if err == nil {
		t.Fatal("Search context with non-empty TargetURIs returned nil error, want parameter error")
	}
	if _, err := c.Search(context.Background(), openviking.SearchContextRequest{
		Mode: "bogus", Query: "x",
	}); err == nil {
		t.Fatal("Search with invalid Mode returned nil error, want parameter error")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("invalid Search requests made %d HTTP calls, want 0", n)
	}

	if _, err := c.Search(context.Background(), openviking.SearchContextRequest{
		Mode: "list", Query: "ok", TargetURIs: []string{"viking://user/u/memories"}, Level: []int{2},
	}); err != nil {
		t.Fatalf("valid list Search with TargetURIs returned error: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("valid list Search made %d total HTTP calls, want 1", n)
	}
}

func TestBlackholeTimeoutPropagatesDeadlineExceeded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				<-stop
				_ = c.Close()
			}(conn)
		}
	}()

	c, err := openviking.New(openviking.Config{BaseURL: "http://" + ln.Addr().String(), APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = c.Search(ctx, openviking.SearchContextRequest{Mode: "list", Query: "hi"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Search against non-responsive TCP endpoint returned nil error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Search timeout error = %v, want errors.Is(err, context.DeadlineExceeded)", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Search timeout took %v, want <2s for 150ms deadline", elapsed)
	}
}

func TestErrorCodeContainingAPIKeyNeverLeaks(t *testing.T) {
	const apiKey = "sk-ovkey9f8e7d6c5b4a3210"
	const msgMarker = "server-message-secret-marker"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		switch n {
		case 1:
			_, _ = fmt.Fprintf(w, `{"status":"error","error":{"code":%q,"message":"%s"}}`, apiKey, msgMarker)
		case 2:
			_, _ = fmt.Fprintf(w, `{"status":"error","error":{"code":%q,"message":"%s"}}`, "BAD CODE "+apiKey, msgMarker)
		default:
			_, _ = fmt.Fprintf(w, `{"status":"error","error":{"code":"INTERNAL","message":"%s"}}`, msgMarker)
		}
	}))
	defer srv.Close()

	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: apiKey})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := c.Search(ctx, openviking.SearchContextRequest{Mode: "list", Query: "q"})
		if err == nil {
			t.Fatalf("call %d: expected non-nil error on HTTP 500", i+1)
		}
		if strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), msgMarker) {
			t.Fatalf("call %d: error leaked API key or server message: %q", i+1, err.Error())
		}
		if i == 2 && !strings.Contains(err.Error(), "INTERNAL") {
			t.Fatalf("call 3: allowlisted safe error code INTERNAL was omitted: %q", err.Error())
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("server hits = %d, want 3", hits.Load())
	}
}

func TestBodyStallTimeoutAndCancelClassification(t *testing.T) {
	const partialMarker = "partial-stall-secret-marker"
	var stall atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if !stall.Load() {
			_, _ = w.Write([]byte(`{"status":"ok","result":{"memories":[],"resources":[],"skills":[],"total":0}}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"status":"ok","result":"%s`, partialMarker)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()

	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Search(context.Background(), openviking.SearchContextRequest{Mode: "list", Query: "warmup"}); err != nil {
		t.Fatalf("non-stall control Search failed: %v", err)
	}
	stall.Store(true)

	dctx, dcancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer dcancel()
	start := time.Now()
	_, err = c.Search(dctx, openviking.SearchContextRequest{Mode: "list", Query: "deadline"})
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("body-stall deadline error = %v, want errors.Is(err, context.DeadlineExceeded) true", err)
	}
	if strings.Contains(err.Error(), partialMarker) {
		t.Fatalf("body-stall error leaked partial body marker: %q", err.Error())
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("body-stall deadline took %v, want < 1.5s", elapsed)
	}

	cctx, ccancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		ccancel()
	}()
	_, err = c.Search(cctx, openviking.SearchContextRequest{Mode: "list", Query: "cancel"})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("body-stall cancel error = %v, want errors.Is(err, context.Canceled) true", err)
	}
	if strings.Contains(err.Error(), partialMarker) {
		t.Fatalf("body-stall cancel error leaked partial body marker: %q", err.Error())
	}
}

func TestMalformedRedirectNeverLeaksLocationToken(t *testing.T) {
	const tokenMarker = "redirect-query-token-secret-abc123"
	var hitsB atomic.Int32
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	locations := []string{
		srvB.URL + "/steal?token=" + tokenMarker,
		"http://127.0.0.1:badport/steal?token=" + tokenMarker,
	}
	for _, loc := range locations {
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusFound)
		}))
		c, err := openviking.New(openviking.Config{BaseURL: srvA.URL, APIKey: "k"})
		if err != nil {
			srvA.Close()
			t.Fatal(err)
		}
		_, found, err := c.ReadFile(context.Background(), "viking://user/u/memories/a.md")
		srvA.Close()
		if err == nil || found {
			t.Fatalf("ReadFile with Location %q: found=%v err=%v, want error and found=false", loc, found, err)
		}
		if strings.Contains(err.Error(), tokenMarker) {
			t.Fatalf("ReadFile error leaked redirect query token: %q", err.Error())
		}
	}
	if hitsB.Load() != 0 {
		t.Fatalf("redirect target received %d requests, want 0", hitsB.Load())
	}
}

func TestReadFileNon404ErrorCodeNotMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"status":"error","result":null,"error":{"code":"NOT_FOUND","message":"not really 404"}}`))
	}))
	defer srv.Close()

	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	fc, found, err := c.ReadFile(context.Background(), "viking://user/u/memories/a.md")
	if err == nil || found {
		t.Fatalf("ReadFile on HTTP 500 with error.code NOT_FOUND = (%+v, %v, %v), want non-nil error and found=false", fc, found, err)
	}
}
