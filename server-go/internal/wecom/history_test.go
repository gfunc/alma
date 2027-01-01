package wecom

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The ledger gives a turn the last 30 lines before its message, in the
// order they came, and forgets a group's lines after two hours.
func TestGroupLedgerKeepsThirtyLinesForTwoHours(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	g := newGroupLedger(func() time.Time { return now })
	for i := 1; i <= 60; i++ {
		g.add("wr", historyLine{messageID: fmt.Sprintf("m%d", i), userID: "u", text: fmt.Sprintf("line %d", i), at: now})
	}
	ctx := g.context("wr", "m60")
	if n := strings.Count(ctx, "] [u]: line "); n != historyContextLast {
		t.Fatalf("%d lines in the context, want the last %d before the current one:\n%s", n, historyContextLast, ctx)
	}
	if !strings.Contains(ctx, "] [u]: line 30\n") || strings.Contains(ctx, "] [u]: line 29\n") || strings.Contains(ctx, "] [u]: line 60\n") {
		t.Fatalf("the context is not the 30 lines before the current one:\n%s", ctx)
	}
	now = now.Add(groupHistoryTTL + time.Minute)
	g.add("wr", historyLine{messageID: "late", userID: "u", text: "later", at: now})
	if ctx := g.context("wr", "none"); strings.Contains(ctx, "line ") || !strings.Contains(ctx, "later") {
		t.Fatalf("two hours later the ledger should hold the new line only:\n%s", ctx)
	}
	if ctx := g.context("other", "none"); ctx != "" {
		t.Fatalf("a group with no history has a block: %q", ctx)
	}
}

// Adds and reads from many goroutines at once lose no line and race.
func TestGroupLedgerConcurrentAddsAndReads(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	g := newGroupLedger(func() time.Time { return now })
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				g.add(fmt.Sprintf("wr%d", w), historyLine{userID: "u", text: "x", at: now})
				_ = g.context(fmt.Sprintf("wr%d", w), "none")
			}
		}(w)
	}
	wg.Wait()
	if n := strings.Count(g.context("wr3", "none"), "] [u]: x"); n != historyContextLast {
		t.Fatalf("%d lines in a group's context after 200 concurrent adds, want %d", n, historyContextLast)
	}
}
