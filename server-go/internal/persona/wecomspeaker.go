package persona

import (
	"context"
	"database/sql"
	"strings"
)

const wecomExtExpr = `COALESCE(json_extract(metadata,'$.externalUserId'), json_extract(message,'$.metadata.externalUserId'), '')`

func wecomExtFromRow(ctx context.Context, db *sql.DB, threadID, where string, args ...any) (string, bool, error) {
	q := `SELECT ` + wecomExtExpr + ` FROM chat_messages WHERE thread_id = ? AND ` + where + ` LIMIT 1`
	allArgs := append([]any{threadID}, args...)
	var ext string
	if err := db.QueryRowContext(ctx, q, allArgs...).Scan(&ext); err != nil {
		if err == sql.ErrNoRows {
			return "", false, nil
		}
		return "", false, err
	}
	ext = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ext), "wecom:"))
	return ext, ext != "", nil
}

func TurnUserRowMetadataExt(ctx context.Context, db *sql.DB, threadID, anchorMsgID string) (string, bool, error) {
	if db == nil {
		return "", false, nil
	}
	var rowid int64
	var parentID, role string
	anchorFound := false
	if strings.TrimSpace(anchorMsgID) != "" {
		err := db.QueryRowContext(ctx, `SELECT rowid, COALESCE(parent_id,''), COALESCE(json_extract(message,'$.role'),'') FROM chat_messages WHERE thread_id = ? AND (id = ? OR json_extract(message, '$.id') = ?) ORDER BY rowid DESC LIMIT 1`, threadID, anchorMsgID, anchorMsgID).Scan(&rowid, &parentID, &role)
		if err != nil {
			if err != sql.ErrNoRows {
				return "", false, err
			}
		} else {
			anchorFound = true
		}
	}
	if anchorFound {
		if role == "user" {
			return wecomExtFromRow(ctx, db, threadID, `rowid = ?`, rowid)
		}
		if parentID != "" {
			ext, ok, err := wecomExtFromRow(ctx, db, threadID, `json_extract(message,'$.role') = 'user' AND (id = ? OR json_extract(message,'$.id') = ?)`, parentID, parentID)
			if err != nil {
				return "", false, err
			}
			if ok {
				return ext, true, nil
			}
		}
		ext, ok, err := wecomExtFromRow(ctx, db, threadID, `rowid < ? AND json_extract(message,'$.role') = 'user' ORDER BY rowid DESC`, rowid)
		if err != nil {
			return "", false, err
		}
		if ok {
			return ext, true, nil
		}
		return "", false, nil
	}
	return wecomExtFromRow(ctx, db, threadID, `json_extract(message,'$.role') = 'user' ORDER BY rowid DESC`)
}
