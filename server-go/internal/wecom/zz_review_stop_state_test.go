package wecom

import (
	"testing"
	"time"
)

// The stop mark outlives the stopped turn's late frames (no one of them
// spends it), a new turn on the thread clears it, and on its own it
// expires.
func TestReviewStopMarkIsKeptUntilANewTurnOrItsTTL(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	b := &turnBook{}
	b.markStopped("wr", now)
	for i := 0; i < 3; i++ {
		if !b.stoppedRecently("wr", now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("read %d: the stop mark was gone, want it kept for the turn's later frames", i)
		}
	}
	b.put(&turn{threadID: "wr", started: now}, now.Add(5*time.Second))
	if b.stoppedRecently("wr", now.Add(5*time.Second)) {
		t.Fatal("a new turn on the thread left its stop mark in place, want it cleared")
	}
	b.markStopped("wr", now.Add(10*time.Second))
	if !b.stoppedRecently("wr", now.Add(10*time.Second+stopTTL-time.Second)) {
		t.Fatal("the stop mark expired before stopTTL")
	}
	if b.stoppedRecently("wr", now.Add(10*time.Second+stopTTL+time.Second)) {
		t.Fatal("the stop mark outlived stopTTL")
	}
	if b.stoppedRecently("other", now) {
		t.Fatal("a thread that was never stopped reads as stopped")
	}
}

// stopped reports whether this call ended the turn: a turn that ended
// already, or one the book never tracked, is not ended again, and an
// ended turn stays tracked for its follow-up.
func TestReviewStoppedReportsWhetherItEndedTheTurn(t *testing.T) {
	l := &link{turns: &turnBook{}}
	if l.stopped("wr-unknown") {
		t.Fatal("stopped() on an untracked thread reported true")
	}
	done := &turn{threadID: "wr-done", mainDone: true}
	l.turns.put(done, time.Now())
	if l.stopped("wr-done") || l.turns.get("wr-done") != done {
		t.Fatalf("stopped() on an ended turn reported true or took it (still tracked: %v)", l.turns.get("wr-done") == done)
	}
	live := &turn{threadID: "wr-live"}
	l.turns.put(live, time.Now())
	if !l.stopped("wr-live") || l.turns.get("wr-live") != nil {
		t.Fatal("stopped() on a live turn did not report true and take it")
	}
}
