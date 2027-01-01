package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/api"
)

type u4fxMyGoFake struct {
	mu          sync.Mutex
	source      string
	userContent string
	userVersion int64
	userGetFail bool
	fileContent map[string]string
	fileVersion map[string]int64
	userPuts    []map[string]any
	filePuts    []map[string]any
	fileGetRels []string
	statsGets   int
	listGets    int
	putGate     chan struct{}
}

func (f *u4fxMyGoFake) counts() (stats, list int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statsGets, f.listGets
}

func (f *u4fxMyGoFake) putsCount() (user, file int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.userPuts), len(f.filePuts)
}

func (f *u4fxMyGoFake) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")

		f.mu.Lock()
		switch {
		case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"memory": map[string]any{"source": f.sourceSnapshot()}})
			return
		case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if memObj, ok := m["memory"].(map[string]any); ok {
				if src, ok := memObj["source"].(string); ok {
					f.source = src
				}
			}
			f.mu.Unlock()
			io.WriteString(w, `{}`)
			return
		case r.URL.Path == "/api/memories/stats" && r.Method == http.MethodGet:
			f.statsGets++
			f.mu.Unlock()
			io.WriteString(w, `{"total":2,"bySource":{"manual":2},"byThread":{},"activity":0}`)
			return
		case r.URL.Path == "/api/memories" && r.Method == http.MethodGet:
			f.listGets++
			f.mu.Unlock()
			io.WriteString(w, `{"items":[],"total":0}`)
			return
		case r.URL.Path == "/api/memories/ov-user" && r.Method == http.MethodGet:
			fail := f.userGetFail
			content, ver := f.userContent, f.userVersion
			f.mu.Unlock()
			if fail {
				w.WriteHeader(500)
				io.WriteString(w, `{"error":"injected USER GET failure"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "content": content, "version": ver, "rel": "USER.md", "synced": true})
			return
		case r.URL.Path == "/api/memories/ov-user" && r.Method == http.MethodPut:
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			f.userPuts = append(f.userPuts, m)
			gate := f.putGate
			f.mu.Unlock()

			if gate != nil {
				select {
				case <-gate:
				case <-time.After(15 * time.Second):
				}
			}

			f.mu.Lock()
			defer f.mu.Unlock()
			if ev, ok := m["expectedVersion"]; ok {
				if evf, ok := ev.(float64); ok && int64(evf) != f.userVersion {
					w.WriteHeader(409)
					io.WriteString(w, `{"error":"Archive version conflict, reload before saving"}`)
					return
				}
			}
			c, _ := m["content"].(string)
			f.userContent = c
			f.userVersion++
			_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "content": c, "version": f.userVersion, "rel": "USER.md", "synced": true})
			return
		case r.URL.Path == "/api/memories/ov-file" && r.Method == http.MethodGet:
			rel := r.URL.Query().Get("rel")
			f.fileGetRels = append(f.fileGetRels, rel)
			content := f.fileContent[rel]
			if content == "" {
				content = "OV FILE BODY FOR " + rel + "\n"
			}
			if f.fileVersion == nil {
				f.fileVersion = map[string]int64{}
			}
			ver := f.fileVersion[rel]
			if ver == 0 {
				ver = 7
				f.fileVersion[rel] = ver
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "content": content, "version": ver, "rel": rel, "synced": true})
			return
		case r.URL.Path == "/api/memories/ov-file" && r.Method == http.MethodPut:
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			f.filePuts = append(f.filePuts, m)
			rel, _ := m["rel"].(string)
			c, _ := m["content"].(string)
			if f.fileContent == nil {
				f.fileContent = map[string]string{}
			}
			if f.fileVersion == nil {
				f.fileVersion = map[string]int64{}
			}
			f.fileContent[rel] = c
			f.fileVersion[rel]++
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "content": c, "version": f.fileVersionSnapshot(rel), "rel": rel, "synced": true})
			return
		}
		f.mu.Unlock()

		switch r.URL.Path {
		case "/api/personal":
			io.WriteString(w, `{"threadId":"main","settings":{"threadId":"main","permissions":{},"routing":{}},"today":{"spentUsd":0}}`)
		case "/api/personal/runs":
			io.WriteString(w, `{"runs":[],"approvals":[]}`)
		case "/api/personal/past":
			io.WriteString(w, `{"threads":[]}`)
		case "/api/soul-growth/status":
			w.WriteHeader(404)
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{}`)
		}
	}
}

func (f *u4fxMyGoFake) sourceSnapshot() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.source
}

func (f *u4fxMyGoFake) fileVersionSnapshot(rel string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fileVersion[rel]
}

func newU4fxMyGoApp(t *testing.T, source string, handler http.HandlerFunc) (*App, func(tt *ui.Tester, n int), *[]string, string) {
	t.Helper()
	fxWithLang(t, "en")
	srv := httptest.NewServer(handler)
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
			tt.Advance(60 * time.Millisecond)
			tt.Frame()
		}
	}
	return a, frames, &opened, home
}

func TestU4FixMyGoEditorFailedGETSaveBlocked(t *testing.T) {
	fake := &u4fxMyGoFake{source: "openviking", userContent: "SERVER USER V1", userVersion: 4, userGetFail: true}
	a, frames, _, _ := newU4fxMyGoApp(t, "openviking", fake.handler(t))
	tt := ui.NewTester(a.SettingsView, 900, 1800)
	frames(tt, 8)

	tt.ClickAt(d6RowButton(t, tt, "About you", "Open"))
	if !pumpD6OVUntil(frames, tt, 5*time.Second, func() bool { return d6OVEditorState(a).errMsg != "" && !d6OVEditorState(a).loading }) {
		t.Fatalf("failed GET did not finish loading with error: err=%q", d6OVEditorState(a).errMsg)
	}
	fake.mu.Lock()
	fake.userGetFail = false
	fake.mu.Unlock()
	frames(tt, 8)

	beforeU, beforeF := fake.putsCount()
	d6OVClickLast(t, tt, "Save")
	frames(tt, 12)
	afterU, afterF := fake.putsCount()
	if afterU != beforeU || afterF != beforeF {
		t.Fatalf("Save after failed GET must send 0 PUT requests even after server recovers, sent user=%d file=%d", afterU-beforeU, afterF-beforeF)
	}
}

func TestU4FixMyGoEditor409PreservesExternalAndDraftWithExpectedVersion(t *testing.T) {
	fake := &u4fxMyGoFake{source: "openviking", userContent: "REMOTE USER V1", userVersion: 3}
	a, frames, _, _ := newU4fxMyGoApp(t, "openviking", fake.handler(t))
	tt := ui.NewTester(a.SettingsView, 900, 1800)
	frames(tt, 8)

	tt.ClickAt(d6RowButton(t, tt, "About you", "Open"))
	if !pumpD6OVUntil(frames, tt, 8*time.Second, func() bool { return !d6OVEditorState(a).loading && d6OVEditorState(a).draft == "REMOTE USER V1" }) {
		t.Fatal("USER.md modal did not load initial content")
	}
	d6OVEditorFocused(t, tt, frames)
	d6OVReplaceTextarea(tt, frames, "MY UNSAVED DRAFT TEXT")

	fake.mu.Lock()
	fake.userContent = "EXTERNAL EDIT V4"
	fake.userVersion = 4
	fake.mu.Unlock()

	d6OVClickLast(t, tt, "Save")
	if !pumpD6OVUntil(frames, tt, 8*time.Second, func() bool {
		u, _ := fake.putsCount()
		return u >= 1 && d6OVEditorState(a).errMsg != "" && !d6OVEditorState(a).saving
	}) {
		u, _ := fake.putsCount()
		t.Errorf("concurrent external edit did not produce 409 conflict error state: puts=%d err=%q draft=%q", u, d6OVEditorState(a).errMsg, d6OVEditorState(a).draft)
	}

	fake.mu.Lock()
	puts := append([]map[string]any(nil), fake.userPuts...)
	curOV := fake.userContent
	fake.mu.Unlock()
	if len(puts) != 1 {
		t.Errorf("expected exactly 1 PUT attempt (no auto-retry), got %d", len(puts))
	}
	if len(puts) > 0 {
		if ev, ok := puts[0]["expectedVersion"]; !ok || ev != float64(3) {
			t.Errorf("PUT must send expectedVersion=3 from loaded GET version: body=%v", puts[0])
		}
	}
	if curOV != "EXTERNAL EDIT V4" {
		t.Errorf("409 conflict overwrote concurrent external OV content: %q", curOV)
	}
	if !tt.HasText("Edit USER.md") {
		t.Error("409 conflict must keep modal open")
	}
	if d6OVEditorState(a).draft != "MY UNSAVED DRAFT TEXT" {
		t.Errorf("409 conflict must preserve draft content: draft=%q", d6OVEditorState(a).draft)
	}
	frames(tt, 15)
	if u, _ := fake.putsCount(); u != 1 {
		t.Errorf("modal must never auto-retry stale draft with new version: total PUTs=%d", u)
	}
}

func TestU4FixMyGoEditorEscapeDuringSaveKeepsModalOpenAndDraft(t *testing.T) {
	gate := make(chan struct{})
	fake := &u4fxMyGoFake{source: "openviking", userContent: "REMOTE USER ESC", userVersion: 2, putGate: gate}
	a, frames, _, _ := newU4fxMyGoApp(t, "openviking", fake.handler(t))
	tt := ui.NewTester(a.SettingsView, 900, 1800)
	frames(tt, 8)

	tt.ClickAt(d6RowButton(t, tt, "About you", "Open"))
	if !pumpD6OVUntil(frames, tt, 8*time.Second, func() bool { return !d6OVEditorState(a).loading && d6OVEditorState(a).draft == "REMOTE USER ESC" }) {
		t.Fatal("USER.md modal did not load for Escape test")
	}
	d6OVEditorFocused(t, tt, frames)
	d6OVReplaceTextarea(tt, frames, "DRAFT DURING SLOW SAVE")

	d6OVClickLast(t, tt, "Save")
	if !pumpD6OVUntil(frames, tt, 5*time.Second, func() bool {
		u, _ := fake.putsCount()
		return u >= 1 && d6OVEditorState(a).saving
	}) {
		close(gate)
		t.Fatal("slow save PUT did not start before Escape")
	}

	tt.Key(0, ui.KeyEscape)
	frames(tt, 2)
	openAfterEsc := d6OVEditorState(a).dlg.open
	close(gate)
	pumpD6OVUntil(frames, tt, 5*time.Second, func() bool { return !d6OVEditorState(a).saving })

	if !openAfterEsc {
		t.Fatal("Escape during in-flight save closed modal instead of keeping modal/draft intact while saving")
	}
	if d6OVEditorState(a).draft != "DRAFT DURING SLOW SAVE" {
		t.Fatalf("draft lost during save/Escape sequence: %q", d6OVEditorState(a).draft)
	}
}

func TestU4FixMyGoDailyNotesOVOpensArchiveEditor(t *testing.T) {
	fake := &u4fxMyGoFake{source: "openviking", fileContent: map[string]string{}, fileVersion: map[string]int64{}}
	a, frames, opened, home := newU4fxMyGoApp(t, "openviking", fake.handler(t))
	tt := ui.NewTester(a.SettingsView, 900, 1800)
	frames(tt, 8)

	today := time.Now().Format("2006-01-02")
	wantRel := "memory/" + today + ".md"

	tt.ClickAt(d6RowButton(t, tt, "Daily notes", "Open"))
	if !pumpD6OVUntil(frames, tt, 8*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, rel := range fake.fileGetRels {
			if rel == wantRel {
				return true
			}
		}
		return false
	}) {
		fake.mu.Lock()
		gets := append([]string(nil), fake.fileGetRels...)
		fake.mu.Unlock()
		t.Fatalf("OV daily notes Open did not GET archive rel=%s; opened=%v fileGets=%v", wantRel, *opened, gets)
	}
	if len(*opened) != 0 {
		t.Fatalf("OV daily notes Open must not call OS open: %v", *opened)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "alma", "memory")); err == nil {
		t.Fatal("OV daily notes Open must not create legacy local memory directory")
	}

	d6OVEditorFocused(t, tt, frames)
	d6OVReplaceTextarea(tt, frames, "DAILY NOTE IN APP EDIT")
	d6OVClickLast(t, tt, "Save")
	if !pumpD6OVUntil(frames, tt, 8*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.filePuts) >= 1
	}) {
		t.Fatal("daily note modal Save never sent PUT")
	}
	fake.mu.Lock()
	lastPut := fake.filePuts[len(fake.filePuts)-1]
	fake.mu.Unlock()
	if lastPut["rel"] != wantRel {
		t.Fatalf("daily note PUT rel = %v, want %s", lastPut["rel"], wantRel)
	}
	if ev, ok := lastPut["expectedVersion"]; !ok || ev != float64(7) {
		t.Fatalf("daily note PUT expectedVersion = %v (%v), want 7 from GET", lastPut["expectedVersion"], ok)
	}
}

func TestU4FixMyGoRefreshAndSourceSwitchReloadListAndStats(t *testing.T) {
	fake := &u4fxMyGoFake{source: "builtin"}
	a, ch := newUnloadedSettingsApp(t, "memory", fake.handler(t))
	tt := ui.NewTester(a.SettingsView, 980, 3000)
	if !pumpUntilSettings(t, tt, ch, func() bool {
		s, l := fake.counts()
		return a.sw.local != nil && s >= 1 && l >= 1
	}) {
		s, l := fake.counts()
		t.Fatalf("initial memory list/stats not loaded: stats=%d list=%d", s, l)
	}

	s0, l0 := fake.counts()
	if !clickLastLabelRect(tt, "Refresh") {
		t.Fatal("Refresh button not found on memory settings")
	}
	if !pumpUntilSettings(t, tt, ch, func() bool {
		s, l := fake.counts()
		return s > s0 && l > l0
	}) {
		s, l := fake.counts()
		t.Errorf("Refresh must reload both list and stats: before stats=%d list=%d after stats=%d list=%d", s0, l0, s, l)
	}

	a.sw.selState("memory-source").open = true
	tt.Frame()
	tt.Frame()
	r, ok := tt.Find("OpenViking")
	if !ok {
		t.Fatal("OpenViking option missing in source dropdown")
	}
	s1, l1 := fake.counts()
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	if !pumpUntilSettings(t, tt, ch, func() bool {
		s, l := fake.counts()
		return a.sw.str("memory.source") == "openviking" && s > s1 && l > l1
	}) {
		s, l := fake.counts()
		t.Fatalf("switching memory.source must reload both list and stats: before stats=%d list=%d after stats=%d list=%d src=%s", s1, l1, s, l, a.sw.str("memory.source"))
	}
}

func TestU4FixMyGoExportDialogOVExclusionWarning(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   bool
	}{{"openviking", true}, {"builtin", false}} {
		t.Run(tc.source, func(t *testing.T) {
			fake := &u4fxMyGoFake{source: tc.source}
			a, ch := newUnloadedSettingsApp(t, "data", fake.handler(t))
			tt := ui.NewTester(a.SettingsView, 1100, 1200)
			if !pumpUntilSettings(t, tt, ch, func() bool { return a.sw.local != nil && a.sw.str("memory.source") == tc.source }) {
				t.Fatalf("data settings did not load source=%s", tc.source)
			}
			st := a.dataSDataState()
			st.exportOpen = true
			tt.Frame()
			tt.Frame()

			joined := strings.Join(tt.Texts(), "\n")
			has := strings.Contains(joined, "do not include OpenViking-resident memories")
			if has != tc.want {
				t.Fatalf("export dialog OV exclusion notice presence = %v, want %v (source=%s); texts=%v", has, tc.want, tc.source, tt.Texts())
			}
		})
	}
}
