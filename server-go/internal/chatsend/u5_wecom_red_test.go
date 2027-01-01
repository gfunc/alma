package chatsend

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/routetest"
)

func u5ChatDB(t *testing.T, mappings [][2]string) *sql.DB {
	t.Helper()
	db := routetest.DB(t, `CREATE TABLE channel_mappings (external_chat_id TEXT, platform TEXT, is_active INTEGER)`)
	for _, m := range mappings {
		if _, err := db.Exec(`INSERT INTO channel_mappings (external_chat_id, platform, is_active) VALUES (?, ?, 1)`, m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestU5WecomPlatformMappingReturnsWecom(t *testing.T) {
	db := u5ChatDB(t, [][2]string{{"A205820", "wecom"}})
	if got := Platform(context.Background(), db, "A205820"); got != "wecom" {
		t.Fatalf("Platform for wecom mapping = %q, want wecom (not telegram fallback)", got)
	}
}

func TestU5ChatsendExplicitWecomOverridesMappingAndSendsStringChatID(t *testing.T) {
	db := u5ChatDB(t, [][2]string{{"A205820", "telegram"}})
	var sent []*jsonx.Object
	fallbackCalls := 0
	reg := router.New("")
	svc := &Service{
		DB: func() *sql.DB { return db },
		Wecom: func(_ context.Context, req *jsonx.Object) (*jsonx.Object, bool) {
			sent = append(sent, req)
			o := jsonx.NewObject()
			o.Set("sent", true)
			return o, true
		},
		Send: func(_ context.Context, req *jsonx.Object) (*jsonx.Object, error) {
			fallbackCalls++
			o := jsonx.NewObject()
			o.Set("sent", true)
			return o, nil
		},
		NodeUp: func() bool { return true },
	}
	svc.Register(reg)

	cases := []struct {
		path, body, kind string
	}{
		{"/api/chat/A205820/send-text", `{"text":"hi there","platform":"wecom"}`, "text"},
		{"/api/chat/A205820/send-document", `{"filePath":"/tmp/u5-doc.pdf","caption":"doc cap","platform":"wecom"}`, "document"},
		{"/api/chat/A205820/send-photo", `{"filePath":"/tmp/u5-pic.png","caption":"pic cap","platform":"wecom"}`, "photo"},
		{"/api/chat/A205820/send-video", `{"filePath":"/tmp/u5-vid.mp4","caption":"vid cap","platform":"wecom"}`, "video"},
	}
	for _, tc := range cases {
		sent = nil
		w, err := routetest.Do(t, reg, "POST", tc.path, tc.body)
		if err != nil {
			t.Fatalf("%s handler error: %v", tc.path, err)
		}
		if w.Code != 200 {
			t.Errorf("%s with platform=wecom on telegram-mapped A205820 returned HTTP %d body=%s, want 200 via WeCom send", tc.path, w.Code, strings.TrimSpace(w.Body.String()))
			continue
		}
		if len(sent) != 1 {
			t.Errorf("%s expected exactly 1 downstream send call, got %d", tc.path, len(sent))
			continue
		}
		got := sent[0]
		if got.Val("platform") != "wecom" {
			t.Errorf("%s downstream platform = %v, want wecom", tc.path, got.Val("platform"))
		}
		if cid, ok := got.Val("chatId").(string); !ok || cid != "A205820" {
			t.Errorf("%s downstream chatId = %#v (%T), want exact string A205820", tc.path, got.Val("chatId"), got.Val("chatId"))
		}
		if got.Val("kind") != tc.kind {
			t.Errorf("%s downstream kind = %v, want %s", tc.path, got.Val("kind"), tc.kind)
		}
		if (tc.kind == "document" || tc.kind == "photo" || tc.kind == "video") && got.Val("caption") == nil {
			t.Errorf("%s expected caption forwarded once, got nil", tc.path)
		}
	}
	if fallbackCalls != 0 {
		t.Errorf("wecom sends fell through to Node/Telegram Send %d times, want 0", fallbackCalls)
	}
}

func TestU5ChatsendMappingWecomWithoutExplicitPlatformUsesWecom(t *testing.T) {
	db := u5ChatDB(t, [][2]string{{"A205820", "wecom"}})
	var sent []*jsonx.Object
	reg := router.New("")
	svc := &Service{
		DB: func() *sql.DB { return db },
		Wecom: func(_ context.Context, req *jsonx.Object) (*jsonx.Object, bool) {
			sent = append(sent, req)
			o := jsonx.NewObject()
			o.Set("sent", true)
			return o, true
		},
		Send: func(_ context.Context, req *jsonx.Object) (*jsonx.Object, error) {
			t.Errorf("wecom send fell through to Node/Telegram Send: %s", jsonx.MarshalString(req))
			return nil, nil
		},
		NodeUp: func() bool { return true },
	}
	svc.Register(reg)
	for _, tc := range [][2]string{
		{"/api/chat/A205820/send-text", `{"text":"mapping text"}`},
		{"/api/chat/A205820/send-document", `{"filePath":"/tmp/u5-map.pdf","caption":"map cap"}`},
	} {
		sent = nil
		w, err := routetest.Do(t, reg, "POST", tc[0], tc[1])
		if err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || len(sent) != 1 || sent[0].Val("platform") != "wecom" {
			t.Errorf("%s from wecom mapping without explicit platform got HTTP %d body=%s sends=%d, want wecom send", tc[0], w.Code, strings.TrimSpace(w.Body.String()), len(sent))
		}
	}
}

func TestU5ChatsendOtherPlatformsUnchanged(t *testing.T) {
	db := u5ChatDB(t, [][2]string{{"cidABC", "dingtalk"}, {"wx@im.wechat", "weixin"}, {"-100123", "telegram"}})
	if got := Platform(context.Background(), db, "cidABC"); got != "dingtalk" {
		t.Errorf("dingtalk mapping platform = %q", got)
	}
	if got := Platform(context.Background(), db, "wx@im.wechat"); got != "weixin" {
		t.Errorf("weixin mapping platform = %q", got)
	}
	reg := router.New("")
	svc := &Service{
		DB: func() *sql.DB { return db },
		Send: func(_ context.Context, req *jsonx.Object) (*jsonx.Object, error) {
			o := jsonx.NewObject()
			o.Set("sent", true)
			return o, nil
		},
		NodeUp: func() bool { return true },
	}
	svc.Register(reg)
	w, err := routetest.Do(t, reg, "POST", "/api/chat/-100123/send-text", `{"text":"tg hi","platform":"telegram"}`)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 {
		t.Errorf("telegram send-text regression: HTTP %d %s", w.Code, w.Body.String())
	}
}
