package wecom

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/chanops"
)

// The group ledger (Feishu's groupHistory): the messages WeCom delivered in
// each group lately, so a turn sees what was said before it. The last 50
// lines of a group stay two hours; a turn's context carries the last 30 of
// them, between the header and footer the server already strips from a
// channel's text (threadshttp's channelBlocks).
const (
	groupHistoryMax    = 50
	groupHistoryTTL    = 2 * time.Hour
	historyContextLast = 30

	historyHeader = "⚠️ RECENT GROUP CHAT HISTORY (what this group said before the current message, oldest first; lines from Alma are your own earlier replies):"
	historyFooter = "---END HISTORY---"
)

// historyLine is one message a group sent: who said it (Alma for the bot's
// own answer) and what.
type historyLine struct {
	messageID string
	userID    string
	text      string
	at        time.Time
}

type groupLedger struct {
	now func() time.Time

	mu   sync.Mutex
	rows map[string][]historyLine
}

func newGroupLedger(now func() time.Time) *groupLedger {
	return &groupLedger{now: now, rows: map[string][]historyLine{}}
}

// add keeps the line, then the group's history to its last two hours and
// at most groupHistoryMax lines.
func (g *groupLedger) add(chatID string, l historyLine) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	h := append(g.fresh(chatID, now), l)
	if len(h) > groupHistoryMax {
		h = h[len(h)-groupHistoryMax:]
	}
	g.rows[chatID] = h
}

// context is the history block of a turn's context: the group's last
// historyContextLast lines before the current one ("" for none).
func (g *groupLedger) context(chatID, currentMessageID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.rows[chatID] = g.fresh(chatID, now)
	var lines []string
	for _, l := range g.rows[chatID] {
		if l.messageID == currentMessageID || strings.TrimSpace(l.text) == "" {
			continue
		}
		lines = append(lines, "["+localHM(l.at)+"] ["+l.userID+"]: "+cutHistory(l.text))
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > historyContextLast {
		lines = lines[len(lines)-historyContextLast:]
	}
	return "\n\n" + historyHeader + "\n" + strings.Join(lines, "\n") + "\n" + historyFooter
}

// fresh is the group's lines still within the TTL (mu held).
func (g *groupLedger) fresh(chatID string, now time.Time) []historyLine {
	var kept []historyLine
	for _, l := range g.rows[chatID] {
		if now.Sub(l.at) < groupHistoryTTL {
			kept = append(kept, l)
		}
	}
	return kept
}

func cutHistory(text string) string {
	if cut, ok := chanops.Cut16(text, 300); ok {
		return cut
	}
	return chanops.Cut16Lossy(text, 300)
}

// localHM is the line's time as HH:MM, local.
func localHM(t time.Time) string {
	t = t.Local()
	return fmt.Sprintf("%02d:%02d", t.Hour(), t.Minute())
}
