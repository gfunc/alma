package cron

import (
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

func u5fixCountSentType(h *harness, typ string) int {
	n := 0
	for _, m := range h.sent() {
		if m.Val("type") == typ {
			n++
		}
	}
	return n
}

func TestU5FixCronPreDispatchNonReentry(t *testing.T) {
	h := newHarness(t)
	job := h.mustAdd(`{"name":"u5fix-nonreentry","enabled":true,"scheduleType":"cron","schedule":"0 9 * * *","executionMode":"isolated","payload":{"agentTurn":"brief","deliverTo":"u1","deliveryPlatform":"wecom"}}`)
	jk := mapKey(job.Val("id"))

	h.ws.mu.Lock()
	h.ws.open = false
	h.ws.kick = make(chan struct{}, 8)
	h.ws.mu.Unlock()

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		h.do(func(tk *task) { h.s.executeJob(tk, job) })
	}()

	select {
	case <-h.ws.kick:
	case <-time.After(3 * time.Second):
		t.Fatal("first run never reached wsConnect kick barrier")
	}

	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		h.do(func(tk *task) { h.s.executeJob(tk, job) })
	}()

	bDoneBeforeOpen := false
	deadlineB := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadlineB) {
		select {
		case <-doneB:
			bDoneBeforeOpen = true
		default:
		}
		if bDoneBeforeOpen {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.ws.mu.Lock()
	h.ws.open = true
	h.ws.mu.Unlock()

	for i, d := range []chan struct{}{doneA, doneB} {
		if d == nil {
			continue
		}
		select {
		case <-d:
		case <-time.After(5 * time.Second):
			t.Fatalf("run %d did not settle within bounded wait", i)
		}
	}

	threadsCreated := h.threads.Load()
	gens := u5fixCountSentType(h, "generate_response")
	if threadsCreated != 1 || gens != 1 {
		t.Errorf("two concurrent triggers while socket held created %d threads and %d generations, want 1 and 1", threadsCreated, gens)
	}
	if !bDoneBeforeOpen {
		t.Errorf("second trigger did not return already-running skip before socket opened (pre-dispatch gap not reserved)")
	}

	h.do(func(tk *task) {
		delete(h.s.active, jk)
		delete(h.s.consumed, jk)
	})
	beforeSeq := h.threads.Load()
	h.do(func(tk *task) { h.s.executeJob(tk, job) })
	if got := h.threads.Load(); got != beforeSeq+1 {
		t.Errorf("sequential run after previous run settled threads delta=%d, want 1 (positive control)", got-beforeSeq)
	}
}

func TestU5FixCronManualStopCancelsWithoutFailurePush(t *testing.T) {
	h := newHarness(t)
	job := h.mustAdd(`{"name":"u5fix-stop","enabled":true,"scheduleType":"cron","schedule":"0 9 * * *","executionMode":"isolated","payload":{"agentTurn":"brief","deliverTo":"A205820","deliveryPlatform":"wecom"}}`)
	jk := mapKey(job.Val("id"))

	var runID, attemptID, threadID string
	h.do(func(tk *task) {
		if err := h.s.executeIsolated(tk, job, 0); err != nil {
			t.Fatalf("executeIsolated: %v", err)
		}
		info := h.s.active[jk]
		if info == nil {
			t.Fatal("active generation missing after isolated start")
		}
		runID, attemptID, threadID = info.runID, info.attemptID, info.threadID
	})
	_ = runID
	_ = attemptID

	h.do(func(tk *task) {
		h.s.handleWsMessage(tk, mkObj("type", "generation_stopped", "data", mkObj("threadId", threadID)))
	})

	deadline := time.Now().Add(2 * time.Second)
	cleared := false
	for time.Now().Before(deadline) {
		h.do(func(tk *task) { cleared = h.s.active[jk] == nil })
		if cleared {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cleared {
		t.Errorf("generation_stopped did not clear active cron entry")
	}

	h.advance(20 * 60 * 1000)
	h.do(func(tk *task) { h.s.cleanupStuckGenerations(tk, h.s.nowMS()) })

	noticeDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(noticeDeadline) {
		if len(h.opsOf("deliver")) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ops := h.opsOf("deliver"); len(ops) != 0 {
		t.Errorf("manually stopped cron run sent %d delivery/failure messages, want 0: %s", len(ops), jsonx.MarshalString(ops))
	}

	canStartNew := true
	h.do(func(tk *task) { canStartNew = h.s.active[jk] == nil })
	if !canStartNew {
		t.Errorf("job stuck active after manual stop")
	}
}
