package openviking_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/openviking"
)

func TestLiveStatFileAndSessionInfo(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	slug := "statprobe-" + time.Now().Format("150405.000000000")
	uri := "viking://user/" + id.UserID + "/memories/alma-explicit/" + slug + ".md"
	t.Cleanup(func() {
		_ = c.DeleteFile(context.Background(), uri, false)
	})
	if _, err := c.WriteFile(ctx, uri, "stat probe body", "replace", nil, true, nil); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	st, ok, err := c.StatFile(ctx, uri)
	if err != nil || !ok {
		t.Fatalf("StatFile file: ok=%v err=%v", ok, err)
	}
	if st.IsDir || st.URI != uri || st.Size == 0 || st.TimestampVersion <= 0 {
		t.Fatalf("unexpected file stat: %+v", st)
	}
	dirSt, ok, err := c.StatFile(ctx, "viking://user/"+id.UserID+"/memories/alma-explicit")
	if err != nil || !ok || !dirSt.IsDir {
		t.Fatalf("StatFile dir: ok=%v dir=%v err=%v", ok, dirSt.IsDir, err)
	}
	_, ok, err = c.StatFile(ctx, uri+".missing")
	if err != nil || ok {
		t.Fatalf("StatFile missing: ok=%v err=%v, want found=false err=nil", ok, err)
	}

	sid := "stat-session-" + time.Now().Format("150405.000000000")
	t.Cleanup(func() {
		st, _ := rawCall(t, http.MethodDelete, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
		if st != http.StatusOK {
			t.Errorf("cleanup session status %d", st)
		}
	})
	if err := c.EnsureSessionPolicy(ctx, sid, nil); err != nil {
		t.Fatalf("EnsureSessionPolicy: %v", err)
	}
	if err := c.AppendSessionMessages(ctx, sid, []openviking.Message{{Role: "user", Content: "one"}, {Role: "assistant", Content: "two"}}); err != nil {
		t.Fatalf("AppendSessionMessages: %v", err)
	}
	info, ok, err := c.SessionInfo(ctx, sid)
	if err != nil || !ok {
		t.Fatalf("SessionInfo: ok=%v err=%v", ok, err)
	}
	if info.MessageCount != 2 || info.TotalMessageCount != 2 {
		t.Fatalf("SessionInfo counts: %+v, want message_count=2 total=2", info)
	}
	_, ok, err = c.SessionInfo(ctx, sid+"-missing")
	if err != nil || ok {
		t.Fatalf("SessionInfo missing: ok=%v err=%v, want found=false err=nil", ok, err)
	}
}
