package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestU5FixMyGoWecomCommaStringAllowlistRoundTrip(t *testing.T) {
	f := &u5WecomFakeState{state: "stopped"}
	a, _ := newUnloadedSettingsApp(t, "channels", f.handler)
	a.sw.set("wecom", map[string]any{
		"enabled": true, "botId": "b", "secret": "s", "allowlistOnly": true, "mentionOnly": true,
		"allowedUserIds": "A205820, u999", "allowedChatIds": "wr1，wr2\nwr3",
	})

	chUpdate(&a.sw, "wecom", "mentionOnly", false)
	m, ok := a.sw.get("wecom").(map[string]any)
	if !ok {
		t.Fatalf("wecom settings not map: %T", a.sw.get("wecom"))
	}
	ids, ok := m["allowedUserIds"].([]any)
	if !ok || len(ids) != 2 || ids[0] != "A205820" || ids[1] != "u999" {
		t.Fatalf("after toggling mentionOnly allowedUserIds = %#v, want [\"A205820\" \"u999\"]", m["allowedUserIds"])
	}
	chatIDs, ok := m["allowedChatIds"].([]any)
	if !ok || len(chatIDs) != 3 {
		t.Fatalf("allowedChatIds = %#v, want 3 normalized string entries", m["allowedChatIds"])
	}

	a.sw.set("wecom", map[string]any{"allowedUserIds": `["x1","x2"]`, "allowedChatIds": []string{"c1"}})
	chUpdate(&a.sw, "wecom", "mentionOnly", true)
	m2 := a.sw.get("wecom").(map[string]any)
	b, _ := json.Marshal(m2["allowedUserIds"])
	if string(b) != `["x1","x2"]` {
		t.Fatalf("JSON array string allowedUserIds = %s, want [\"x1\",\"x2\"]", b)
	}
}

func TestU5FixMyGoWecomReconnectErrorSurfaced(t *testing.T) {
	var mu sync.Mutex
	failReconnect := true
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fail := failReconnect
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"wecom":{"enabled":true,"botId":"b","secret":"s","allowlistOnly":true,"allowedUserIds":[],"allowedChatIds":[],"ownerId":"","mentionOnly":true}}`)
		case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/api/wecom/status" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"state":"stopped","lastError":"","connectedAt":null}`)
		case r.URL.Path == "/api/wecom/reconnect" && r.Method == http.MethodPost:
			if fail {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":"WeCom gateway refused"}`)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	})

	a, ch := newUnloadedSettingsApp(t, "channels", handler)
	tt := ui.NewTester(a.SettingsView, 1100, 3600)
	u5OpenWecomTab(t, a, tt, ch)

	clickLastLabelRect(tt, "Reconnect")
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		return strings.Contains(strings.Join(tt.Texts(), "\n"), "WeCom gateway refused")
	})
	if !strings.Contains(strings.Join(tt.Texts(), "\n"), "WeCom gateway refused") {
		t.Fatalf("Reconnect 502 error text not rendered in UI; texts=%v", tt.Texts())
	}
	st := pageState[chState](&a.sw, "channels")
	if st.wc.reconnecting {
		t.Error("reconnecting flag still true after failed reconnect settled")
	}

	mu.Lock()
	failReconnect = false
	mu.Unlock()
	clickLastLabelRect(tt, "Reconnect")
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool {
		st := pageState[chState](&a.sw, "channels")
		return !st.wc.reconnecting
	})
	pumpSettingsFrames(t, tt, ch, 3*time.Second, func() bool {
		return !strings.Contains(strings.Join(tt.Texts(), "\n"), "WeCom gateway refused")
	})
	if strings.Contains(strings.Join(tt.Texts(), "\n"), "WeCom gateway refused") {
		t.Errorf("stale reconnect error still rendered after successful reconnect: %v", tt.Texts())
	}
}
