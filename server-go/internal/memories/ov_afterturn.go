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
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/dbrow"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/openviking"
)

const (
	ovHealthModel     = "openviking:session-append"
	ovHealthChosen    = "openviking"
	ovMaxReceiptsKept = 10000
	ovMaxTurnItems    = 20
)

type ovAppendItem struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Content string `json:"content"`
}

func ovAfterTurnPatch() *jsonx.Object {
	p := jsonx.NewObject()
	p.Set("memoryExtracted", true)
	p.Set("memoryExtractedAt", dbrow.Now())
	return p
}

func (s *Service) ensureOVTables(db *sql.DB) error {
	if db == nil {
		return errors.New("openviking: sqlite database is nil")
	}
	s.ovSchemaOnce.Do(func() {
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS openviking_appended_messages(
				session_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				appended_at INTEGER NOT NULL,
				PRIMARY KEY(session_id, message_id)
			)`,
			`CREATE TABLE IF NOT EXISTS openviking_session_meta(
				session_id TEXT PRIMARY KEY,
				policy_json TEXT NOT NULL,
				last_message_id TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE TABLE IF NOT EXISTS openviking_pending_appends(
				session_id TEXT PRIMARY KEY,
				base_total INTEGER NOT NULL,
				items_json TEXT NOT NULL,
				updated_at INTEGER NOT NULL
			)`,
		}
		for _, q := range stmts {
			if _, err := db.Exec(q); err != nil {
				s.ovSchemaErr = err
				return
			}
		}
	})
	return s.ovSchemaErr
}

func ovSessionTotalCtx(ctx context.Context, c *openviking.Client, sessionID string) (int, error) {
	info, found, err := c.SessionInfo(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, nil
	}
	return info.TotalMessageCount, nil
}

func ovReconcileSessionTotal(ctx context.Context, c *openviking.Client, sessionID string) (int, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return ovSessionTotalCtx(rctx, c, sessionID)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func ovInsertReceiptsTx(tx *sql.Tx, sessionID string, items []ovAppendItem, nowMS int64) error {
	for _, it := range items {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO openviking_appended_messages(session_id, message_id, appended_at) VALUES (?, ?, ?)`, sessionID, it.ID, nowMS); err != nil {
			return err
		}
	}
	return nil
}

func ovTouchLastMessageTx(tx *sql.Tx, sessionID, lastID string) error {
	if lastID == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO openviking_session_meta(session_id, policy_json, last_message_id) VALUES (?, '', ?)
		ON CONFLICT(session_id) DO UPDATE SET last_message_id = excluded.last_message_id`, sessionID, lastID)
	return err
}

func ovPruneReceiptsTx(tx *sql.Tx, sessionID string) error {
	_, err := tx.Exec(`DELETE FROM openviking_appended_messages WHERE session_id = ? AND message_id NOT IN (
		SELECT message_id FROM openviking_appended_messages WHERE session_id = ? ORDER BY appended_at DESC, rowid DESC LIMIT ?
	)`, sessionID, sessionID, ovMaxReceiptsKept)
	return err
}

func ovSavePendingRow(db *sql.DB, sessionID string, baseTotal int, items []ovAppendItem) error {
	b, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT OR REPLACE INTO openviking_pending_appends(session_id, base_total, items_json, updated_at) VALUES (?, ?, ?, ?)`,
		sessionID, baseTotal, string(b), time.Now().UnixMilli())
	return err
}

func ovLoadPendingRow(db *sql.DB, sessionID string) (int, []ovAppendItem, bool, error) {
	var baseTotal int
	var raw string
	err := db.QueryRow(`SELECT base_total, items_json FROM openviking_pending_appends WHERE session_id = ?`, sessionID).Scan(&baseTotal, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	var items []ovAppendItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return 0, nil, false, fmt.Errorf("openviking: decode pending batch: %w", err)
	}
	return baseTotal, items, true, nil
}

func ovReceiptedIDs(db *sql.DB, sessionID string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT message_id FROM openviking_appended_messages WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Service) appendOpenVikingItems(ctx context.Context, sessionID string, items []ovAppendItem) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("openviking: sessionID must not be empty")
	}
	unlock := s.lockOVSession(sessionID)
	defer unlock()
	db := s.ovRawDB()
	if db == nil {
		return errors.New("openviking: sqlite database is unavailable")
	}
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		return err
	}
	return s.appendOpenVikingItemsLocked(ctx, b, db, sessionID, items)
}

func (s *Service) appendOpenVikingItemsLocked(ctx context.Context, b *ovBackend, db *sql.DB, sessionID string, newItems []ovAppendItem) error {
	if err := s.ensureOVTables(db); err != nil {
		return err
	}

	remainingPending := []ovAppendItem(nil)
	baseTotal, pendItems, hasPend, err := ovLoadPendingRow(db, sessionID)
	if err != nil {
		return err
	}
	if hasPend {
		if len(pendItems) == 0 {
			if _, err := db.Exec(`DELETE FROM openviking_pending_appends WHERE session_id = ?`, sessionID); err != nil {
				return err
			}
		} else {
			curTotal, err := ovReconcileSessionTotal(ctx, b.client, sessionID)
			if err != nil {
				return fmt.Errorf("openviking: pending batch reconciliation failed: %w", err)
			}
			landed := clampInt(curTotal-baseTotal, 0, len(pendItems))
			rest := pendItems[landed:]
			restJSON, err := json.Marshal(rest)
			if err != nil {
				return err
			}
			tx, err := db.Begin()
			if err != nil {
				return err
			}
			err = func() error {
				if landed > 0 {
					nowMS := time.Now().UnixMilli()
					if err := ovInsertReceiptsTx(tx, sessionID, pendItems[:landed], nowMS); err != nil {
						return err
					}
					if err := ovTouchLastMessageTx(tx, sessionID, pendItems[landed-1].ID); err != nil {
						return err
					}
					if err := ovPruneReceiptsTx(tx, sessionID); err != nil {
						return err
					}
				}
				if len(rest) == 0 {
					if _, err := tx.Exec(`DELETE FROM openviking_pending_appends WHERE session_id = ?`, sessionID); err != nil {
						return err
					}
				} else {
					if _, err := tx.Exec(`INSERT OR REPLACE INTO openviking_pending_appends(session_id, base_total, items_json, updated_at) VALUES (?, ?, ?, ?)`,
						sessionID, curTotal, string(restJSON), time.Now().UnixMilli()); err != nil {
						return err
					}
				}
				return nil
			}()
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			remainingPending = rest
		}
	}

	receipted, err := ovReceiptedIDs(db, sessionID)
	if err != nil {
		return err
	}
	queue := make([]ovAppendItem, 0, len(remainingPending)+len(newItems))
	inQueue := make(map[string]bool)
	addItem := func(it ovAppendItem) {
		if strings.TrimSpace(it.Content) == "" {
			return
		}
		if it.ID == "" {
			sum := sha256.Sum256([]byte(it.Role + "\x00" + it.Content))
			it.ID = hex.EncodeToString(sum[:])
		}
		if receipted[it.ID] || inQueue[it.ID] {
			return
		}
		inQueue[it.ID] = true
		queue = append(queue, it)
	}
	for _, it := range remainingPending {
		addItem(it)
	}
	for _, it := range newItems {
		addItem(it)
	}

	const maxAttempts = 4
	for attempt := 1; attempt <= maxAttempts && len(queue) > 0; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		beforeTotal, err := ovSessionTotalCtx(ctx, b.client, sessionID)
		if err != nil {
			return fmt.Errorf("openviking: pre-append session info failed before send: %w", err)
		}
		if err := ovSavePendingRow(db, sessionID, beforeTotal, queue); err != nil {
			return err
		}

		msgs := make([]openviking.Message, len(queue))
		for i, it := range queue {
			msgs[i] = openviking.Message{Role: it.Role, Content: it.Content}
		}
		sendCtx, cancelSend := context.WithTimeout(ctx, 15*time.Second)
		aerr := b.client.AppendSessionMessages(sendCtx, sessionID, msgs)
		cancelSend()

		if aerr == nil {
			tx, err := db.Begin()
			if err != nil {
				return err
			}
			err = func() error {
				if err := ovInsertReceiptsTx(tx, sessionID, queue, time.Now().UnixMilli()); err != nil {
					return err
				}
				if err := ovTouchLastMessageTx(tx, sessionID, queue[len(queue)-1].ID); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM openviking_pending_appends WHERE session_id = ?`, sessionID); err != nil {
					return err
				}
				return ovPruneReceiptsTx(tx, sessionID)
			}()
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			return nil
		}

		afterTotal, serr := ovReconcileSessionTotal(ctx, b.client, sessionID)
		if serr != nil {
			return fmt.Errorf("openviking: append outcome uncertain (partial=%d): %w", appendConfirmedOf(aerr), serr)
		}
		landed := clampInt(afterTotal-beforeTotal, 0, len(queue))
		rest := queue[landed:]
		restJSON, err := json.Marshal(rest)
		if err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		err = func() error {
			if landed > 0 {
				nowMS := time.Now().UnixMilli()
				if err := ovInsertReceiptsTx(tx, sessionID, queue[:landed], nowMS); err != nil {
					return err
				}
				if err := ovTouchLastMessageTx(tx, sessionID, queue[landed-1].ID); err != nil {
					return err
				}
				if err := ovPruneReceiptsTx(tx, sessionID); err != nil {
					return err
				}
			}
			if len(rest) == 0 {
				if _, err := tx.Exec(`DELETE FROM openviking_pending_appends WHERE session_id = ?`, sessionID); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(`INSERT OR REPLACE INTO openviking_pending_appends(session_id, base_total, items_json, updated_at) VALUES (?, ?, ?, ?)`,
					sessionID, afterTotal, string(restJSON), time.Now().UnixMilli()); err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		queue = rest
		if len(queue) == 0 {
			return nil
		}
		if attempt < maxAttempts {
			timer := time.NewTimer(time.Duration(50*attempt) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	if len(queue) > 0 {
		return errors.New("openviking: session append incomplete after bounded retries; unconfirmed tail queued for next turn")
	}
	return nil
}

func appendConfirmedOf(err error) int {
	var pe *openviking.AppendPartialError
	if errors.As(err, &pe) {
		return pe.Confirmed
	}
	return 0
}

func (s *Service) afterTurnOpenViking(ctx context.Context, db *sql.DB, in TurnMemory) (*jsonx.Object, error) {
	var incognito sql.NullInt64
	switch err := db.QueryRowContext(ctx, `SELECT "is_incognito" FROM "chat_threads" WHERE "id" = ? LIMIT 1`, in.ThreadID).Scan(&incognito); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		log.Printf("[Memory] OpenViking AfterTurn thread check failed: %v", err)
		return nil, nil
	}
	if incognito.Valid && incognito.Int64 != 0 {
		log.Printf("[Memory] Skipping OpenViking session append - thread %s is in incognito mode", in.ThreadID)
		return ovAfterTurnPatch(), nil
	}
	if !jsonx.Truthy(memSetting(db, "enabled", true)) || !jsonx.Truthy(memSetting(db, "autoSummarize", true)) {
		log.Print("[Memory] Skipping OpenViking session append - memory disabled or auto-summarize off")
		return ovAfterTurnPatch(), nil
	}
	if err := s.ensureOVTables(db); err != nil {
		log.Printf("[Memory] OpenViking receipt tables init failed: %v", err)
		return nil, nil
	}
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		log.Printf("[Memory] OpenViking AfterTurn backend unavailable: %v", err)
		s.extractFailed(ovHealthChosen, ovHealthModel, "", err)
		return nil, nil
	}
	if in.Messages == nil {
		return nil, nil
	}
	messages, err := in.Messages(ctx, in.HostZone)
	if err != nil {
		log.Printf("[Memory] OpenViking AfterTurn message read failed: %v", err)
		return nil, nil
	}

	botID := ""
	if s.ThreadBot != nil && in.ThreadID != "" {
		botID, _ = s.ThreadBot(ctx, in.ThreadID)
	}
	sessionID := b.paths.SessionID(botID, in.ThreadID)

	unlock := s.lockOVSession(sessionID)
	defer unlock()

	polMap := OpenVikingSettingsFromDB(db).CommitPolicy.Map()
	polJSON, err := json.Marshal(polMap)
	if err != nil {
		return nil, nil
	}
	var storedPolicy string
	hasMetaRow := true
	switch err := db.QueryRow(`SELECT policy_json FROM openviking_session_meta WHERE session_id = ?`, sessionID).Scan(&storedPolicy); {
	case errors.Is(err, sql.ErrNoRows):
		hasMetaRow = false
	case err != nil:
		log.Printf("[Memory] OpenViking session meta read failed: %v", err)
		return nil, nil
	}
	if !hasMetaRow || storedPolicy != string(polJSON) {
		pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
		perr := b.client.EnsureSessionPolicy(pctx, sessionID, polMap)
		pcancel()
		if perr != nil {
			log.Printf("[Memory] OpenViking ensure session policy failed: %v", perr)
			s.extractFailed(ovHealthChosen, ovHealthModel, "", perr)
			return nil, nil
		}
		if _, err := db.Exec(`INSERT INTO openviking_session_meta(session_id, policy_json, last_message_id) VALUES (?, ?, '') ON CONFLICT(session_id) DO UPDATE SET policy_json = excluded.policy_json`,
			sessionID, string(polJSON)); err != nil {
			log.Printf("[Memory] OpenViking policy receipt write failed: %v", err)
		}
	}

	lastMessageID := ""
	if err := db.QueryRow(`SELECT last_message_id FROM openviking_session_meta WHERE session_id = ?`, sessionID).Scan(&lastMessageID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("[Memory] OpenViking last_message_id read failed: %v", err)
		return nil, nil
	}

	type ovTextMsg struct{ id, role, text string }
	texts := make([]ovTextMsg, 0, len(messages))
	for i, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		t, ok := uiText(m.Parts)
		if !ok {
			continue
		}
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		id, _ := m.ID.(string)
		if id == "" {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s|%s", sessionID, i, m.Role, t)))
			id = hex.EncodeToString(sum[:])
		}
		texts = append(texts, ovTextMsg{id: id, role: m.Role, text: t})
	}

	var selected []ovAppendItem
	if len(texts) > 0 {
		endIdx := -1
		for i := len(texts) - 1; i >= 0; i-- {
			if texts[i].id == in.MessageID {
				endIdx = i
				break
			}
		}
		if endIdx < 0 {
			endIdx = len(texts) - 1
		}
		var window []ovTextMsg
		if lastMessageID != "" {
			lastIdx := -1
			for i, t := range texts {
				if t.id == lastMessageID {
					lastIdx = i
					break
				}
			}
			if lastIdx >= 0 {
				if endIdx > lastIdx {
					window = texts[lastIdx+1 : endIdx+1]
				}
			} else {
				start := max(0, endIdx-ovMaxTurnItems+1)
				window = texts[start : endIdx+1]
			}
		} else {
			uIdx := -1
			for j := endIdx; j >= 0; j-- {
				if texts[j].role == "user" {
					uIdx = j
					break
				}
			}
			if uIdx >= 0 && uIdx < endIdx {
				window = []ovTextMsg{texts[uIdx], texts[endIdx]}
			} else if endIdx >= 0 {
				window = []ovTextMsg{texts[endIdx]}
			}
		}
		if len(window) > ovMaxTurnItems {
			window = window[len(window)-ovMaxTurnItems:]
		}
		selected = make([]ovAppendItem, 0, len(window))
		for _, w := range window {
			selected = append(selected, ovAppendItem{ID: w.id, Role: w.role, Content: w.text})
		}
	}

	if err := s.appendOpenVikingItemsLocked(ctx, b, db, sessionID, selected); err != nil {
		log.Printf("[Memory] OpenViking session append failed: %v", err)
		s.extractFailed(ovHealthChosen, ovHealthModel, "", err)
		return nil, nil
	}
	s.extractWorked()
	return ovAfterTurnPatch(), nil
}
