package persona

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/routetest"
)

func TestU5Fix2TurnUserRowMetadataExtDeepAndTriState(t *testing.T) {
	db := routetest.DB(t, `CREATE TABLE chat_messages (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, parent_id TEXT, slot_id TEXT, depth INTEGER NOT NULL DEFAULT 0, parent_tool_call_id TEXT, message TEXT NOT NULL, timestamp TEXT NOT NULL, metadata TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	deepJSON := strings.Repeat(`{"n":`, 1300) + `"leaf"` + strings.Repeat(`}`, 1300)
	metaA := `{"externalUserId":"uA","deep":` + deepJSON + `}`
	msgA := `{"id":"uiA","role":"user","parts":[{"type":"text","text":"hi A"}]}`
	msgB := `{"id":"uiB","role":"user","parts":[{"type":"text","text":"hi B"}]}`
	ins := func(id, parent, msg, meta string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO chat_messages (id, thread_id, parent_id, message, timestamp, metadata, created_at, updated_at) VALUES (?, 'tspk2', ?, ?, '2026-12-27T00:00:00Z', ?, 'c', 'u')`, id, parent, msg, meta); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	ins("rowA-store", "", msgA, metaA)
	ins("rowB-store", "rowA-store", msgB, `{"externalUserId":"uB"}`)
	ins("rowLegacy", "rowB-store", `{"id":"uiL","role":"user","parts":[]}`, `{}`)
	ins("rowBadJSON", "rowLegacy", `{"id":"uiBad","role":"user","parts":[]}`, `{"externalUserId": broken`)

	ext, found, err := TurnUserRowMetadataExt(ctx, db, "tspk2", "rowA-store")
	if err != nil || !found || ext != "uA" {
		t.Errorf("deep metadata (>1300 levels) rowA lookup got ext=%q found=%v err=%v, want uA/true/nil (must not use SQLite json_extract on metadata)", ext, found, err)
	}

	extLegacy, foundLegacy, errLegacy := TurnUserRowMetadataExt(ctx, db, "tspk2", "rowLegacy")
	if errLegacy != nil || foundLegacy || extLegacy != "" {
		t.Errorf("legacy row without externalUserId got ext=%q found=%v err=%v, want absent (found=false err=nil)", extLegacy, foundLegacy, errLegacy)
	}

	_, _, errBad := TurnUserRowMetadataExt(ctx, db, "tspk2", "rowBadJSON")
	if errBad == nil {
		t.Errorf("malformed metadata JSON must return error, got nil (never silent mapping fallback)")
	}
}
