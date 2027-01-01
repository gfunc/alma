package wecom

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/chanops"
)

// The group ledger (Feishu's groupHistory). The header and footer are the
// ones the server already strips from a channel's text (threadshttp's
// channelBlocks).
const (
	groupHistoryMax    = 50
	groupHistoryTTL    = 2 * time.Hour
	historyContextLast = 30

	historyHeader = "⚠️ RECENT GROUP CHAT HISTORY (what this group said before the current message, oldest first; lines from Alma are your own earlier replies):"
	historyFooter = "---END HISTORY---"
)

// historyLine is one message a group sent ("Alma" for the bot's own answer).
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

func (g *groupLedger) context(chatID, currentMessageID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	fresh := g.fresh(chatID, now)
	if len(fresh) == 0 {
		delete(g.rows, chatID)
	} else {
		g.rows[chatID] = fresh
	}
	var lines []string
	for _, l := range fresh {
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

// fresh: the group's lines still within the TTL (mu held).
func (g *groupLedger) fresh(chatID string, now time.Time) []historyLine {
	var kept []historyLine
	for _, l := range g.rows[chatID] {
		if now.Sub(l.at) < groupHistoryTTL {
			kept = append(kept, l)
		}
	}
	return kept
}

// cutHistory collapses a message's whitespace first: a line break in it
// must not open a history line of its own (a forged "[Alma]: ...").
func cutHistory(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if cut, ok := chanops.Cut16(text, 300); ok {
		return cut
	}
	return chanops.Cut16Lossy(text, 300)
}

func localHM(t time.Time) string {
	t = t.Local()
	return fmt.Sprintf("%02d:%02d", t.Hour(), t.Minute())
}
