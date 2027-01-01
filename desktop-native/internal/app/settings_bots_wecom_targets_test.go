package app

import (
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/yetone/alma/desktop-native/internal/i18n"
)

func TestBotsWeComTargetMenuBindsSession(t *testing.T) {
	var mu sync.Mutex
	boundJSON := "[]"
	type postCall struct {
		method, path, raw string
		body              map[string]any
	}
	var posts []postCall

	sh := newSettingsHarnessWith(t, "bots", 2400, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/bots":
			mu.Lock()
			ch := boundJSON
			mu.Unlock()
			w.Write([]byte(`{"bots":[{"id":"mira","slug":"mira","name":"Mira","enabled":true,"dmThreadId":"dm_mira","channels":` + ch + `}],"proposals":[]}`))
			return true
		case r.Method == http.MethodGet && r.URL.Path == "/api/groups/targets":
			w.Write([]byte(`{"targets":[{"targetKind":"external_group","platform":"wecom","targetId":"A205820","targetName":"WeCom · A205820","threadId":"th_1"}],"memberships":[],"bindings":[]}`))
			return true
		case strings.HasSuffix(r.URL.Path, "/channels"):
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			if r.Method == http.MethodPost {
				m := map[string]any{}
				_ = json.Unmarshal(body, &m)
				posts = append(posts, postCall{method: r.Method, path: r.URL.Path, raw: string(body), body: m})
				boundJSON = `[{"platform":"wecom","chatId":"A205820","name":"WeCom · A205820"}]`
			}
			ch := boundJSON
			mu.Unlock()
			w.Write([]byte(`{"id":"mira","slug":"mira","name":"Mira","enabled":true,"dmThreadId":"dm_mira","channels":` + ch + `}`))
			return true
		}
		return false
	})
	sh.a.botsRefresh()
	sh.frames(40)

	hint := i18n.T("settings.bots.channelsHint", "")
	if !strings.Contains(hint, "WeCom") {
		t.Errorf("en channelsHint = %q, want it to name WeCom", hint)
	}
	if !sh.tt.HasText(hint) {
		t.Errorf("channels hint %q not rendered on the page", hint)
	}

	menu := func(button string) []string {
		t.Helper()
		sh.click(t, button)
		sh.frames(2)
		return sh.tt.Menu()
	}
	const enItem = "[WeCom] WeCom · A205820"
	enMenu := menu("Add a chat")
	if !slices.Contains(enMenu, enItem) {
		t.Errorf("Add a chat menu = %q, want it to contain %q", enMenu, enItem)
	}
	shotBotsWeComOpenMenu(t, sh.tt, "Add a chat", "bots-wecom-add-chat-en")
	sh.tt.CloseMenu()
	sh.frames(2)

	i18n.SetLanguage("zh-CN")
	sh.frames(4)
	zhHint := i18n.T("settings.bots.channelsHint", "")
	if !strings.Contains(zhHint, "企业微信") {
		t.Errorf("zh channelsHint = %q, want it to name 企业微信", zhHint)
	}
	const zhItem = "[企业微信] WeCom · A205820"
	zhMenu := menu("添加会话")
	if !slices.Contains(zhMenu, zhItem) {
		t.Errorf("zh 添加会话 menu = %q, want it to contain %q", zhMenu, zhItem)
	}
	shotBotsWeComOpenMenu(t, sh.tt, "添加会话", "bots-wecom-add-chat-zh")

	if err := sh.tt.ChooseMenuItem(zhItem); err != nil {
		t.Errorf("choose %q from 添加会话: %v", zhItem, err)
		sh.tt.CloseMenu()
	}
	sh.frames(40)

	mu.Lock()
	gotPosts := slices.Clone(posts)
	mu.Unlock()
	if len(gotPosts) != 1 {
		t.Fatalf("channel POST calls = %d (%+v), want exactly 1 POST to /api/bots/mira/channels", len(gotPosts), gotPosts)
	}
	call := gotPosts[0]
	if call.method != http.MethodPost || call.path != "/api/bots/mira/channels" ||
		call.body["platform"] != "wecom" || call.body["chatId"] != "A205820" || call.body["name"] != "WeCom · A205820" {
		t.Fatalf("bind request = %s %s body %s, want POST /api/bots/mira/channels with platform=wecom chatId=A205820 name=WeCom · A205820",
			call.method, call.path, call.raw)
	}
	if !sh.tt.HasText("WeCom · A205820") {
		t.Errorf("bound WeCom chat row not shown after binding: %q", sh.tt.Texts())
	}
	artThumbShot(t, sh.tt, "bots-wecom-bound-zh")
}

// Headless popup menus live in the platform menu handle rather than the
// window scene, so draw the live menu items on a card over tt.Image().
func shotBotsWeComOpenMenu(t *testing.T, tt *ui.Tester, button, name string) {
	dir := os.Getenv("ALMA_SETTINGS_SHOTS")
	if dir == "" {
		return
	}
	t.Helper()
	items := tt.Menu()
	if len(items) == 0 {
		t.Fatalf("no open menu to screenshot for %s", name)
	}
	r, ok := tt.Find(button)
	if !ok {
		t.Fatalf("button %q not found for screenshot", button)
	}

	base := tt.Image()
	dst := image.NewRGBA(base.Bounds())
	copy(dst.Pix, base.Pix)
	fill := func(rect image.Rectangle, c color.RGBA) {
		draw.Draw(dst, rect, &image.Uniform{C: c}, image.Point{}, draw.Src)
	}

	const rowH = 34
	menuW := 320
	cardX := int(r.X)
	cardY := int(r.Y+r.H) + 4
	if maxX := dst.Bounds().Dx() - menuW - 8; cardX > maxX {
		cardX = maxX
	}
	if maxY := dst.Bounds().Dy() - len(items)*rowH - 16; cardY > maxY {
		cardY = maxY
	}
	cardH := len(items)*rowH + 8
	fill(image.Rect(cardX-1, cardY-1, cardX+menuW+1, cardY+cardH+1), color.RGBA{R: 0xd4, G: 0xd4, B: 0xd8, A: 0xff})
	fill(image.Rect(cardX, cardY, cardX+menuW, cardY+cardH), color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff})

	y := cardY + 4
	for _, label := range items {
		if label == "-" {
			fill(image.Rect(cardX+8, y+rowH/2, cardX+menuW-8, y+rowH/2+1), color.RGBA{R: 0xe4, G: 0xe4, B: 0xe7, A: 0xff})
		} else {
			row := ui.Render(func(c *ui.Context) {
				ui.Text(c, label).FontSize(14).FixedLineHeight(28).TextColor(ui.Hex("#18181b"))
			}, menuW-24, rowH, 1)
			draw.Draw(dst, image.Rect(cardX+12, y, cardX+menuW-12, y+rowH), row, image.Point{}, draw.Over)
		}
		y += rowH
	}

	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, dst); err != nil {
		t.Fatal(err)
	}
}
