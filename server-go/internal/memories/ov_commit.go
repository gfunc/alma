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

// ovCommitTimeout outlives both of OpenViking's own bounds on a commit: its
// session lock wait (30s) and the client's request timeout (30s).
const ovCommitTimeout = 45 * time.Second

// ovPreCompactWait is how long a compaction waits for its OpenViking commit
// before going on; the commit then finishes on its own.
var ovPreCompactWait = 3 * time.Second

// commitOpenViking flushes the thread's outbox to OpenViking, then commits
// (archives) the session, both under the session lock after-turn appends
// take, so nothing is appended between the flush and the commit. Nothing is
// sent when OpenViking is not the memory source or the thread never reached
// it: Archived is false then, as it is when OpenViking had nothing to archive.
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

// ovSessionHasReceipts reports whether Alma ever appended to the session. A
// thread that never did (incognito, memory off) has nothing to commit, and
// OpenViking does not know the session.
func ovSessionHasReceipts(db *sql.DB, scopeKey, sessionID string) (bool, error) {
	var exists int
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM openviking_v2_receipts WHERE scope_key = ? AND session_id = ?)`, scopeKey, sessionID).Scan(&exists)
	return exists != 0, err
}

// PreCompactOpenViking is the turns runner's PreCompact hook: commit the
// thread's OpenViking session before Alma persists a compaction, so
// OpenViking archives the transcript Alma is about to fold into a summary.
// It waits up to ovPreCompactWait; past that the compaction goes on and the
// commit finishes on its own, on a context of its own so a stopped turn
// cannot cancel it. Failures are logged, never returned: memory must not
// fail or stall a compaction.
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
