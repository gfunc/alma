package app

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/herdr"
	"github.com/yetone/alma/desktop-native/internal/i18n"
	"github.com/yetone/alma/desktop-native/internal/theme"
)

func TestKimiAgentMarkSupport(t *testing.T) {
	if !hdsHasAgentMark("kimi") {
		t.Errorf("hdsHasAgentMark(\"kimi\") = false, want true")
	}
	for _, unknown := range []string{"", "shell", "unknown"} {
		if hdsHasAgentMark(unknown) {
			t.Errorf("hdsHasAgentMark(%q) = true, want false", unknown)
		}
	}

	const winW, winH = 80, 60
	for _, pal := range []struct {
		name string
		p    *theme.Palette
	}{{"light", theme.Light()}, {"dark", theme.Dark()}} {
		t.Run("muted-"+pal.name, func(t *testing.T) {
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Background(pal.p.Background).Padding(20).Children(func() {
					hdsAgentMarkSized(c, pal.p, "kimi", 14, true)
				})
			}, winW, winH)
			tt.Frame()
			if painted, _ := hdcBoxHasInk(tt.Image(), winW, winH, ui.Rect{X: 20, Y: 20, W: 14, H: 14}, pal.p.Background); !painted {
				t.Fatalf("muted kimi mark painted no pixels in 14x14 slot")
			}
		})
	}
}

func TestKimiCodingAgentsSettingMark(t *testing.T) {
	prev := i18n.Language()
	i18n.SetLanguage("en")
	t.Cleanup(func() { i18n.SetLanguage(prev) })
	t.Setenv("ALMA_NATIVE_PREFS", filepath.Join(t.TempDir(), "prefs.json"))

	st := herdr.State{Installed: []herdr.AgentKind{"claude", "codex", "kimi", "opencode"}}
	lines := hdsAgentsLines(st)
	if len(lines) != 4 {
		t.Fatalf("hdsAgentsLines = %d lines, want 4 (claude, codex, kimi, opencode)", len(lines))
	}
	busy := func(herdr.AgentKind) bool { return false }
	install := func(herdr.AgentKind) {}

	const (
		winW    = 560
		winH    = 220
		markBox = 14
		rowGap  = 8.125
	)
	shotsDir := os.Getenv("ALMA_KIMI_MARK_SHOT_DIR")

	slotLeftOf := func(title ui.Rect) ui.Rect {
		return ui.Rect{
			X: title.X - rowGap - markBox + 1,
			Y: title.Y + title.H/2 - (markBox-2)/2,
			W: markBox - 2,
			H: markBox - 2,
		}
	}

	for _, pal := range []struct {
		name string
		p    *theme.Palette
	}{{"light", theme.Light()}, {"dark", theme.Dark()}} {
		t.Run(pal.name, func(t *testing.T) {
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Background(pal.p.Background).Padding(13).Children(func() {
					ui.Column(c).Width(420).Children(func() {
						hdsAgentsList(c, pal.p, lines, busy, install)
					})
				})
			}, winW, winH)
			tt.Frame()
			tt.Advance(100 * time.Millisecond)
			tt.Frame()

			kimiTitle, ok := tt.Find("Kimi Code")
			if !ok {
				t.Fatalf("missing 'Kimi Code' label; texts=%q", tt.Texts())
			}
			claudeTitle, ok := tt.Find("Claude Code")
			if !ok {
				t.Fatalf("missing 'Claude Code' label; texts=%q", tt.Texts())
			}
			codexTitle, ok := tt.Find("Codex")
			if !ok {
				t.Fatalf("missing 'Codex' label; texts=%q", tt.Texts())
			}

			if d := kimiTitle.X - claudeTitle.X; d < -1 || d > 1 {
				t.Errorf("Kimi Code title X = %.2f, Claude Code title X = %.2f; labels must align", kimiTitle.X, claudeTitle.X)
			}
			if d := kimiTitle.X - codexTitle.X; d < -1 || d > 1 {
				t.Errorf("Kimi Code title X = %.2f, Codex title X = %.2f; labels must align", kimiTitle.X, codexTitle.X)
			}

			claudeSlot := slotLeftOf(claudeTitle)
			if painted, _ := hdcBoxHasInk(tt.Image(), winW, winH, claudeSlot, pal.p.Background); !painted {
				t.Fatalf("control check failed: Claude Code mark slot %+v has no pixels", claudeSlot)
			}

			kimiSlot := slotLeftOf(kimiTitle)
			painted, chroma := hdcBoxHasInk(tt.Image(), winW, winH, kimiSlot, pal.p.Background)
			if !painted {
				t.Errorf("%s: no Kimi logo pixels painted in icon slot %+v left of 'Kimi Code' %+v", pal.name, kimiSlot, kimiTitle)
			}
			if chroma < 30 {
				t.Errorf("%s: Kimi icon slot chroma = %d, want >= 30 for the #1783FF brand dot", pal.name, chroma)
			}

			if shotsDir != "" {
				if err := os.MkdirAll(shotsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				f, err := os.Create(filepath.Join(shotsDir, "kimi-coding-agents-"+pal.name+".png"))
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := png.Encode(f, tt.Image()); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
