package cronops

import (
	"context"
	"errors"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/providers"
)

func TestU5CronopsDeliveryPlatformAcceptsWecom(t *testing.T) {
	p := jsonx.NewObject()
	p.Set("deliveryPlatform", "wecom")
	v, ok := deliveryPlatform(p)
	if !ok || v != "wecom" {
		t.Fatalf("cronops deliveryPlatform(wecom) = %q, %v; want wecom, true", v, ok)
	}
}

func TestU5DeliverWecomDoesNotFallIntoTelegramBranch(t *testing.T) {
	st := jsonx.NewObject()
	tg := jsonx.NewObject()
	tg.Set("botToken", "dummy-test-token")
	st.Set("telegram", tg)
	telegramCalls := 0
	o := &Ops{
		Settings: func(context.Context) (*jsonx.Object, error) { return st, nil },
		Telegram: func(context.Context, string, string, []providers.Header, []byte) (*providers.FetchResult, error) {
			telegramCalls++
			return nil, errors.New("telegram must not be called for wecom delivery")
		},
	}
	b := jsonx.NewObject()
	b.Set("platform", "wecom")
	b.Set("target", "A205820")
	b.Set("text", "morning briefing text")
	_, _, _ = o.Handle("deliver", b)
	if telegramCalls != 0 {
		t.Errorf("wecom delivery called Telegram transport %d times, want 0 (wecom must dispatch to its own CronSend branch)", telegramCalls)
	}
}

func TestU5DeliverWecomQuietOutputHandledWithoutSendOrDefer(t *testing.T) {
	o := &Ops{}
	for _, quiet := range []string{"(no output)", "  (no output)\n"} {
		b := jsonx.NewObject()
		b.Set("platform", "wecom")
		b.Set("target", "A205820")
		b.Set("text", quiet)
		out, handled, err := o.Handle("deliver", b)
		if !handled || err != nil {
			t.Errorf("quiet wecom delivery %q: handled=%v err=%v, want handled=true err=nil with zero messages sent (out=%v)", quiet, handled, err, out)
		}
	}
}
