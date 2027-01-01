package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/api"
)

func TestU4R2MyGoSourceSwitchSaveRefreshAndEditorPrecondition(t *testing.T) {
	t.Run("source switch refresh waits for save ack", func(t *testing.T) {
		fxWithLang(t, "en")
		gate := make(chan struct{})
		putStarted := make(chan struct{}, 4)

		var mu sync.Mutex
		committedSource := "builtin"
		events := []string{}
		listGets, statsGets := 0, 0

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
				mu.Lock()
				events = append(events, "put-start")
				mu.Unlock()
				putStarted <- struct{}{}
				select {
				case <-gate:
				case <-time.After(5 * time.Second):
				}
				var m map[string]any
				_ = json.Unmarshal(body, &m)
				mu.Lock()
				if mem, ok := m["memory"].(map[string]any); ok {
					if src, ok := mem["source"].(string); ok {
						committedSource = src
					}
				}
				events = append(events, "put-ack")
				mu.Unlock()
				io.WriteString(w, `{}`)
				return
			case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
				mu.Lock()
				src := committedSource
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"memory": map[string]any{"source": src}})
				return
			case r.URL.Path == "/api/memories" && r.Method == http.MethodGet:
				mu.Lock()
				listGets++
				src := committedSource
				events = append(events, "list-get:"+src)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"id": "m-" + src, "content": "ITEM_FROM_" + strings.ToUpper(src), "metadata": map[string]any{"source": "manual"}, "createdAt": "2026-12-27T00:00:00Z", "updatedAt": "2026-12-27T00:00:00Z"},
					},
					"total": 1,
				})
				return
			case r.URL.Path == "/api/memories/stats" && r.Method == http.MethodGet:
				mu.Lock()
				statsGets++
				src := committedSource
				events = append(events, "stats-get:"+src)
				mu.Unlock()
				io.WriteString(w, `{"total":1,"bySource":{"manual":1},"byThread":{},"activity":0}`)
				return
			}
			io.WriteString(w, `{}`)
		}))
		t.Cleanup(srv.Close)

		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALMA_DATA_DIR", home+"/data")
		t.Setenv("ALMA_NATIVE_PREFS", t.TempDir()+"/prefs.json")
		t.Setenv("XDG_CONFIG_HOME", home+"/.config")
		t.Setenv("XDG_DATA_HOME", home+"/.local/share")

		a, _ := liveApp()
		t.Cleanup(a.Close)
		a.client = api.NewClient(srv.URL)
		var postMu sync.Mutex
		var posted []func()
		a.post = func(fn func()) { postMu.Lock(); posted = append(posted, fn); postMu.Unlock() }

		pump := func(d time.Duration) {
			deadline := time.Now().Add(d)
			for time.Now().Before(deadline) {
				postMu.Lock()
				fs := posted
				posted = nil
				postMu.Unlock()
				for _, fn := range fs {
					fn()
				}
				time.Sleep(3 * time.Millisecond)
			}
			postMu.Lock()
			fs := posted
			posted = nil
			postMu.Unlock()
			for _, fn := range fs {
				fn()
			}
		}

		a.sw.begin(map[string]any{"memory": map[string]any{"source": "builtin"}})
		st := &memState{}

		mu.Lock()
		baseList, baseStats := listGets, statsGets
		mu.Unlock()

		a.applyMemSource(st, "openviking")
		a.saveSettings()

		select {
		case <-putStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("settings PUT never started after applyMemSource")
		}
		pump(250 * time.Millisecond)

		mu.Lock()
		gotList, gotStats := listGets-baseList, statsGets-baseStats
		mu.Unlock()
		if gotList != 0 || gotStats != 0 {
			t.Errorf("source switch refreshed list/stats before settings PUT ack: newList=%d newStats=%d", gotList, gotStats)
		}

		close(gate)
		refreshed := false
		for i := 0; i < 100; i++ {
			pump(20 * time.Millisecond)
			mu.Lock()
			done := listGets > baseList && statsGets > baseStats && st.stats != nil && len(st.memories) > 0
			mu.Unlock()
			if done {
				refreshed = true
				break
			}
		}
		if !refreshed {
			mu.Lock()
			t.Fatalf("after save ack list/stats did not refresh: list=%d/%d stats=%d/%d st.stats=%v len=%d", listGets, baseList, statsGets, baseStats, st.stats != nil, len(st.memories))
		}
		mu.Lock()
		defer mu.Unlock()
		if len(st.memories) == 0 || st.memories[0].Content != "ITEM_FROM_OPENVIKING" {
			t.Errorf("view state after refresh shows wrong source items: %+v", st.memories)
		}
		ackIdx := -1
		firstGetAfterSwitch := -1
		for i, ev := range events {
			if ev == "put-ack" && ackIdx == -1 {
				ackIdx = i
			}
			if (strings.HasPrefix(ev, "list-get:") || strings.HasPrefix(ev, "stats-get:")) && ackIdx != -1 && firstGetAfterSwitch == -1 {
				firstGetAfterSwitch = i
			}
		}
		if ackIdx < 0 || firstGetAfterSwitch <= ackIdx {
			t.Errorf("refresh GETs did not all occur after settings PUT ack: events=%v", events)
		}
	})

	t.Run("editor source-changed 409 keeps modal and draft open", func(t *testing.T) {
		fake := &u4fxMyGoFake{source: "builtin", userContent: "BUILTIN USER", userVersion: 9}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/memories/ov-user" && r.Method == http.MethodPut {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(409)
				io.WriteString(w, `{"error":"Memory source changed, reload before saving"}`)
				return
			}
			fake.handler(t)(w, r)
		})
		a, frames, _, _ := newU4fxMyGoApp(t, "openviking", h)
		tt := ui.NewTester(a.SettingsView, 900, 680)
		st := d6OVEditorState(a)
		st.dlg.open = true
		st.fileName = "USER.md"
		st.loaded = true
		st.loadFailed = false
		st.draft = "EDITOR_DRAFT_KEEP_ON_SOURCE_409"
		st.version = 5

		a.d6SaveOVPersonaModal()
		for i := 0; i < 50; i++ {
			frames(tt, 2)
			if !st.saving && st.errMsg != "" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if st.saving || st.errMsg == "" {
			t.Fatalf("editor PUT 409 did not settle with error message: saving=%v err=%q", st.saving, st.errMsg)
		}
		if !st.dlg.open || !st.loaded || st.draft != "EDITOR_DRAFT_KEEP_ON_SOURCE_409" {
			t.Errorf("editor 409 must keep modal open, loaded and draft intact: open=%v loaded=%v draft=%q err=%q", st.dlg.open, st.loaded, st.draft, st.errMsg)
		}
	})
}
