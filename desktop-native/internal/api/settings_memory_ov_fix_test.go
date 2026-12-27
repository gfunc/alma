package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func TestU4FixAPIOVArchiveVersionAndConflict(t *testing.T) {
	var puts atomic.Int32
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			n := puts.Add(1)
			if n == 2 {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"Archive version conflict, reload before saving"}`))
				return
			}
			mu.Lock()
			bodies = append(bodies, m)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"found":true,"content":"saved","version":9,"rel":"USER.md","committed":true,"synced":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"found":true,"content":"loaded","version":8,"rel":"USER.md","synced":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	c := NewClient(srv.URL)
	got, err := c.OVUserFileGet(ctx)
	if err != nil || got.Content != "loaded" || got.Version != 8 || !got.Found || got.Rel != "USER.md" {
		t.Fatalf("OVUserFileGet = %+v err=%v", got, err)
	}
	ver := int64(8)
	saved, err := c.OVUserFilePut(ctx, "saved", &ver)
	if err != nil || saved.Version != 9 || saved.Content != "saved" {
		t.Fatalf("OVUserFilePut = %+v err=%v", saved, err)
	}
	mu.Lock()
	gotBodies := append([]map[string]any(nil), bodies...)
	mu.Unlock()
	if len(gotBodies) != 1 || gotBodies[0]["expectedVersion"] != float64(8) {
		t.Fatalf("PUT body missing expectedVersion=8: %v", gotBodies)
	}
	_, err = c.OVArchiveFilePut(ctx, "memory/2026-12-27.md", "stale", &ver)
	var conflict *MemoryVersionConflictError
	if err == nil || !errors.As(err, &conflict) {
		t.Fatalf("409 must return *MemoryVersionConflictError, got %v", err)
	}
	if puts.Load() != 2 {
		t.Fatalf("409 conflict must not auto-retry: total PUT requests = %d, want 2", puts.Load())
	}

	fgot, err := c.OVArchiveFileGet(ctx, "memory/a b.md")
	if err != nil || fgot.Version != 8 {
		t.Fatalf("OVArchiveFileGet = %+v err=%v", fgot, err)
	}
	if _, err := c.OVArchiveFilePut(ctx, "memory/a.md", "noexp", nil); err != nil {
		t.Fatalf("OVArchiveFilePut unexpected error: %v", err)
	}
}
