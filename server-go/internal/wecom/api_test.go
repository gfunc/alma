package wecom_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/routetest"
	"github.com/yetone/alma/server-go/internal/schema"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/wecom"
)

// storeSettings is the settings the service reads, changeable by a test.
type storeSettings struct {
	mu sync.Mutex
	s  string
}

func (st *storeSettings) get(context.Context) (*jsonx.Object, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := jsonx.Parse([]byte(st.s))
	if err != nil {
		return nil, err
	}
	o, _ := jsonx.AsObject(v)
	return o, nil
}

func (st *storeSettings) set(section string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.s = `{"wecom":` + section + `}`
}

func section(over map[string]any) string {
	m := map[string]any{"enabled": true, "botId": "bot-black-box", "secret": "black-box-secret-value",
		"defaultModel": "m", "allowlistOnly": true, "allowedUserIds": []string{"A205820"}, "allowedChatIds": []string{},
		"ownerId": "A205820", "mentionOnly": true}
	for k, v := range over {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func waitState(t *testing.T, s *wecom.Service, want wecom.State) wecom.Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := s.Status(); got.State == want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, want %s", s.Status().State, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), store.DBFile)
	if _, err := schema.Migrate(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestServiceRestsStoppedUntilEnabled(t *testing.T) {
	fc := wecom.NewFakeClock()
	g := wecom.NewFakeGateway(t, fc)
	th := wecom.NewFakeThreads(t)
	st := &storeSettings{s: `{"wecom":{"enabled":false}}`}
	ctx := context.Background()
	s := wecom.New(wecom.Config{
		DB:       func() *sql.DB { return testDB(t) },
		Settings: st.get,
		DataDir:  t.TempDir(),
		WSURL:    func() string { return th.URL },
		Now:      time.Now,
		BotWSURL: g.URL,
	})
	t.Cleanup(func() { _ = s.Close(ctx) })

	if got := s.Status(); got.State != wecom.StateStopped || got.LastError != "" || got.ConnectedAt != nil {
		t.Fatalf("a new service reports %+v, want a clean stopped", got)
	}
	if err := s.ApplySettings(ctx); err != nil {
		t.Fatalf("ApplySettings with the bot disabled: %v", err)
	}
	if got := s.Status(); got.State != wecom.StateStopped {
		t.Fatalf("state = %s with the bot disabled, want stopped", got.State)
	}
	if err := s.SendText(ctx, "A205820", "hi"); err == nil {
		t.Fatal("SendText on a stopped bot succeeded")
	}
	if d, _, _ := g.Stats(); d != 0 {
		t.Fatalf("%d dials with the bot disabled", d)
	}

	st.set(section(nil))
	if err := s.ApplySettings(ctx); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	got := waitState(t, s, wecom.StateConnected)
	if got.ConnectedAt == nil || got.LastError != "" {
		t.Fatalf("connected status = %+v", got)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitState(t, s, wecom.StateStopped)
}

func TestRoutesServeStatusReconnectAndSend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fc := wecom.NewFakeClock()
	g := wecom.NewFakeGateway(t, fc)
	th := wecom.NewFakeThreads(t)
	st := &storeSettings{s: `{"wecom":` + section(nil) + `}`}
	ctx := context.Background()
	s := wecom.New(wecom.Config{
		DB:       func() *sql.DB { return testDB(t) },
		Settings: st.get,
		DataDir:  t.TempDir(),
		WSURL:    func() string { return th.URL },
		Now:      time.Now,
		BotWSURL: g.URL,
	})
	t.Cleanup(func() { _ = s.Close(ctx) })
	reg := router.New("all")
	s.Register(reg)

	// Stopped: the status says so, with the JSON names a page reads.
	v := routetest.Obj(t, reg, "GET", "/api/wecom/status", "", 200)
	if v.Val("state") != "stopped" || v.Val("lastError") != "" || v.Has("connectedAt") && v.Val("connectedAt") != nil {
		t.Fatalf("status = %s", v.String())
	}
	routetest.Want(t, reg, "POST", "/api/wecom/chats/A205820/send", `{"text":"hi"}`, 400)

	if err := s.ApplySettings(ctx); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	waitState(t, s, wecom.StateConnected)
	v = routetest.Obj(t, reg, "GET", "/api/wecom/status", "", 200)
	if v.Val("state") != "connected" || v.Val("connectedAt") == nil {
		t.Fatalf("status = %s", v.String())
	}

	// A send of its own, and a file with its caption.
	routetest.Want(t, reg, "POST", "/api/wecom/chats/A205820/send", `{"text":"ping"}`, 200)
	sends := g.WaitFrames(t, "aibot_send_msg", 1)
	if sends[0].Body()["chatid"] != "A205820" {
		t.Fatalf("send = %s", sends[0].Raw)
	}
	p := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(p, []byte("hello file"), 0o644); err != nil {
		t.Fatal(err)
	}
	routetest.Want(t, reg, "POST", "/api/wecom/chats/A205820/send", `{"filePath":`+jsonString(p)+`,"caption":"see attached"}`, 200)
	g.WaitFrames(t, "aibot_upload_media_finish", 1)
	if n := g.Count("aibot_send_msg"); n != 3 {
		t.Fatalf("%d sends, want the text, the caption and the media", n)
	}

	// Replaced by another connection: reconnect is the way back.
	g.Kick(t)
	waitState(t, s, wecom.StateReplaced)
	v = routetest.Obj(t, reg, "GET", "/api/wecom/status", "", 200)
	if v.Val("state") != "replaced" || !strings.Contains(jsonx.ToString(v.Val("lastError")), "replaced") {
		t.Fatalf("status = %s", v.String())
	}
	routetest.Want(t, reg, "POST", "/api/wecom/reconnect", "", 200)
	waitState(t, s, wecom.StateConnected)
	if d, a, m := g.Stats(); d != 2 || a != 1 || m != 1 {
		t.Fatalf("dials %d, authenticated %d, most at once %d; want 2, 1, 1", d, a, m)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestStatusMarshalsWithTheNamesAPageReads(t *testing.T) {
	at := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	b, err := json.Marshal(wecom.Status{State: wecom.StateReplaced, LastError: "taken over", ConnectedAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"state":"replaced"`, `"lastError":"taken over"`, `"connectedAt":"2026-12-26T01:02:03Z"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("status JSON %s lacks %s", b, want)
		}
	}
	b, _ = json.Marshal(wecom.Status{})
	if !strings.Contains(string(b), `"connectedAt":null`) {
		t.Errorf("a zero status is %s, want a null connectedAt", b)
	}
}

func TestReadSettingsTakesTheSectionOrTheWholeSettings(t *testing.T) {
	full := `{"wecom":{"enabled":true,"botId":"b","secret":" s ","defaultModel":"m","allowlistOnly":false,
		"allowedUserIds":["A205820"," u2 "],"allowedChatIds":"g1, g2","ownerId":"A205820","mentionOnly":false},
		"chat":{"defaultModel":"x"}}`
	only := `{"enabled":true,"botId":"b","secret":" s ","defaultModel":"m","allowlistOnly":false,
		"allowedUserIds":["A205820"," u2 "],"allowedChatIds":"g1, g2","ownerId":"A205820","mentionOnly":false}`
	for name, in := range map[string]*jsonx.Object{"the settings": parse(t, full), "the section": parse(t, only)} {
		got := wecom.ReadSettings(in)
		want := wecom.Settings{Enabled: true, BotID: "b", BotSecret: "s", DefaultModel: "m", AllowlistOnly: false,
			AllowedUserIDs: []string{"A205820", "u2"}, AllowedChatIDs: []string{"g1", "g2"}, OwnerID: "A205820", MentionOnly: false}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ReadSettings from %s = %+v, want %+v", name, got, want)
		}
	}
	// Off is what a saved section says; missing says on, for the two guards.
	on := wecom.ReadSettings(parse(t, `{"wecom":{"enabled":true,"botId":"b","secret":"s"}}`))
	if !on.AllowlistOnly || !on.MentionOnly {
		t.Errorf("the guards default to %+v, want both on", on)
	}
	if got := wecom.ReadSettings(parse(t, `{"wecom":{"mentionOnly":false}}`)); got.MentionOnly || !got.AllowlistOnly {
		t.Errorf("mentionOnly false = %+v", got)
	}
	// No section, a null one, or nothing at all: nothing is on.
	for _, in := range []string{`{}`, `{"wecom":null}`, `{"dingtalk":{"enabled":true}}`} {
		if got := wecom.ReadSettings(parse(t, in)); got.Enabled || got.BotID != "" {
			t.Errorf("ReadSettings(%s) = %+v, want it off", in, got)
		}
	}
	if got := wecom.ReadSettings(nil); got.Enabled {
		t.Errorf("ReadSettings(nil) = %+v", got)
	}
}

func parse(t *testing.T, s string) *jsonx.Object {
	t.Helper()
	v, err := jsonx.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	o, _ := jsonx.AsObject(v)
	return o
}
