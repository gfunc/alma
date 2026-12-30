package openviking_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/alma/server-go/internal/openviking"
)

func TestCommitSessionArchivesAndParsesResult(t *testing.T) {
	const apiKey = "ov-commit-key"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/api/v1/sessions/s%2F1/commit" {
			t.Errorf("request %s %s, want POST /api/v1/sessions/s%%2F1/commit", r.Method, r.URL.EscapedPath())
		}
		if r.Header.Get("X-API-Key") != apiKey {
			t.Errorf("X-API-Key %q", r.Header.Get("X-API-Key"))
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != "{}" {
			t.Errorf("body %q, want {} (archive everything, OpenViking's defaults)", raw)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","result":{"session_id":"s/1","status":"accepted","task_id":"task_9","archive_uri":"viking://user/u/sessions/s/history/archive_002","archived":true,"trace_id":"t"}}`)
	}))
	defer srv.Close()
	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: apiKey})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := c.CommitSession(context.Background(), "s/1")
	if err != nil {
		t.Fatalf("CommitSession: %v", err)
	}
	if res != (openviking.CommitResult{SessionID: "s/1", Archived: true, TaskID: "task_9"}) {
		t.Fatalf("result %+v", res)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hit %d times, want 1", hits.Load())
	}
}

func TestCommitSessionNothingToArchiveIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","result":{"session_id":"abc","status":"skipped","task_id":null,"archive_uri":null,"archived":false,"reason":"no_messages"}}`)
	}))
	defer srv.Close()
	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := c.CommitSession(context.Background(), "abc")
	if err != nil {
		t.Fatalf("CommitSession on an empty session: %v", err)
	}
	if res.Archived || res.TaskID != "" || res.Reason != "no_messages" || res.SessionID != "abc" {
		t.Fatalf("result %+v, want archived=false reason=no_messages", res)
	}
}

func TestCommitSessionEmptyIDRejectedWithoutRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, id := range []string{"", "   "} {
		_, err := c.CommitSession(context.Background(), id)
		if err == nil || !strings.Contains(err.Error(), "sessionID must not be empty") {
			t.Errorf("CommitSession(%q) err=%v, want the empty-id error", id, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("server hit %d times for empty ids, want 0", hits.Load())
	}
}

func TestCommitSessionFailuresAreTypedAndLeakNothing(t *testing.T) {
	const apiKey = "ov-commit-secret"
	const marker = "server-private-marker"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/api/v1/sessions/missing/commit":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"status":"error","error":{"code":"NOT_FOUND","message":"session missing"}}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"status":"error","error":{"code":"LOCK_TIMEOUT","message":"`+marker+` `+apiKey+`"}}`)
		}
	}))
	defer srv.Close()
	c, err := openviking.New(openviking.Config{BaseURL: srv.URL, APIKey: apiKey})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.CommitSession(context.Background(), "missing")
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("unknown session err=%v, want HTTP 404", err)
	}
	_, err = c.CommitSession(context.Background(), "busy")
	if err == nil || !strings.Contains(err.Error(), "HTTP 500 (LOCK_TIMEOUT)") {
		t.Errorf("server failure err=%v, want HTTP 500 with the code", err)
	}
	if err != nil && (strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), marker)) {
		t.Errorf("error leaks the key or the server body: %q", err.Error())
	}
}
