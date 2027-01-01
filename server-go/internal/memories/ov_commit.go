package memories

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/openviking"
)

// Budget covers outbox flush retries plus OpenViking's 30s commit lock; callers only wait ovPreCompactWait.
const ovCommitTimeout = 150 * time.Second

var ovPreCompactWait = 3 * time.Second

// Flush and commit run under the after-turn session lock.
func (s *Service) commitOpenViking(ctx context.Context, threadID string) (openviking.CommitResult, error) {
	db := s.ovRawDB()
	if db == nil || !s.ovActive() {
		return openviking.CommitResult{}, nil
	}
	b, sessionID, err := s.ovSessionFor(ctx, db, threadID)
	if err != nil {
		return openviking.CommitResult{}, err
	}
	res := openviking.CommitResult{SessionID: sessionID}
	unlock := s.lockOVSession(b.scopeKey + "\n" + sessionID)
	defer unlock()
	if err := s.appendOpenVikingItemsLocked(ctx, b, db, sessionID, nil); err != nil {
		return res, fmt.Errorf("openviking: outbox flush before commit: %w", err)
	}
	sent, err := ovSessionHasReceipts(db, b.scopeKey, sessionID)
	if err != nil || !sent {
		return res, err
	}
	return b.client.CommitSession(ctx, sessionID)
}

// Threads never appended to OpenViking have no OV session to commit.
func ovSessionHasReceipts(db *sql.DB, scopeKey, sessionID string) (bool, error) {
	var exists int
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM openviking_v2_receipts WHERE scope_key = ? AND session_id = ?)`, scopeKey, sessionID).Scan(&exists)
	return exists != 0, err
}

// PreCompactOpenViking flushes and starts committing the thread's OV session, waiting at most ovPreCompactWait.
// Past that budget the commit keeps running on a detached context (cancel mid-commit interrupts OV's file write phase)
// and compaction proceeds.
func (s *Service) PreCompactOpenViking(threadID string) {
	if !s.ovActive() {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), ovCommitTimeout)
		defer cancel()
		res, err := s.commitOpenViking(ctx, threadID)
		switch {
		case err != nil:
			log.Printf("[Memory] OpenViking pre-compact commit failed: %v", err)
		case res.Archived:
			log.Printf("[Memory] OpenViking pre-compact committed session %s (task %s)", res.SessionID, res.TaskID)
		}
	}()
	timer := time.NewTimer(ovPreCompactWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Printf("[Memory] OpenViking pre-compact commit still running after %v; compaction proceeds", ovPreCompactWait)
	}
}

func (s *Service) ovCommitHTTP(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := jsonBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	threadID, ok := optString(in.Val("threadId"))
	threadID = strings.TrimSpace(threadID)
	if !ok || threadID == "" {
		httpx.Error(w, r, 400, "threadId is required")
		return nil
	}
	res, err := s.commitOpenViking(r.Context(), threadID)
	if err != nil {
		log.Printf("[Memory] OpenViking session commit route error: %v", err)
		httpx.Error(w, r, 502, "OpenViking session commit failed")
		return nil
	}
	out := jsonx.NewObject()
	out.Set("ok", true)
	out.Set("sessionId", res.SessionID)
	out.Set("committed", res.Archived)
	out.Set("skipped", !res.Archived)
	httpx.JSON(w, r, 200, out)
	return nil
}
