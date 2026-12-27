package cron

import (
	"strings"
	"testing"
)

func TestU5CronGetDeliveryPlatformAcceptsWecom(t *testing.T) {
	p, err := getDeliveryPlatform(mustParse(t, `{"deliveryPlatform":"wecom","deliverTo":"A205820"}`))
	if err != nil || p != "wecom" {
		t.Fatalf("getDeliveryPlatform(wecom) = %q, %v; want wecom, nil (A205820 target must pass cron validation)", p, err)
	}
	errMsg := ""
	_, err = getDeliveryPlatform(mustParse(t, `{"deliveryPlatform":"bogus"}`))
	if err == nil {
		errMsg = "bogus platform accepted"
	} else {
		errMsg = err.Error()
	}
	if !strings.Contains(errMsg, "wecom") {
		t.Errorf("getDeliveryPlatform rejection message should list wecom among allowed platforms, got: %s", errMsg)
	}
}
