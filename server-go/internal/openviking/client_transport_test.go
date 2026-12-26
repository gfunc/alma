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
