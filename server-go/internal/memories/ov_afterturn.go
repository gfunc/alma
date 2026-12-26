package memories

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/dbrow"
	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/openviking"
)

const (
	ovHealthModel       = "openviking:session-append"
	ovHealthChosen      = "openviking"
	ovMaxReceiptsKept   = 10000
	ovMaxTurnItems      = 20
	ovMaxPendingItems   = 500
	ovMaxPendingBytes   = 256 * 1024
	ovAppendJobTimeout  = 20 * time.Second
	ovSendTimeout       = 15 * time.Second
	ovPreflightTimeout  = 6 * time.Second
	ovSchemaTimeout     = 5 * time.Second
	ovMaxAppendAttempts = 4
	ovTurnStateMaxAge   = 30 * 24 * time.Hour
)

var (
	ovUncertainSettleWindow = 1500 * time.Millisecond
	ovUncertainResendAfter  = 5 * time.Second
)

type ovAppendItem struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	Content  string `json:"content"`
	Position int64  `json:"-"`
}

type ovPendingRow struct {
	id            string
	turnID        string
	role          string
	content       string
	uncertain     bool
	lastAttemptAt int64
}

type ovThreadTextRow struct {
	id   string
	uiID string
	role string
	text string
	pos  int64
}

func ovAfterTurnPatch() *jsonx.Object {
	p := jsonx.NewObject()
	p.Set("memoryExtracted", true)
	p.Set("memoryExtractedAt", dbrow.Now())
	return p
}

func ovTurnIDFor(scopeKey, sourceRowID string) string {
	sum := sha256.Sum256([]byte("ovturn1:" + scopeKey + ":" + sourceRowID))
	return hex.EncodeToString(sum[:])
}

var ovDDLStatements = []string{
	`CREATE TABLE IF NOT EXISTS openviking_v2_receipts(
		scope_key TEXT NOT NULL,
		session_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		appended_at INTEGER NOT NULL,
		PRIMARY KEY(scope_key, session_id, message_id)
	)`,
	`CREATE TABLE IF NOT EXISTS openviking_v2_pending(
		scope_key TEXT NOT NULL,
		session_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		position INTEGER NOT NULL,
		uncertain INTEGER NOT NULL DEFAULT 0,
		queued_at INTEGER NOT NULL,
		last_attempt_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(scope_key, session_id, message_id)
	)`,
	`CREATE TABLE IF NOT EXISTS openviking_v2_session_meta(
		scope_key TEXT NOT NULL,
		session_id TEXT NOT NULL,
		policy_json TEXT NOT NULL DEFAULT '',
		PRIMARY KEY(scope_key, session_id)
	)`,
	`CREATE TABLE IF NOT EXISTS openviking_v2_turn_state(
		scope_key TEXT NOT NULL,
		thread_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		eligible INTEGER NOT NULL,
		status TEXT NOT NULL,
		position INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY(scope_key, thread_id, message_id)
	)`,
}

func ovPruneOldTurnState(db *sql.DB, cutoffMS int64, maxRows int) (int64, error) {
	res, err := db.Exec(`DELETE FROM openviking_v2_turn_state WHERE rowid IN (
		SELECT rowid FROM openviking_v2_turn_state WHERE updated_at < ? ORDER BY rowid ASC LIMIT ?
	)`, cutoffMS, maxRows)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Service) maybePruneOldTurnState(db *sql.DB, now time.Time) {
	s.ovTurnPruneMu.Lock()
	if !s.ovLastTurnPrune.IsZero() && now.Sub(s.ovLastTurnPrune) < time.Hour {
		s.ovTurnPruneMu.Unlock()
		return
	}
	s.ovLastTurnPrune = now
	s.ovTurnPruneMu.Unlock()
	if _, err := ovPruneOldTurnState(db, now.Add(-ovTurnStateMaxAge).UnixMilli(), 2000); err != nil {
		log.Printf("[Memory] OpenViking turn_state age prune failed: %v", err)
	}
}

func (s *Service) ensureOVTables(db *sql.DB) error {
	if db == nil {
		return errors.New("openviking: sqlite database is nil")
	}
	s.ovSchemaMu.Lock()
	defer s.ovSchemaMu.Unlock()
	if s.ovTablesReady {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ovSchemaTimeout)
	defer cancel()
	for _, q := range ovDDLStatements {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	s.ovTablesReady = true
	return nil
}

func (s *Service) appendOpenVikingItems(ctx context.Context, sessionID string, items []ovAppendItem) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("openviking: sessionID must not be empty")
	}
	db := s.ovRawDB()
	if db == nil {
		return errors.New("openviking: sqlite database is unavailable")
	}
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		return err
	}
	unlock := s.lockOVSession(b.scopeKey + "\n" + sessionID)
	defer unlock()
	return s.appendOpenVikingItemsLocked(ctx, b, db, sessionID, items)
}

func ovInsertReceiptsTx(tx *sql.Tx, scopeKey, sessionID string, items []ovPendingRow, nowMS int64) error {
	for _, it := range items {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO openviking_v2_receipts(scope_key, session_id, message_id, turn_id, appended_at) VALUES (?, ?, ?, ?, ?)`,
			scopeKey, sessionID, it.id, it.turnID, nowMS); err != nil {
			return err
		}
	}
	return nil
}

func ovDeletePendingTx(tx *sql.Tx, scopeKey, sessionID string, items []ovPendingRow) error {
	for _, it := range items {
		if _, err := tx.Exec(`DELETE FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ? AND message_id = ?`,
			scopeKey, sessionID, it.id); err != nil {
			return err
		}
	}
	return nil
}

func ovPruneReceiptsTx(tx *sql.Tx, scopeKey, sessionID string) error {
	_, err := tx.Exec(`DELETE FROM openviking_v2_receipts WHERE scope_key = ? AND session_id = ? AND message_id NOT IN (
		SELECT message_id FROM openviking_v2_receipts WHERE scope_key = ? AND session_id = ? ORDER BY appended_at DESC, rowid DESC LIMIT ?
	)`, scopeKey, sessionID, scopeKey, sessionID, ovMaxReceiptsKept)
	return err
}

func ovLoadPendingRows(db *sql.DB, scopeKey, sessionID string) ([]ovPendingRow, error) {
	rows, err := db.Query(`SELECT message_id, turn_id, role, content, uncertain, last_attempt_at FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ? ORDER BY position ASC, rowid ASC`,
		scopeKey, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ovPendingRow, 0)
	for rows.Next() {
		var r ovPendingRow
		var unc int
		if err := rows.Scan(&r.id, &r.turnID, &r.role, &r.content, &unc, &r.lastAttemptAt); err != nil {
			return nil, err
		}
		r.uncertain = unc != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func ovEnforcePendingBudgetTx(tx *sql.Tx, scopeKey, sessionID string) (int, error) {
	rows, err := tx.Query(`SELECT message_id, LENGTH(content) FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ? ORDER BY position ASC, rowid ASC`,
		scopeKey, sessionID)
	if err != nil {
		return 0, err
	}
	type sizedID struct {
		id  string
		len int
	}
	var all []sizedID
	totalBytes := 0
	for rows.Next() {
		var s sizedID
		if err := rows.Scan(&s.id, &s.len); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, s)
		totalBytes += s.len
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	dropCount := 0
	remainingCount := len(all)
	remainingBytes := totalBytes
	for dropCount < len(all) && (remainingCount > ovMaxPendingItems || remainingBytes > ovMaxPendingBytes) {
		remainingCount--
		remainingBytes -= all[dropCount].len
		dropCount++
	}
	for i := 0; i < dropCount; i++ {
		if _, err := tx.Exec(`DELETE FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ? AND message_id = ?`, scopeKey, sessionID, all[i].id); err != nil {
			return 0, err
		}
	}
	return dropCount, nil
}

func (s *Service) enqueueOpenVikingPendingTx(tx *sql.Tx, scopeKey, sessionID string, items []ovAppendItem) (int, error) {
	var maxPos int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(position), 0) FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ?`, scopeKey, sessionID).Scan(&maxPos); err != nil {
		return 0, err
	}
	nowMS := time.Now().UnixMilli()
	for _, it := range items {
		content := strings.TrimSpace(it.Content)
		if content == "" {
			continue
		}
		id := strings.TrimSpace(it.ID)
		if id == "" {
			sum := sha256.Sum256([]byte(it.Role + "\x00" + content))
			id = hex.EncodeToString(sum[:])
		}
		pos := it.Position
		if pos <= 0 {
			maxPos++
			pos = maxPos
		} else if pos > maxPos {
			maxPos = pos
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO openviking_v2_pending(scope_key, session_id, message_id, turn_id, role, content, position, uncertain, queued_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
			scopeKey, sessionID, id, ovTurnIDFor(scopeKey, id), it.Role, content, pos, nowMS); err != nil {
			return 0, err
		}
	}
	dropped, err := ovEnforcePendingBudgetTx(tx, scopeKey, sessionID)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(`DELETE FROM openviking_v2_pending WHERE scope_key = ? AND session_id = ? AND message_id IN (
		SELECT message_id FROM openviking_v2_receipts WHERE scope_key = ? AND session_id = ?
	)`, scopeKey, sessionID, scopeKey, sessionID)
	return dropped, err
}

func (s *Service) commitConfirmedOpenVikingItems(db *sql.DB, scopeKey, sessionID string, items []ovPendingRow) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := ovInsertReceiptsTx(tx, scopeKey, sessionID, items, time.Now().UnixMilli()); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := ovDeletePendingTx(tx, scopeKey, sessionID, items); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := ovPruneReceiptsTx(tx, scopeKey, sessionID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) harvestLandedTurnIDs(db *sql.DB, scopeKey, sessionID string, turnIDs map[string]bool) (int, error) {
	if len(turnIDs) == 0 {
		return 0, nil
	}
	pending, err := ovLoadPendingRows(db, scopeKey, sessionID)
	if err != nil {
		return 0, err
	}
	landed := make([]ovPendingRow, 0, len(pending))
	for _, r := range pending {
		if turnIDs[r.turnID] {
			landed = append(landed, r)
		}
	}
	if len(landed) == 0 {
		return 0, nil
	}
	if err := s.commitConfirmedOpenVikingItems(db, scopeKey, sessionID, landed); err != nil {
		return 0, err
	}
	return len(landed), nil
}

func ovPreflightTurnIDs(ctx context.Context, c *openviking.Client, sessionID string) (map[string]bool, error) {
	pctx, cancel := context.WithTimeout(ctx, ovPreflightTimeout)
	defer cancel()
	ids, err := c.SessionTurnIDs(pctx, sessionID)
	if err == nil {
		return ids, nil
	}
	_, found, serr := c.SessionInfo(pctx, sessionID)
	if serr == nil && !found {
		return map[string]bool{}, nil
	}
	return nil, err
}

func ovSendErrorAmbiguous(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	msg := err.Error()
	if strings.Contains(msg, "transport error") || strings.Contains(msg, "acknowledgement mismatch") {
		return true
	}
	if strings.Contains(msg, "HTTP ") {
		return false
	}
	return true
}

func (s *Service) markPendingUncertain(db *sql.DB, scopeKey, sessionID string, items []ovPendingRow, uncertain bool) error {
	val := 0
	if uncertain {
		val = 1
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	for _, it := range items {
		if _, err := tx.Exec(`UPDATE openviking_v2_pending SET uncertain = ? WHERE scope_key = ? AND session_id = ? AND message_id = ?`,
			val, scopeKey, sessionID, it.id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) appendOpenVikingItemsLocked(ctx context.Context, b *ovBackend, db *sql.DB, sessionID string, newItems []ovAppendItem) error {
	if err := s.ensureOVTables(db); err != nil {
		return err
	}

	if len(newItems) > 0 {
		var dropped int
		err := writeTx(ctx, db, func(tx *sql.Tx) error {
			var err error
			dropped, err = s.enqueueOpenVikingPendingTx(tx, b.scopeKey, sessionID, newItems)
			return err
		})
		if err != nil {
			return err
		}
		if dropped > 0 {
			log.Printf("[Memory] OpenViking pending queue for session %s exceeded budget; dropped %d oldest unconfirmed items", sessionID, dropped)
		}
	}

	for attempt := 1; attempt <= ovMaxAppendAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		queue, err := ovLoadPendingRows(db, b.scopeKey, sessionID)
		if err != nil {
			return err
		}
		if len(queue) == 0 {
			return nil
		}

		turnIDs, perr := ovPreflightTurnIDs(ctx, b.client, sessionID)
		if perr != nil {
			return fmt.Errorf("openviking: turn_id preflight failed; %d items kept pending without resend: %w", len(queue), perr)
		}
		if _, err := s.harvestLandedTurnIDs(db, b.scopeKey, sessionID, turnIDs); err != nil {
			return err
		}
		queue, err = ovLoadPendingRows(db, b.scopeKey, sessionID)
		if err != nil {
			return err
		}
		if len(queue) == 0 {
			return nil
		}

		hasUncertain := false
		for _, r := range queue {
			if r.uncertain {
				hasUncertain = true
				break
			}
		}
		if hasUncertain {
			deadline := time.Now().Add(ovUncertainSettleWindow)
			for time.Now().Before(deadline) {
				timer := time.NewTimer(100 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), ovPreflightTimeout)
				ids, perr := ovPreflightTurnIDs(rctx, b.client, sessionID)
				rcancel()
				if perr == nil {
					if _, herr := s.harvestLandedTurnIDs(db, b.scopeKey, sessionID, ids); herr != nil {
						return herr
					}
				}
				queue, err = ovLoadPendingRows(db, b.scopeKey, sessionID)
				if err != nil {
					return err
				}
				anyUnc := false
				for _, r := range queue {
					if r.uncertain {
						anyUnc = true
						break
					}
				}
				if !anyUnc {
					break
				}
			}
			if len(queue) == 0 {
				return nil
			}
		}

		hasAgedUncertain := false
		nowMS := time.Now().UnixMilli()
		minAgeMS := int64(ovUncertainResendAfter / time.Millisecond)
		for _, r := range queue {
			if r.uncertain && nowMS-r.lastAttemptAt >= minAgeMS {
				hasAgedUncertain = true
				break
			}
		}
		if hasAgedUncertain {
			ids, perr := ovPreflightTurnIDs(ctx, b.client, sessionID)
			if perr != nil {
				return fmt.Errorf("openviking: pre-resend turn_id preflight failed; keeping aged pending items: %w", perr)
			}
			if _, err := s.harvestLandedTurnIDs(db, b.scopeKey, sessionID, ids); err != nil {
				return err
			}
			queue, err = ovLoadPendingRows(db, b.scopeKey, sessionID)
			if err != nil {
				return err
			}
			if len(queue) == 0 {
				return nil
			}
			nowMS = time.Now().UnixMilli()
		}

		sendList := make([]ovPendingRow, 0, len(queue))
		for _, r := range queue {
			if !r.uncertain || nowMS-r.lastAttemptAt >= minAgeMS {
				sendList = append(sendList, r)
			}
		}
		if len(sendList) == 0 {
			return fmt.Errorf("openviking: %d unconfirmed session items still missing after turn_id preflight; kept pending for next turn/reconcile tick", len(queue))
		}

		stampRows := make([]string, 0, len(sendList))
		for _, r := range sendList {
			stampRows = append(stampRows, r.id)
		}
		txStamp, err := db.Begin()
		if err != nil {
			return err
		}
		for _, id := range stampRows {
			if _, err := txStamp.Exec(`UPDATE openviking_v2_pending SET last_attempt_at = ? WHERE scope_key = ? AND session_id = ? AND message_id = ?`,
				nowMS, b.scopeKey, sessionID, id); err != nil {
				_ = txStamp.Rollback()
				return err
			}
		}
		if err := txStamp.Commit(); err != nil {
			return err
		}

		tagged := make([]openviking.TaggedMessage, len(sendList))
		for i, it := range sendList {
			tagged[i] = openviking.TaggedMessage{Role: it.role, Content: it.content, TurnID: it.turnID}
		}
		sendCtx, cancelSend := context.WithTimeout(ctx, ovSendTimeout)
		aerr := b.client.AppendTaggedMessages(sendCtx, sessionID, tagged)
		cancelSend()

		if aerr == nil {
			if err := s.commitConfirmedOpenVikingItems(db, b.scopeKey, sessionID, sendList); err != nil {
				return err
			}
			if len(sendList) == len(queue) {
				return nil
			}
			continue
		}

		ambiguous := ovSendErrorAmbiguous(aerr)
		if err := s.markPendingUncertain(db, b.scopeKey, sessionID, sendList, ambiguous); err != nil {
			return err
		}

		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), ovPreflightTimeout)
		ids, hperr := ovPreflightTurnIDs(rctx, b.client, sessionID)
		rcancel()
		if hperr != nil {
			return fmt.Errorf("openviking: append failed and turn_id preflight failed; %d items kept pending without blind retry: %w", len(queue), hperr)
		}
		if _, err := s.harvestLandedTurnIDs(db, b.scopeKey, sessionID, ids); err != nil {
			return err
		}
		remaining, err := ovLoadPendingRows(db, b.scopeKey, sessionID)
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			return nil
		}
		if ambiguous {
			return fmt.Errorf("openviking: session append outcome uncertain after transport close; %d items pending turn_id reconciliation: %w", len(remaining), aerr)
		}
		if attempt < ovMaxAppendAttempts {
			timer := time.NewTimer(time.Duration(50*attempt) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return errors.New("openviking: session append incomplete after bounded attempts; unconfirmed items remain pending")
}

type ovRawThreadRow struct {
	rowid     int64
	storageID string
	role      string
	uiID      string
	text      string
	okText    bool
}

func ovReadThreadTextRows(ctx context.Context, db *sql.DB, threadID string) ([]ovThreadTextRow, int, error) {
	rows, err := db.QueryContext(ctx, `SELECT rowid, id, message FROM chat_messages WHERE thread_id = ? ORDER BY "timestamp" ASC, rowid ASC`, threadID)
	if err != nil {
		return nil, 0, nil
	}
	defer rows.Close()
	rawCount := 0
	out := make([]ovThreadTextRow, 0)
	for rows.Next() {
		var rr ovRawThreadRow
		var rawMsg string
		if err := rows.Scan(&rr.rowid, &rr.storageID, &rawMsg); err != nil {
			return nil, rawCount, err
		}
		rawCount++
		v, perr := jsonx.Parse([]byte(rawMsg))
		if perr != nil {
			continue
		}
		mo, ok := jsonx.AsObject(v)
		if !ok {
			continue
		}
		role, _ := mo.Val("role").(string)
		if role != "user" && role != "assistant" {
			continue
		}
		parts, _ := mo.Val("parts").([]any)
		t, ok := uiText(parts)
		if !ok || strings.TrimSpace(t) == "" {
			continue
		}
		uiID, _ := mo.Val("id").(string)
		out = append(out, ovThreadTextRow{id: rr.storageID, uiID: uiID, role: role, text: strings.TrimSpace(t), pos: rr.rowid})
	}
	return out, rawCount, rows.Err()
}

func ovFallbackTextRows(ctx context.Context, in TurnMemory) ([]ovThreadTextRow, error) {
	if in.Messages == nil {
		return nil, nil
	}
	msgs, err := in.Messages(ctx, in.HostZone)
	if err != nil {
		return nil, err
	}
	out := make([]ovThreadTextRow, 0, len(msgs))
	for i, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		t, ok := uiText(m.Parts)
		if !ok || strings.TrimSpace(t) == "" {
			continue
		}
		t = strings.TrimSpace(t)
		id, _ := m.ID.(string)
		if id == "" {
			sum := sha256.Sum256([]byte(m.Role + "\x00" + t))
			id = hex.EncodeToString(sum[:])
		}
		out = append(out, ovThreadTextRow{id: id, uiID: id, role: m.Role, text: t, pos: int64(i + 1)})
	}
	return out, nil
}

func ovResolveTargetIndex(rows []ovThreadTextRow, threadID, targetID string) int {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return -1
	}
	collect := func(match func(ovThreadTextRow) bool) []int {
		var idxs []int
		for i, r := range rows {
			if match(r) {
				idxs = append(idxs, i)
			}
		}
		return idxs
	}
	if idxs := collect(func(r ovThreadTextRow) bool { return r.id == targetID }); len(idxs) == 1 {
		return idxs[0]
	} else if len(idxs) > 1 {
		return -1
	}
	if idxs := collect(func(r ovThreadTextRow) bool { return r.uiID != "" && r.uiID == targetID }); len(idxs) == 1 {
		return idxs[0]
	} else if len(idxs) > 1 {
		return -1
	}
	short := targetID
	if threadID != "" {
		if strings.HasPrefix(targetID, threadID+"--") {
			short = strings.TrimPrefix(targetID, threadID+"--")
		}
	}
	idxs := collect(func(r ovThreadTextRow) bool {
		if strings.HasSuffix(r.id, "--"+targetID) {
			return true
		}
		return short != "" && r.uiID == short
	})
	if len(idxs) == 1 {
		return idxs[0]
	}
	return -1
}

func (s *Service) afterTurnOpenViking(ctx context.Context, db *sql.DB, in TurnMemory) (*jsonx.Object, error) {
	if db == nil {
		return nil, nil
	}
	jctx, cancel := context.WithTimeout(ctx, ovAppendJobTimeout)
	defer cancel()

	var inc sql.NullInt64
	switch err := db.QueryRow(`SELECT "is_incognito" FROM "chat_threads" WHERE "id" = ? LIMIT 1`, in.ThreadID).Scan(&inc); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		log.Printf("[Memory] OpenViking AfterTurn thread check failed: %v", err)
		return nil, nil
	}
	threadIncognito := inc.Valid && inc.Int64 != 0
	eligible := !threadIncognito && jsonx.Truthy(memSetting(db, "enabled", true)) && jsonx.Truthy(memSetting(db, "autoSummarize", true))

	rows, rawCount, err := ovReadThreadTextRows(jctx, db, in.ThreadID)
	if err != nil {
		log.Printf("[Memory] OpenViking AfterTurn message read failed: %v", err)
		return nil, nil
	}
	if rawCount == 0 {
		rows, err = ovFallbackTextRows(jctx, in)
		if err != nil {
			log.Printf("[Memory] OpenViking AfterTurn fallback message read failed: %v", err)
			return nil, nil
		}
	}

	endIdx := ovResolveTargetIndex(rows, in.ThreadID, in.MessageID)
	if endIdx < 0 && rawCount > 0 {
		for retry := 0; retry < 2 && endIdx < 0; retry++ {
			timer := time.NewTimer(50 * time.Millisecond)
			select {
			case <-jctx.Done():
				timer.Stop()
				return nil, nil
			case <-timer.C:
			}
			rows, rawCount, err = ovReadThreadTextRows(jctx, db, in.ThreadID)
			if err == nil {
				endIdx = ovResolveTargetIndex(rows, in.ThreadID, in.MessageID)
			}
		}
	}
	if endIdx < 0 {
		log.Printf("[Memory] OpenViking AfterTurn target message %q not found in thread %s; left unprocessed without advancing state", in.MessageID, in.ThreadID)
		return nil, nil
	}

	uIdx := -1
	for j := endIdx; j >= 0; j-- {
		if rows[j].role == "user" {
			uIdx = j
			break
		}
	}
	start := endIdx
	if uIdx >= 0 && uIdx < endIdx {
		start = uIdx
	}
	window := rows[start : endIdx+1]
	if len(window) > ovMaxTurnItems {
		window = window[len(window)-ovMaxTurnItems:]
	}

	if err := s.ensureOVTables(db); err != nil {
		log.Printf("[Memory] OpenViking state tables init failed: %v", err)
		s.extractFailed(ovHealthChosen, ovHealthModel, "", err)
		return nil, nil
	}

	s.maybePruneOldTurnState(db, time.Now())

	b, err := s.ovBackendFor(jctx, db)
	if err != nil {
		if !eligible {
			log.Printf("[Memory] OpenViking AfterTurn backend unavailable on skipped turn (state markers omitted): %v", err)
			return ovAfterTurnPatch(), nil
		}
		log.Printf("[Memory] OpenViking AfterTurn backend unavailable: %v", err)
		s.extractFailed(ovHealthChosen, ovHealthModel, "", err)
		return nil, nil
	}

	botID := ""
	if s.ThreadBot != nil && in.ThreadID != "" {
		botID, _ = s.ThreadBot(jctx, in.ThreadID)
	}
	sessionID := b.paths.SessionID(botID, in.ThreadID)
	nowMS := time.Now().UnixMilli()

	unlock := s.lockOVSession(b.scopeKey + "\n" + sessionID)
	defer unlock()

	if !eligible {
		err := writeTx(jctx, db, func(tx *sql.Tx) error {
			for _, w := range window {
				if _, err := tx.Exec(`INSERT INTO openviking_v2_turn_state(scope_key, thread_id, message_id, eligible, status, position, updated_at)
					VALUES (?, ?, ?, 0, 'skipped', ?, ?)
					ON CONFLICT(scope_key, thread_id, message_id) DO NOTHING`,
					b.scopeKey, in.ThreadID, w.id, w.pos, nowMS); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			log.Printf("[Memory] OpenViking skipped turn state write failed: %v", err)
		}
		return ovAfterTurnPatch(), nil
	}

	err = writeTx(jctx, db, func(tx *sql.Tx) error {
		skippedSet := make(map[string]bool, len(window))
		for _, w := range window {
			var status string
			qerr := tx.QueryRow(`SELECT status FROM openviking_v2_turn_state WHERE scope_key = ? AND thread_id = ? AND message_id = ?`,
				b.scopeKey, in.ThreadID, w.id).Scan(&status)
			if qerr == nil && status == "skipped" {
				skippedSet[w.id] = true
			}
		}
		for _, w := range window {
			if _, err := tx.Exec(`INSERT INTO openviking_v2_turn_state(scope_key, thread_id, message_id, eligible, status, position, updated_at)
				VALUES (?, ?, ?, 1, 'queued', ?, ?)
				ON CONFLICT(scope_key, thread_id, message_id) DO NOTHING`,
				b.scopeKey, in.ThreadID, w.id, w.pos, nowMS); err != nil {
				return err
			}
		}
		enq := make([]ovAppendItem, 0, len(window))
		for _, w := range window {
			if !skippedSet[w.id] {
				enq = append(enq, ovAppendItem{ID: w.id, Role: w.role, Content: w.text, Position: w.pos})
			}
		}
		_, err := s.enqueueOpenVikingPendingTx(tx, b.scopeKey, sessionID, enq)
		return err
	})
	if err != nil {
		log.Printf("[Memory] OpenViking turn enqueue failed: %v", err)
		s.extractFailed(ovHealthChosen, ovHealthModel, "", err)
		return nil, nil
	}

	polMap := OpenVikingSettingsFromDB(db).CommitPolicy.Map()
	polJSON, err := json.Marshal(polMap)
	if err != nil {
		return nil, nil
	}
	var storedPolicy string
	hasMetaRow := true
	switch err := db.QueryRow(`SELECT policy_json FROM openviking_v2_session_meta WHERE scope_key = ? AND session_id = ?`, b.scopeKey, sessionID).Scan(&storedPolicy); {
	case errors.Is(err, sql.ErrNoRows):
		hasMetaRow = false
	case err != nil:
		log.Printf("[Memory] OpenViking session meta read failed: %v", err)
	}
	if !hasMetaRow || storedPolicy != string(polJSON) {
		pctx, pcancel := context.WithTimeout(jctx, 10*time.Second)
		perr := b.client.EnsureSessionPolicy(pctx, sessionID, polMap)
		pcancel()
		if perr != nil {
			log.Printf("[Memory] OpenViking ensure session policy failed: %v", perr)
			s.extractFailed(ovHealthChosen, ovHealthModel, "", perr)
			return nil, nil
		}
		if _, err := db.Exec(`INSERT INTO openviking_v2_session_meta(scope_key, session_id, policy_json) VALUES (?, ?, ?)
			ON CONFLICT(scope_key, session_id) DO UPDATE SET policy_json = excluded.policy_json`,
			b.scopeKey, sessionID, string(polJSON)); err != nil {
			log.Printf("[Memory] OpenViking policy receipt write failed: %v", err)
		}
	}

	if err := s.appendOpenVikingItemsLocked(jctx, b, db, sessionID, nil); err != nil {
		log.Printf("[Memory] OpenViking session append failed: %v", err)
		s.extractFailed(ovHealthChosen, ovHealthModel, "", err)
		return nil, nil
	}
	s.extractWorked()
	return ovAfterTurnPatch(), nil
}

func (s *Service) ovAfterTurnHTTP(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	if !s.ovActive() {
		httpx.Error(w, r, 400, "OpenViking AfterTurn requires memory.source to be openviking")
		return nil
	}
	in, ok := jsonBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	threadID, ok1 := optString(in.Val("threadId"))
	msgID, ok2 := optString(in.Val("messageId"))
	threadID = strings.TrimSpace(threadID)
	msgID = strings.TrimSpace(msgID)
	if !ok1 || !ok2 || threadID == "" || msgID == "" {
		httpx.Error(w, r, 400, "threadId and messageId are required")
		return nil
	}
	patch, err := s.AfterTurn(r.Context(), TurnMemory{ThreadID: threadID, MessageID: msgID, HostZone: "UTC"})
	if err != nil {
		log.Printf("[Memory] OpenViking ov-afterturn route error: %v", err)
		httpx.Error(w, r, 502, "OpenViking AfterTurn failed")
		return nil
	}
	if patch == nil || patch.Val("memoryExtracted") != true {
		httpx.Error(w, r, 503, "OpenViking session append not confirmed")
		return nil
	}
	out := patch.Clone()
	out.Set("ok", true)
	httpx.JSON(w, r, 200, out)
	return nil
}
