package persona

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type wecomSpeakerRow struct {
	rowid    int64
	id       string
	parentID string
	msgRaw   string
	metaRaw  string
}

func queryWecomSpeakerRows(ctx context.Context, db *sql.DB, threadID, tail string, args ...any) ([]wecomSpeakerRow, error) {
	q := `SELECT rowid, id, COALESCE(parent_id, ''), COALESCE(message, ''), COALESCE(metadata, '') FROM chat_messages WHERE thread_id = ? AND ` + tail
	allArgs := append([]any{threadID}, args...)
	rows, err := db.QueryContext(ctx, q, allArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wecomSpeakerRow
	for rows.Next() {
		var r wecomSpeakerRow
		if serr := rows.Scan(&r.rowid, &r.id, &r.parentID, &r.msgRaw, &r.metaRaw); serr != nil {
			return nil, serr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func parseWecomMsgShape(raw string) (id, role, innerExt string, err error) {
	var m struct {
		ID       string         `json:"id"`
		Role     string         `json:"role"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return "", "", "", err
	}
	innerExt, _ = m.Metadata["externalUserId"].(string)
	return m.ID, m.Role, innerExt, nil
}

func cleanWecomExt(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimPrefix(s, "wecom:"))
	return s
}

// extFromWecomSpeakerRow parses metadata and inner message in Go. SQLite
// json_extract is avoided because SQLite's 1000-level JSON depth cap rejects
// metadata that standard JSON parsers read fine.
func extFromWecomSpeakerRow(r wecomSpeakerRow) (string, error) {
	_, _, innerExt, err := parseWecomMsgShape(r.msgRaw)
	if err != nil {
		return "", err
	}
	metaExt := ""
	trimmed := strings.TrimSpace(r.metaRaw)
	if trimmed != "" && trimmed != "null" {
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
			return "", err
		}
		if m != nil {
			metaExt, _ = m["externalUserId"].(string)
		}
	}
	if ext := cleanWecomExt(metaExt); ext != "" {
		return ext, nil
	}
	return cleanWecomExt(innerExt), nil
}

func findWecomAnchorRow(ctx context.Context, db *sql.DB, threadID, anchor string) (*wecomSpeakerRow, error) {
	if rows, err := queryWecomSpeakerRows(ctx, db, threadID, `id = ? LIMIT 1`, anchor); err != nil {
		return nil, err
	} else if len(rows) > 0 {
		return &rows[0], nil
	}
	rows, err := queryWecomSpeakerRows(ctx, db, threadID, `1 = 1 ORDER BY rowid DESC LIMIT 300`)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		innerID, _, _, perr := parseWecomMsgShape(rows[i].msgRaw)
		if perr == nil && (rows[i].id == anchor || innerID == anchor) {
			return &rows[i], nil
		}
	}
	return nil, nil
}

func firstWecomUserRow(rows []wecomSpeakerRow) *wecomSpeakerRow {
	for i := range rows {
		_, role, _, perr := parseWecomMsgShape(rows[i].msgRaw)
		if perr == nil && role == "user" {
			return &rows[i]
		}
	}
	return nil
}

// TurnUserRowMetadataExt resolves this turn's speaker externalUserId from
// row metadata or inner message metadata (no SQLite JSON1 functions).
// found=false with err=nil means the selected row exists but has no
// externalUserId ("absent"); a non-nil err covers DB/JSON errors and a
// missing explicitly named anchor row so callers never blame another speaker.
func TurnUserRowMetadataExt(ctx context.Context, db *sql.DB, threadID, anchorMsgID string) (string, bool, error) {
	if db == nil {
		return "", false, errors.New("wecom speaker lookup: nil database")
	}
	anchorMsgID = strings.TrimSpace(anchorMsgID)
	if anchorMsgID != "" {
		anchor, err := findWecomAnchorRow(ctx, db, threadID, anchorMsgID)
		if err != nil {
			return "", false, err
		}
		if anchor == nil {
			return "", false, errors.New("wecom speaker anchor row not found")
		}
		_, role, _, perr := parseWecomMsgShape(anchor.msgRaw)
		if perr != nil {
			return "", false, perr
		}
		if role == "user" {
			ext, eerr := extFromWecomSpeakerRow(*anchor)
			if eerr != nil {
				return "", false, eerr
			}
			return ext, ext != "", nil
		}
		if anchor.parentID != "" {
			prows, qerr := queryWecomSpeakerRows(ctx, db, threadID, `id = ? LIMIT 1`, anchor.parentID)
			if qerr != nil {
				return "", false, qerr
			}
			if len(prows) == 0 {
				rows, werr := queryWecomSpeakerRows(ctx, db, threadID, `1 = 1 ORDER BY rowid DESC LIMIT 300`)
				if werr != nil {
					return "", false, werr
				}
				for i := range rows {
					iid, _, _, ierr := parseWecomMsgShape(rows[i].msgRaw)
					if ierr == nil && iid == anchor.parentID {
						prows = []wecomSpeakerRow{rows[i]}
						break
					}
				}
			}
			if len(prows) > 0 {
				_, prole, _, _ := parseWecomMsgShape(prows[0].msgRaw)
				if prole == "user" {
					ext, eerr := extFromWecomSpeakerRow(prows[0])
					if eerr != nil {
						return "", false, eerr
					}
					if ext != "" {
						return ext, true, nil
					}
				}
			}
		}
		prows, qerr := queryWecomSpeakerRows(ctx, db, threadID, `rowid < ? ORDER BY rowid DESC LIMIT 200`, anchor.rowid)
		if qerr != nil {
			return "", false, qerr
		}
		ur := firstWecomUserRow(prows)
		if ur == nil {
			return "", false, nil
		}
		ext, eerr := extFromWecomSpeakerRow(*ur)
		if eerr != nil {
			return "", false, eerr
		}
		return ext, ext != "", nil
	}

	rows, err := queryWecomSpeakerRows(ctx, db, threadID, `1 = 1 ORDER BY rowid DESC LIMIT 200`)
	if err != nil {
		return "", false, err
	}
	ur := firstWecomUserRow(rows)
	if ur == nil {
		return "", false, nil
	}
	ext, eerr := extFromWecomSpeakerRow(*ur)
	if eerr != nil {
		return "", false, eerr
	}
	return ext, ext != "", nil
}
