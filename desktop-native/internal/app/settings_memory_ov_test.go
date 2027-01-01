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

	"github.com/yetone/alma/desktop-native/internal/i18n"
)

func ovSettingsFakeHandler(t *testing.T, source string, mu *sync.Mutex, putBodies *[]string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		if r.Method == http.MethodPut && r.URL.Path == "/api/settings" {
			*putBodies = append(*putBodies, string(body))
		}
		mu.Unlock()
		switch {
		case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
			ov := `{"baseUrl":"http://127.0.0.1:19331","apiKey":"ov-secret-key","personaTimeoutMs":800,"recallTimeoutMs":3000,"recallTokenBudget":1600}`
			io.WriteString(w, `{"memory":{"enabled":true,"autoRetrieve":true,"autoSummarize":true,"source":"`+source+`","openviking":`+ov+`}}`)
		case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
			io.WriteString(w, `{}`)
		case r.URL.Path == "/api/memories/stats":
			io.WriteString(w, `{"total":4,"bySource":{"manual":1,"auto":1,"chat":1,"unknown":1},"byThread":{},"activity":2}`)
		case strings.HasPrefix(r.URL.Path, "/api/memories"):
			io.WriteString(w, `{"items":[`+
				`{"id":"m1","content":"manual row u4","metadata":{"source":"manual"},"createdAt":"","updatedAt":""},`+
				`{"id":"m2","content":"auto row u4","metadata":{"source":"auto"},"createdAt":"","updatedAt":""},`+
				`{"id":"m3","content":"chat row u4","metadata":{"source":"chat"},"createdAt":"","updatedAt":""},`+
				`{"id":"m4","content":"external row u4","metadata":{"source":"unknown"},"createdAt":"","updatedAt":""}`+
				`],"total":4}`)
		default:
			io.WriteString(w, `{}`)
		}
	}
}

func pumpUntilSettings(t *testing.T, tt *ui.Tester, ch chan func(), cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		drainSettingsUpdates(ch)
		tt.Advance(50 * time.Millisecond)
		tt.Frame()
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	drainSettingsUpdates(ch)
	tt.Frame()
	return cond()
}

func clickLastLabelRect(tt *ui.Tester, label string) bool {
	all := tt.FindAll(label)
	if len(all) == 0 {
		return false
	}
	r := all[len(all)-1]
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	return true
}

func TestMemorySourceDropdownOffersOpenViking(t *testing.T) {
	var mu sync.Mutex
	var puts []string
	a, ch := newUnloadedSettingsApp(t, "memory", ovSettingsFakeHandler(t, "builtin", &mu, &puts))
	tt := ui.NewTester(a.SettingsView, 980, 3000)
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool { return tt.HasText("Alma") && a.sw.local != nil })

	a.sw.selState("memory-source").open = true
	tt.Frame()
	tt.Frame()
	if _, ok := tt.Find("OpenViking"); !ok {
		t.Fatalf("Memory source dropdown does not offer OpenViking: texts=%v", tt.Texts())
	}
}

func TestMemoryOVHidesBuiltinControlsAndFormatsChipsAndDates(t *testing.T) {
	var mu sync.Mutex
	var puts []string
	a, ch := newUnloadedSettingsApp(t, "memory", ovSettingsFakeHandler(t, "openviking", &mu, &puts))
	tt := ui.NewTester(a.SettingsView, 980, 3200)
	wait := func(done func() bool) { pumpSettingsFrames(t, tt, ch, 5*time.Second, done) }
	wait(func() bool { return tt.HasText("manual row u4") && a.sw.local != nil })

	if !tt.HasText("OpenViking URL") {
		t.Fatalf("OV connection fields not rendered: %v", tt.Texts())
	}
	if !tt.HasText("API Key") {
		t.Fatal("OV API key field label missing")
	}
	for _, lbl := range []string{"Persona timeout (ms)", "Recall timeout (ms)", "Recall token budget"} {
		if !tt.HasText(lbl) {
			t.Fatalf("OV numeric field label %q not rendered: %v", lbl, tt.Texts())
		}
	}
	for _, forbidden := range []string{"Clear All", "Embedding Model", "Memory Sleep", "Invalid Date", "Screen Activity", "Rebuild Embeddings"} {
		if tt.HasText(forbidden) {
			t.Fatalf("OV mode must not render %q; texts=%v", forbidden, tt.Texts())
		}
	}
	if !tt.HasText("External") {
		t.Fatalf("metadata.source=unknown chip must render External label: %v", tt.Texts())
	}
	if !tt.HasText("From chat") {
		t.Fatalf("metadata.source=chat chip must render From chat label: %v", tt.Texts())
	}
	if !tt.HasText("Auto") || !tt.HasText("Manual") {
		t.Fatalf("auto/manual chips missing: %v", tt.Texts())
	}
}

func TestMemoryOVSwitchBackConfirmDialogEnglish(t *testing.T) {
	var mu sync.Mutex
	var puts []string
	a, ch := newUnloadedSettingsApp(t, "memory", ovSettingsFakeHandler(t, "openviking", &mu, &puts))
	tt := ui.NewTester(a.SettingsView, 980, 3000)
	if !pumpUntilSettings(t, tt, ch, func() bool { return a.sw.local != nil && a.sw.str("memory.source") == "openviking" }) {
		t.Fatal("settings did not load memory.source=openviking")
	}

	a.sw.selState("memory-source").open = true
	tt.Frame()
	tt.Frame()
	if _, ok := tt.Find("OpenViking"); !ok {
		t.Fatal("OpenViking option missing from open source select")
	}
	if !clickLastLabelRect(tt, i18n.T("settings.memory.sourceBuiltin", "Alma")) {
		t.Fatal("builtin option label not found")
	}
	tt.Advance(400 * time.Millisecond)
	tt.Frame()
	pumpUntilSettings(t, tt, ch, func() bool { return tt.HasText("will not be merged back") || a.sw.str("memory.source") != "openviking" })
	if a.sw.str("memory.source") != "openviking" {
		t.Fatal("source must not switch before confirm dialog is confirmed")
	}
	if !tt.HasText("will not be merged back") {
		t.Fatalf("OV->builtin confirm dialog missing non-merge notice: %v", tt.Texts())
	}
	if !clickLastLabelRect(tt, "Confirm") {
		t.Fatalf("no Confirm button in switch dialog: %v", tt.Texts())
	}
	pumpUntilSettings(t, tt, ch, func() bool { return a.sw.str("memory.source") == "builtin" })
	if a.sw.str("memory.source") != "builtin" {
		t.Fatal("confirm did not apply source switch to builtin")
	}
}

func TestMemoryOVSwitchBackConfirmDialogChinese(t *testing.T) {
	var mu sync.Mutex
	var puts []string
	a, ch := newUnloadedSettingsApp(t, "memory", ovSettingsFakeHandler(t, "openviking", &mu, &puts))
	fxWithSys(t, "zh-CN")
	fxWithLang(t, "zh")
	tt := ui.NewTester(a.SettingsView, 980, 3000)
	if !pumpUntilSettings(t, tt, ch, func() bool { return a.sw.local != nil && a.sw.str("memory.source") == "openviking" }) {
		t.Fatal("zh settings did not load memory.source=openviking")
	}

	a.sw.selState("memory-source").open = true
	tt.Frame()
	tt.Frame()
	if _, ok := tt.Find("OpenViking"); !ok {
		t.Fatal("OpenViking option missing in zh dropdown")
	}
	if !clickLastLabelRect(tt, i18n.T("settings.memory.sourceBuiltin", "Alma")) {
		t.Fatal("zh builtin option label not found")
	}
	tt.Advance(400 * time.Millisecond)
	tt.Frame()
	pumpUntilSettings(t, tt, ch, func() bool { return tt.HasText("不会反向合并") || a.sw.str("memory.source") != "openviking" })
	if !tt.HasText("不会反向合并") {
		t.Fatalf("zh switch dialog must state OV additions are not reverse-merged: %v", tt.Texts())
	}
}

func TestMemoryOVSettingsSetEmitsNestedHTTPPut(t *testing.T) {
	var mu sync.Mutex
	var puts []string
	a, ch := newUnloadedSettingsApp(t, "memory", ovSettingsFakeHandler(t, "builtin", &mu, &puts))
	tt := ui.NewTester(a.SettingsView, 980, 2000)
	pumpSettingsFrames(t, tt, ch, 5*time.Second, func() bool { return a.sw.local != nil })

	a.sw.selState("memory-source").open = true
	tt.Frame()
	tt.Frame()
	r, ok := tt.Find("OpenViking")
	if !ok {
		t.Fatal("OpenViking option not present in source dropdown")
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	pumpUntilSettings(t, tt, ch, func() bool { return a.sw.str("memory.source") == "openviking" })

	a.sw.set("memory.openviking.baseUrl", "http://127.0.0.1:19999")
	a.sw.set("memory.openviking.personaTimeoutMs", float64(777))
	a.saveSettings()

	pumpUntilSettings(t, tt, ch, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(puts) >= 1
	})
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, body := range puts {
		var m map[string]any
		if json.Unmarshal([]byte(body), &m) != nil {
			continue
		}
		memObj, _ := m["memory"].(map[string]any)
		if memObj == nil {
			continue
		}
		ovObj, _ := memObj["openviking"].(map[string]any)
		if memObj["source"] == "openviking" && ovObj != nil && ovObj["baseUrl"] == "http://127.0.0.1:19999" {
			found = true
		}
	}
	if !found {
		t.Fatalf("PUT /api/settings bodies did not carry nested memory.openviking keys: %v", puts)
	}
}
