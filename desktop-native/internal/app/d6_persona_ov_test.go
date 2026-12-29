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

type d6OVFakeAPI struct {
	mu         sync.Mutex
	userGets   int
	fileGets   []string
	userPuts   []map[string]any
	filePuts   []map[string]any
	failPutErr string
}

func (f *d6OVFakeAPI) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
			io.WriteString(w, `{"memory":{"source":"openviking"}}`)
		case r.URL.Path == "/api/personal" && r.Method == http.MethodGet:
			io.WriteString(w, `{"threadId":"main","settings":{"threadId":"main","permissions":{},"routing":{}},"today":{"spentUsd":0}}`)
		case r.URL.Path == "/api/personal/runs":
			io.WriteString(w, `{"runs":[],"approvals":[]}`)
		case r.URL.Path == "/api/personal/past":
			io.WriteString(w, `{"threads":[]}`)
		case r.URL.Path == "/api/soul-growth/status":
			w.WriteHeader(404)
			io.WriteString(w, `{}`)
		case r.URL.Path == "/api/memories/ov-user" && r.Method == http.MethodGet:
			f.userGets++
			io.WriteString(w, `{"found":true,"content":"SERVER OV USER CONTENT\n","rel":"USER.md","synced":true}`)
		case r.URL.Path == "/api/memories/ov-user" && r.Method == http.MethodPut:
			if f.failPutErr != "" {
				msg := f.failPutErr
				f.failPutErr = ""
				w.WriteHeader(500)
				io.WriteString(w, `{"error":"`+msg+`"}`)
				return
			}
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			f.userPuts = append(f.userPuts, m)
			c, _ := m["content"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "content": c, "rel": "USER.md", "synced": true})
		case r.URL.Path == "/api/memories/ov-file" && r.Method == http.MethodGet:
			f.fileGets = append(f.fileGets, r.URL.RawQuery)
			io.WriteString(w, `{"found":true,"content":"SERVER OV MEM CONTENT\n","rel":"MEMORY.md","synced":true}`)
		case r.URL.Path == "/api/memories/ov-file" && r.Method == http.MethodPut:
			if f.failPutErr != "" {
				msg := f.failPutErr
				f.failPutErr = ""
				w.WriteHeader(500)
				io.WriteString(w, `{"error":"`+msg+`"}`)
				return
			}
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			f.filePuts = append(f.filePuts, m)
			c, _ := m["content"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "content": c, "rel": m["rel"], "synced": true})
		default:
			io.WriteString(w, `{}`)
		}
	})
}

func newD6OVTestApp(t *testing.T, source string, apiFake *d6OVFakeAPI) (*App, func(tt *ui.Tester, n int), *[]string) {
	t.Helper()
	fxWithLang(t, "en")
	srv := httptest.NewServer(apiFake.handler(t))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", home+"/data")
	t.Setenv("ALMA_NATIVE_PREFS", t.TempDir()+"/prefs.json")

	a, _ := liveApp()
	t.Cleanup(a.Close)
	a.client = api.NewClient(srv.URL)
	var mu sync.Mutex
	var posted []func()
	a.post = func(fn func()) { mu.Lock(); posted = append(posted, fn); mu.Unlock() }
	settingsTree := map[string]any{"memory": map[string]any{"source": source}}
	a.settingsTree = settingsTree
	a.sw.local = settingsTree
	a.sw.tab, a.settingsTab = "personal", "personal"

	prevDir, prevOpen := d6PersonaDir, d6PersonaOpen
	dir := home + "/.config/alma"
	d6PersonaDir = func() string { return dir }
	var opened []string
	d6PersonaOpen = func(p string) error { opened = append(opened, p); return nil }
	t.Cleanup(func() { d6PersonaDir, d6PersonaOpen = prevDir, prevOpen })

	frames := func(tt *ui.Tester, n int) {
		for i := 0; i < n; i++ {
			mu.Lock()
			fs := posted
			posted = nil
			mu.Unlock()
			for _, fn := range fs {
				fn()
			}
			tt.Advance(80 * time.Millisecond)
			tt.Frame()
		}
	}
	return a, frames, &opened
}

func pumpD6OVUntil(frames func(*ui.Tester, int), tt *ui.Tester, timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		frames(tt, 1)
	}
	return cond()
}

func d6OVEditorFocused(t *testing.T, tt *ui.Tester, frames func(*ui.Tester, int)) {
	t.Helper()
	if !pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { active, _ := tt.TextInputActive(); return active }) {
		if err := tt.Click("OV persona editor"); err != nil {
			t.Fatalf("focus OV persona editor textarea: %v", err)
		}
	}
	if !pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { active, _ := tt.TextInputActive(); return active }) {
		t.Fatal("OV persona editor textarea is not focused")
	}
}

func d6OVTextareaText(tt *ui.Tester) string {
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Key(ui.Cmd, ui.KeyC)
	return tt.Clipboard()
}

func d6OVReplaceTextarea(tt *ui.Tester, frames func(*ui.Tester, int), s string) {
	tt.Key(ui.Cmd, ui.KeyA)
	tt.SetClipboard(s)
	tt.Key(ui.Cmd, ui.KeyV)
	frames(tt, 1)
}

func d6OVClickLast(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	all := tt.FindAll(label)
	if len(all) == 0 {
		t.Fatalf("no %q button on screen: %v", label, tt.Texts())
	}
	r := all[len(all)-1]
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
}

func TestD6PersonaOVModalEditorUserAndMemory(t *testing.T) {
	fake := &d6OVFakeAPI{}
	a, frames, opened := newD6OVTestApp(t, "openviking", fake)
	tt := ui.NewTester(a.SettingsView, 900, 1800)
	frames(tt, 10)
	if !tt.HasText("About you") {
		t.Fatalf("personal card not rendered: %v", tt.Texts())
	}

	tt.ClickAt(d6RowButton(t, tt, "About you", "Open"))
	if !pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { return tt.HasText("Edit USER.md") }) {
		t.Fatalf("Open in OV mode did not open in-app USER.md modal editor; external opened=%v texts=%v", *opened, tt.Texts())
	}
	if len(*opened) != 0 {
		t.Fatalf("OV modal Open must not launch external editor: %v", *opened)
	}
	d6OVEditorFocused(t, tt, frames)
	if got := d6OVTextareaText(tt); !strings.Contains(got, "SERVER OV USER CONTENT") {
		t.Fatalf("modal editor did not load server GET content into textarea: %q", got)
	}
	d6OVReplaceTextarea(tt, frames, "EDITED MODAL USER BODY")
	d6OVClickLast(t, tt, "Save")
	pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { return !tt.HasText("Edit USER.md") })
	fake.mu.Lock()
	userPuts := append([]map[string]any(nil), fake.userPuts...)
	fake.mu.Unlock()
	if len(userPuts) == 0 {
		t.Fatal("Save in OV USER.md modal never sent PUT to server")
	}
	if userPuts[len(userPuts)-1]["content"] != "EDITED MODAL USER BODY" {
		t.Fatalf("PUT ov-user content = %v, want typed body", userPuts[len(userPuts)-1]["content"])
	}
	if tt.HasText("Edit USER.md") {
		t.Fatal("modal should close after confirmed PUT")
	}

	tt.ClickAt(d6RowButton(t, tt, "Long-term memory", "Open"))
	if !pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { return tt.HasText("Edit MEMORY.md") }) {
		t.Fatal("Open on MEMORY.md did not open in-app modal editor in OV mode")
	}
	d6OVEditorFocused(t, tt, frames)
	if got := d6OVTextareaText(tt); !strings.Contains(got, "SERVER OV MEM CONTENT") {
		t.Fatalf("MEMORY.md modal did not load server GET content: %q", got)
	}
	d6OVReplaceTextarea(tt, frames, "EDITED MODAL MEM BODY")
	d6OVClickLast(t, tt, "Save")
	pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { return !tt.HasText("Edit MEMORY.md") })
	fake.mu.Lock()
	filePuts := append([]map[string]any(nil), fake.filePuts...)
	fake.mu.Unlock()
	if len(filePuts) == 0 || filePuts[len(filePuts)-1]["rel"] != "MEMORY.md" || filePuts[len(filePuts)-1]["content"] != "EDITED MODAL MEM BODY" {
		t.Fatalf("MEMORY.md PUT not sent with typed content: %+v", filePuts)
	}

	tt.ClickAt(d6RowButton(t, tt, "Long-term memory", "Open"))
	if !pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { return tt.HasText("Edit MEMORY.md") }) {
		t.Fatal("MEMORY.md modal did not reopen")
	}
	d6OVEditorFocused(t, tt, frames)
	d6OVReplaceTextarea(tt, frames, "SHOULD_FAIL_SAVE")
	fake.mu.Lock()
	fake.failPutErr = "injected OV write failure"
	fake.mu.Unlock()
	d6OVClickLast(t, tt, "Save")
	pumpD6OVUntil(frames, tt, 12*time.Second, func() bool { return tt.HasText("injected OV write failure") })
	if !tt.HasText("Edit MEMORY.md") || !tt.HasText("injected OV write failure") {
		t.Fatalf("failed PUT must keep modal open and show server error: %v", tt.Texts())
	}
}

func TestD6PersonaBuiltinStillUsesExternalOpen(t *testing.T) {
	fake := &d6OVFakeAPI{}
	a, frames, opened := newD6OVTestApp(t, "builtin", fake)
	tt := ui.NewTester(a.SettingsView, 900, 1800)
	frames(tt, 10)
	tt.ClickAt(d6RowButton(t, tt, "About you", "Open"))
	frames(tt, 2)
	if len(*opened) != 1 {
		t.Fatalf("builtin Open must still call external open: %v", *opened)
	}
	if tt.HasText("Edit USER.md") {
		t.Fatal("builtin Open must not open OV modal")
	}
}
