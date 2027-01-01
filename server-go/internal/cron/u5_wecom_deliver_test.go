package cron

import (
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

func TestU5CronDeliverAndFailureNoticeEmitWecomOps(t *testing.T) {
	h := newHarness(t)
	job := h.mustAdd(`{"name":"morning-wecom","scheduleType":"cron","schedule":"48 8 * * *","executionMode":"isolated","payload":{"agentTurn":"brief","deliverTo":"A205820","deliveryPlatform":"wecom"}}`)

	h.do(func(tk *task) {
		if err := h.s.deliver(tk, "wecom", "A205820", "daily briefing body"); err != nil {
			t.Errorf("s.deliver wecom err = %v", err)
		}
	})
	ops := h.opsOf("deliver")
	if len(ops) != 1 || ops[0].Val("platform") != "wecom" || ops[0].Val("target") != "A205820" || ops[0].Val("text") != "daily briefing body" {
		t.Fatalf("deliver ops = %s, want one deliver op platform=wecom target=A205820", jsonx.MarshalString(ops))
	}

	deliverCh := make(chan struct{}, 4)
	h.handle("deliver", func(b *jsonx.Object) (any, error) {
		deliverCh <- struct{}{}
		return jsonx.NewObject(), nil
	})
	h.do(func(tk *task) {
		h.s.failRun(tk, job.Val("id"), "LLM gateway timeout", "run-u5-wc-fail-1", "")
	})
	select {
	case <-deliverCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected failure notice deliver op within bounded channel wait")
	}
	ops = h.opsOf("deliver")
	if len(ops) != 2 {
		t.Fatalf("expected failure notice deliver op (2 total deliver ops), got %d", len(ops))
	}
	last := ops[1]
	if last.Val("platform") != "wecom" || last.Val("target") != "A205820" {
		t.Errorf("failure notice deliver target = %v / %v, want wecom / A205820", last.Val("platform"), last.Val("target"))
	}
	txt, _ := last.Val("text").(string)
	if !u5StrContainsAll(txt, "failed", "LLM gateway timeout") {
		t.Errorf("failure notice text = %q, want brief reason", txt)
	}
}

func u5StrContainsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
