package cronops

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

func TestU5DeliverWecomCronSendCallbackAndQuietSkip(t *testing.T) {
	var mu sync.Mutex
	var got [][2]string
	o := &Ops{
		Wecom: func(_ context.Context, chatID, text string) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, [2]string{chatID, text})
			return nil
		},
	}
	deliver := func(target any, text string) (*jsonx.Object, bool, error) {
		b := jsonx.NewObject()
		b.Set("platform", "wecom")
		b.Set("target", target)
		b.Set("text", text)
		return o.Handle("deliver", b)
	}

	if _, handled, err := deliver("A205820", "**Morning** briefing"); !handled || err != nil {
		t.Fatalf("non-quiet wecom deliver: handled=%v err=%v", handled, err)
	}
	mu.Lock()
	if len(got) != 1 || got[0][0] != "A205820" || got[0][1] != "**Morning** briefing" {
		t.Errorf("CronSend callback calls = %v, want [[A205820 **Morning** briefing]]", got)
	}
	mu.Unlock()

	// Quiet sentinel sends zero messages even with CronSend configured and via direct Handle.
	for _, q := range []string{"(no output)", "(no output)\n", "（无输出）"} {
		out, handled, err := deliver("A205820", q)
		if !handled || err != nil || out == nil {
			t.Errorf("quiet wecom deliver %q: handled=%v err=%v out=%v", q, handled, err, out)
		}
	}
	mu.Lock()
	if len(got) != 1 {
		t.Errorf("quiet replies triggered %d total sends, want still 1 (zero quiet sends)", len(got))
	}
	mu.Unlock()

	// Invalid non-string target never defers to Telegram/Node and never sends.
	if _, handled, err := deliver(12345.0, "text"); err == nil || !handled {
		t.Errorf("non-string target: handled=%v err=%v, want handled=true err!=nil", handled, err)
	}

	// Nil CronSend returns clear error, never errDefer.
	oNil := &Ops{}
	b := jsonx.NewObject()
	b.Set("platform", "wecom")
	b.Set("target", "A205820")
	b.Set("text", "hi")
	_, handled, err := oNil.Handle("deliver", b)
	if !handled || err == nil || errors.Is(err, errDefer) || !strings.Contains(err.Error(), "WeCom") {
		t.Errorf("nil WeCom callback: handled=%v err=%v, want non-defer WeCom bot not active error", handled, err)
	}

	// Failing CronSend propagates error once without looping (failure push best-effort).
	failCalls := 0
	oFail := &Ops{
		Wecom: func(context.Context, string, string) error {
			failCalls++
			return errors.New("gateway refused")
		},
	}
	fb := jsonx.NewObject()
	fb.Set("platform", "wecom")
	fb.Set("target", "A205820")
	fb.Set("text", "⚠️ Scheduled task \"brief\" failed: timeout")
	_, handled, err = oFail.Handle("deliver", fb)
	if !handled || err == nil || failCalls != 1 {
		t.Errorf("failing CronSend: handled=%v err=%v failCalls=%d, want exactly 1 call and error returned", handled, err, failCalls)
	}
}
