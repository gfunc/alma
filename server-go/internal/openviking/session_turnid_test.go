package openviking_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/openviking"
)

func TestLiveTurnIDLookupBeforeAndAfterArchive(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sid := "turnid-e2e-" + time.Now().Format("150405.000000000")
	t.Cleanup(func() {
		st, _ := rawCall(t, http.MethodDelete, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
		if st != http.StatusOK {
			t.Errorf("cleanup session status %d", st)
		}
	})
	if err := c.EnsureSessionPolicy(ctx, sid, nil); err != nil {
		t.Fatalf("EnsureSessionPolicy: %v", err)
	}
	items := []openviking.TaggedMessage{
		{Role: "user", Content: "hello there", TurnID: "turnid-a-111"},
		{Role: "assistant", Content: "hi back", TurnID: "turnid-b-222"},
	}
	if err := c.AppendTaggedMessages(ctx, sid, items); err != nil {
		t.Fatalf("AppendTaggedMessages: %v", err)
	}
	ids, err := c.SessionTurnIDs(ctx, sid)
	if err != nil {
		t.Fatalf("SessionTurnIDs active: %v", err)
	}
	if !ids["turnid-a-111"] || !ids["turnid-b-222"] || ids["turnid-missing-333"] {
		t.Fatalf("active turn IDs mismatch: %v", ids)
	}

	rawCall(t, http.MethodPost, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid)+"/commit", nil, map[string]any{"keep_recent_count": 0})
	deadline := time.Now().Add(15 * time.Second)
	archivedFound := false
	for time.Now().Before(deadline) {
		ids, err = c.SessionTurnIDs(ctx, sid)
		if err == nil && ids["turnid-a-111"] && ids["turnid-b-222"] {
			archivedFound = true
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !archivedFound {
		t.Fatalf("turn IDs not found via archives after commit: %v (last err=%v)", ids, err)
	}
}
