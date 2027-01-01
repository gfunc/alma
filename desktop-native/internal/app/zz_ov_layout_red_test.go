package app

import (
	"fmt"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/i18n"
)

func zzOVNewView(t *testing.T, source string, handler http.HandlerFunc) (*App, chan func(), *ui.Tester, *ui.Context) {
	t.Helper()
	a, ch := newUnloadedSettingsApp(t, "memory", handler)
	var viewCtx *ui.Context
	tt := ui.NewTester(func(c *ui.Context) {
		viewCtx = c
		a.SettingsView(c)
	}, 980, 3200)
	tt.SetScale(1)
	tt.SetDark(false)
	pumpSettingsFrames(t, tt, ch, 3*time.Second, func() bool {
		if !tt.HasText(i18n.T("settings.memory.source", "Memory source")) {
			return false
		}
		if source == "openviking" {
			return tt.HasText("Recall token budget") && viewCtx != nil &&
				len(zzOVFieldBoxes(viewCtx.CapTextBoxes(), "ov-secret-key")) > 0
		}
		return tt.HasText(i18n.T("settings.memory.maxRetrievedMemories", "Max retrieved memories")) &&
			tt.HasText(i18n.T("settings.memory.autoSummarize", "Auto summarize conversations"))
	})
	drainSettingsUpdates(ch)
	tt.Frame()
	return a, ch, tt, viewCtx
}

func zzOVTextX(boxes []ui.CapTextBox, label string) (float32, bool) {
	var x float32
	found := false
	for _, b := range boxes {
		if b.Field || b.Text != label {
			continue
		}
		if !found || b.X < x {
			x = b.X
		}
		found = true
	}
	return x, found
}

func zzOVFieldBoxes(boxes []ui.CapTextBox, value string) []ui.Rect {
	var out []ui.Rect
	for _, b := range boxes {
		if b.Field && b.Text == value {
			out = append(out, b.Rect)
		}
	}
	return out
}

func zzOVFieldSummary(boxes []ui.CapTextBox) string {
	var parts []string
	for _, b := range boxes {
		if b.Field {
			parts = append(parts, fmt.Sprintf("%q@%.0f(w=%.0f)", b.Text, b.X, b.W))
		}
	}
	return strings.Join(parts, ", ")
}

func TestOVLayoutFieldsAlignInCardAndCompactInputs(t *testing.T) {
	_, _, _, viewCtx := zzOVNewView(t, "openviking", ovSettingsFakeHandler(t, "openviking", new(sync.Mutex), new([]string)))
	boxes := viewCtx.CapTextBoxes()

	sourceLeft, ok := zzOVTextX(boxes, i18n.T("settings.memory.source", "Memory source"))
	if !ok {
		t.Fatal("Memory source row label not found")
	}

	labels := []string{
		i18n.T("settings.memory.ovBaseUrl", "OpenViking URL"),
		i18n.T("settings.memory.ovAPIKey", "API Key"),
		i18n.T("settings.memory.ovAccount", "Account (optional)"),
		i18n.T("settings.memory.ovUser", "User (optional)"),
		i18n.T("settings.memory.ovPersonaTimeout", "Persona timeout (ms)"),
		i18n.T("settings.memory.ovRecallTimeout", "Recall timeout (ms)"),
		i18n.T("settings.memory.ovRecallBudget", "Recall token budget"),
	}
	for _, label := range labels {
		x, ok := zzOVTextX(boxes, label)
		if !ok {
			t.Errorf("OV field label %q not rendered as text", label)
			continue
		}
		if d := math.Abs(float64(x - sourceLeft)); d > 3 {
			t.Errorf("label %q left x=%.2f, not aligned with Memory source label x=%.2f (diff=%.2f, want <=3)", label, x, sourceLeft, x-sourceLeft)
		}
	}

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"persona timeout", "800"},
		{"recall timeout", "3000"},
		{"recall token budget", "1600"},
	} {
		rs := zzOVFieldBoxes(boxes, tc.value)
		if len(rs) == 0 {
			t.Errorf("%s numeric input with value %q not found; fields: %s", tc.name, tc.value, zzOVFieldSummary(boxes))
			continue
		}
		if rs[0].W >= 220 {
			t.Errorf("%s numeric input width=%.2f, want compact (<220 logical px, not full card width)", tc.name, rs[0].W)
		}
	}

	for _, val := range []string{"http://127.0.0.1:19331", "ov-secret-key"} {
		rs := zzOVFieldBoxes(boxes, val)
		if len(rs) == 0 {
			t.Errorf("text/secret input with value %q not found; fields: %s", val, zzOVFieldSummary(boxes))
			continue
		}
		if rs[0].W > 260 {
			t.Errorf("text input %q width=%.2f, want compact row control (<=260, not full width)", val, rs[0].W)
		}
	}

	notice := ovExportExclusionNotice()
	if nx, ok := zzOVTextX(boxes, notice); !ok {
		t.Errorf("export exclusion notice %q not rendered", notice)
	} else if d := math.Abs(float64(nx - sourceLeft)); d > 3 {
		t.Errorf("export notice left x=%.2f, not aligned with card content left x=%.2f (diff=%.2f)", nx, sourceLeft, nx-sourceLeft)
	}
}

func TestOVLayoutChineseUsesLocaleRowsAndAlignment(t *testing.T) {
	_, ch, tt, viewCtx := zzOVNewView(t, "openviking", ovSettingsFakeHandler(t, "openviking", new(sync.Mutex), new([]string)))
	prev := i18n.Language()
	i18n.SetLanguage("zh")
	t.Cleanup(func() { i18n.SetLanguage(prev) })
	pumpSettingsFrames(t, tt, ch, 2*time.Second, func() bool {
		return tt.HasText(i18n.T("settings.memory.source", "Memory source"))
	})
	drainSettingsUpdates(ch)
	tt.Frame()
	boxes := viewCtx.CapTextBoxes()

	sourceLabel := i18n.T("settings.memory.source", "Memory source")
	sourceLeft, ok := zzOVTextX(boxes, sourceLabel)
	if !ok {
		t.Fatalf("zh source label %q not rendered; texts=%v", sourceLabel, tt.Texts())
	}

	for _, pair := range [][2]string{
		{"settings.memory.ovBaseUrl", "OpenViking URL"},
		{"settings.memory.ovAPIKey", "API Key"},
	} {
		label := i18n.T(pair[0], pair[1])
		x, ok := zzOVTextX(boxes, label)
		if !ok {
			t.Errorf("zh OV label %q (key %s) not rendered; texts=%v", label, pair[0], tt.Texts())
			continue
		}
		if d := math.Abs(float64(x - sourceLeft)); d > 3 {
			t.Errorf("zh label %q left x=%.2f, want aligned with %q x=%.2f (diff=%.2f)", label, x, sourceLabel, sourceLeft, x-sourceLeft)
		}
	}

	for _, tc := range []struct {
		key, fb string
		value   string
	}{
		{"settings.memory.ovPersonaTimeout", "Persona timeout (ms)", "800"},
		{"settings.memory.ovRecallTimeout", "Recall timeout (ms)", "3000"},
		{"settings.memory.ovRecallBudget", "Recall token budget", "1600"},
	} {
		label := i18n.T(tc.key, tc.fb)
		x, ok := zzOVTextX(boxes, label)
		if !ok {
			t.Errorf("zh numeric label %q (key %s) not rendered", label, tc.key)
		} else if d := math.Abs(float64(x - sourceLeft)); d > 3 {
			t.Errorf("zh numeric label %q left x=%.2f, want %.2f (diff=%.2f)", label, x, sourceLeft, x-sourceLeft)
		}
		rs := zzOVFieldBoxes(boxes, tc.value)
		if len(rs) == 0 {
			t.Errorf("zh numeric input %q value %s missing; fields: %s", label, tc.value, zzOVFieldSummary(boxes))
		} else if rs[0].W >= 220 {
			t.Errorf("zh numeric input for %s width=%.2f, want compact (<220)", tc.value, rs[0].W)
		}
	}

	accountLabel := i18n.T("settings.memory.ovAccount", "Account (optional)")
	if _, ok := zzOVTextX(boxes, accountLabel); !ok {
		t.Errorf("zh account label %q from i18n key not rendered; texts=%v", accountLabel, tt.Texts())
	}

	notice := ovExportExclusionNotice()
	if nx, ok := zzOVTextX(boxes, notice); !ok {
		t.Errorf("zh export notice %q not rendered", notice)
	} else if d := math.Abs(float64(nx - sourceLeft)); d > 3 {
		t.Errorf("zh export notice left x=%.2f, want card content left %.2f (diff=%.2f)", nx, sourceLeft, nx-sourceLeft)
	}
}

func TestOVLayoutAPIKeyShowsSavedValueMaskedWithEyeToggle(t *testing.T) {
	_, _, tt, viewCtx := zzOVNewView(t, "openviking", ovSettingsFakeHandler(t, "openviking", new(sync.Mutex), new([]string)))
	boxes := viewCtx.CapTextBoxes()
	rs := zzOVFieldBoxes(boxes, "ov-secret-key")
	if len(rs) == 0 {
		t.Fatalf("API Key input does not hold saved value ov-secret-key; fields: %s", zzOVFieldSummary(boxes))
	}
	if rs[0].W > 260 {
		t.Errorf("API Key input width=%.2f, want compact row control (<=260)", rs[0].W)
	}

	showLabel := i18n.T("common.showSecret", "Show")
	hideLabel := i18n.T("common.hideSecret", "Hide")
	r, ok := tt.Find(showLabel)
	if !ok {
		t.Errorf("API Key row has no %q reveal button; texts=%v", showLabel, tt.Texts())
		return
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	tt.Frame()
	if _, ok := tt.Find(hideLabel); !ok {
		t.Errorf("after clicking Show, eye button did not switch to %q", hideLabel)
	}
	r2, ok := tt.Find(hideLabel)
	if ok {
		tt.ClickAt(r2.X+r2.W/2, r2.Y+r2.H/2)
		tt.Frame()
		if _, ok := tt.Find(showLabel); !ok {
			t.Errorf("after clicking Hide, eye button did not switch back to %q", showLabel)
		}
	}
}

func TestOVLayoutRetrievalAndSummarizeKnobsStayForOpenViking(t *testing.T) {
	for _, source := range []string{"openviking", "builtin"} {
		t.Run(source, func(t *testing.T) {
			_, _, tt, _ := zzOVNewView(t, source, ovSettingsFakeHandler(t, source, new(sync.Mutex), new([]string)))
			for _, label := range []string{
				i18n.T("settings.memory.maxRetrievedMemories", "Max retrieved memories"),
				i18n.T("settings.memory.autoSummarize", "Auto summarize conversations"),
				i18n.T("settings.memory.autoRetrieve", "Auto retrieve memories"),
			} {
				if !tt.HasText(label) {
					t.Errorf("source=%s: expected row label %q to stay visible; texts=%v", source, label, tt.Texts())
				}
			}
		})
	}
}

func zzOVShotHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
			io.WriteString(w, `{"memory":{"enabled":true,"autoRetrieve":true,"autoSummarize":true,"maxRetrievedMemories":5,"source":"openviking","openviking":{"baseUrl":"http://127.0.0.1:19331","apiKey":"test-ov-key","account":"demo-account","user":"demo-user","personaTimeoutMs":800,"recallTimeoutMs":3000,"recallTokenBudget":1600}}}`)
		case r.URL.Path == "/api/settings" && r.Method == http.MethodPut:
			io.WriteString(w, `{}`)
		case r.URL.Path == "/api/memories/stats":
			io.WriteString(w, `{"total":4,"bySource":{"manual":1,"auto":1,"chat":1,"unknown":1},"byThread":{},"activity":2}`)
		case strings.HasPrefix(r.URL.Path, "/api/memories"):
			io.WriteString(w, `{"items":[{"id":"m1","content":"Project notes live in OpenViking","metadata":{"source":"manual"},"createdAt":"","updatedAt":""}],"total":1}`)
		default:
			io.WriteString(w, `{}`)
		}
	}
}

func TestOVLayoutWriteScreenshots(t *testing.T) {
	dir := os.Getenv("OV_UI_SHOT_DIR")
	if dir == "" {
		t.Skip("OV_UI_SHOT_DIR unset")
	}
	prefix := os.Getenv("OV_UI_SHOT_PREFIX")
	if prefix == "" {
		prefix = "memory-ov-after"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"en", "zh"} {
		t.Run(lang, func(t *testing.T) {
			a, ch := newUnloadedSettingsApp(t, "memory", zzOVShotHandler())
			tt := ui.NewTester(a.SettingsView, 980, 1500)
			tt.SetScale(2)
			tt.SetDark(false)
			tt.SetRendering(false)
			pumpSettingsFrames(t, tt, ch, 2*time.Second, func() bool {
				return a.sw.local != nil && a.sw.str("memory.source") == "openviking" &&
					a.sw.str("memory.openviking.apiKey") == "test-ov-key" && tt.HasText("OpenViking URL")
			})
			if a.settingsTree != nil {
				setPath(a.settingsTree, "memory.openviking.apiKey", "test-ov-key")
				setPath(a.settingsTree, "memory.openviking.baseUrl", "http://127.0.0.1:19331")
			}
			if a.sw.str("memory.openviking.apiKey") != "test-ov-key" {
				a.sw.set("memory.openviking.apiKey", "test-ov-key")
			}
			prev := i18n.Language()
			defer i18n.SetLanguage(prev)
			i18n.SetLanguage(lang)
			wantLabel := i18n.T("settings.memory.ovBaseUrl", "OpenViking URL")
			for i := 0; i < 60; i++ {
				drainSettingsUpdates(ch)
				tt.Advance(25 * time.Millisecond)
				tt.Frame()
				if i%10 == 0 {
					i18n.SetLanguage(lang)
				}
				time.Sleep(2 * time.Millisecond)
			}
			i18n.SetLanguage(lang)
			tt.SetRendering(true)
			for i := 0; i < 3; i++ {
				tt.Frame()
			}
			if i18n.Language() != lang {
				t.Fatalf("language = %q, want %q", i18n.Language(), lang)
			}
			f, err := os.Create(filepath.Join(dir, prefix+"-"+lang+".png"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := png.Encode(f, tt.Image()); err != nil {
				t.Fatal(err)
			}
			t.Logf("wrote %s (has %q: %v, size=%dx%d)", filepath.Join(dir, prefix+"-"+lang+".png"), wantLabel, tt.HasText(wantLabel), tt.Image().Bounds().Dx(), tt.Image().Bounds().Dy())
		})
	}
}
