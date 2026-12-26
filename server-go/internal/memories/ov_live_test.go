package memories

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ovRunCmd(t *testing.T, dir string, extraEnv []string, name string, args ...string) (string, int) {
	t.Helper()
	cmd := osexec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		code = -1
		if exitErr, ok := err.(*osexec.ExitError); ok {
			code = exitErr.ExitCode()
		}
	}
	if stderr.Len() > 0 {
		t.Logf("stderr from %s: %s", filepath.Base(name), redactTestKey(stderr.String(), os.Getenv("ALMA_TEST_OV_API_KEY")))
	}
	return stdout.String(), code
}

func redactTestKey(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "<redacted>")
}

func TestOVLiveHTTPAndCLIEndToEnd(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)

	s, _, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil || srvURL.Port() == "" || srvURL.Port() == "23001" || srvURL.Port() == "23011" || srvURL.Port() == "1933" {
		t.Fatalf("unsafe test HTTP server URL %q", srv.URL)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cliPath := filepath.Join(repoRoot, "bin", "alma")
	if st, err := os.Stat(cliPath); err != nil || st.IsDir() {
		t.Fatalf("bin/alma CLI not found at %s: %v", cliPath, err)
	}
	cliEnv := []string{"ALMA_API_URL=" + srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	tok := "liveov" + ovRandHex(4)
	fact := "Live CLI fact: George's favorite test rocket is Falcon-Nine-" + tok

	outAdd, code := ovRunCmd(t, repoRoot, cliEnv, "/usr/bin/node", cliPath, "memory", "add", fact)
	t.Logf("$ ALMA_API_URL=%s node bin/alma memory add %q\nexit=%d\n%s", srv.URL, fact, code, strings.TrimSpace(outAdd))
	if code != 0 || !strings.Contains(outAdd, "Memory added: ov_") {
		t.Fatalf("CLI memory add failed: exit=%d out=%s", code, outAdd)
	}
	var cliID string
	for _, f := range strings.Fields(outAdd) {
		if strings.HasPrefix(f, "ov_") {
			cliID = strings.TrimSpace(f)
			break
		}
	}
	if cliID == "" {
		t.Fatalf("CLI add output had no ov_ id: %s", outAdd)
	}
	cliURI, err := paths.DecodeAllowedMemoryID(cliID)
	if err != nil {
		t.Fatalf("CLI add returned undecodable id %q: %v", cliID, err)
	}
	cl.trackFile(cliURI)

	// Independent direct OV content/read via Python process.
	pyVerifyRead := `
import json, os, sys, urllib.request, urllib.parse, urllib.error
base = os.environ["OV_BASE"]
key = os.environ["OV_KEY"]
assert base != "http://127.0.0.1:1933" and urllib.parse.urlsplit(base).port != 1933
uri = os.environ["OV_URI"]
want = os.environ.get("OV_WANT_SUBSTR", "")
url = base + "/api/v1/content/read?" + urllib.parse.urlencode({"uri": uri, "with_meta": "true"})
req = urllib.request.Request(url, headers={"X-API-Key": key})
try:
    with urllib.request.urlopen(req, timeout=15) as r:
        body = json.loads(r.read().decode())
except urllib.error.HTTPError as e:
    if os.environ.get("OV_EXPECT_404") == "1" and e.code == 404:
        print("python direct OV content/read confirmed HTTP 404 for deleted URI")
        sys.exit(0)
    raise SystemExit(f"unexpected HTTP {e.code} reading {uri}")
if os.environ.get("OV_EXPECT_404") == "1":
    raise SystemExit(f"expected 404 but file still readable at {uri}")
text = body.get("result", "")
if not isinstance(text, str) or want not in text:
    raise SystemExit(f"content mismatch: want substring {want!r}, got {text!r}")
print(f"python direct OV content/read verified URI {uri} contains expected marker (bytes={len(text)})")
`
	runPyRead := func(uri, want string, expect404 bool) (string, int) {
		env := []string{"OV_BASE=" + rawURL, "OV_KEY=" + key, "OV_URI=" + uri, "OV_WANT_SUBSTR=" + want}
		if expect404 {
			env = append(env, "OV_EXPECT_404=1")
		}
		return ovRunCmd(t, repoRoot, env, "/usr/bin/python3", "-c", pyVerifyRead)
	}
	pyOut, pyCode := runPyRead(cliURI, tok, false)
	t.Logf("independent python OV content/read: exit=%d %s", pyCode, strings.TrimSpace(pyOut))
	if pyCode != 0 {
		t.Fatalf("independent OV verification of CLI add failed: %s", pyOut)
	}

	outList, code := ovRunCmd(t, repoRoot, cliEnv, "/usr/bin/node", cliPath, "memory", "list")
	t.Logf("$ node bin/alma memory list\nexit=%d\n%s", code, strings.TrimSpace(outList))
	if code != 0 || !strings.Contains(outList, cliID) || !strings.Contains(outList, " memories)") {
		t.Fatalf("CLI memory list incompatible: exit=%d out=%s", code, outList)
	}

	foundSearch := false
	for attempt := 0; attempt < 20; attempt++ {
		outSearch, code := ovRunCmd(t, repoRoot, cliEnv, "/usr/bin/node", cliPath, "memory", "search", "Falcon-Nine-"+tok)
		if attempt == 0 || code != 0 || strings.Contains(outSearch, cliID) {
			t.Logf("$ node bin/alma memory search Falcon-Nine-%s (attempt %d)\nexit=%d\n%s", tok, attempt+1, code, strings.TrimSpace(outSearch))
		}
		if code == 0 && strings.Contains(outSearch, cliID) {
			foundSearch = true
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !foundSearch {
		t.Fatal("CLI memory search never found CLI-added memory via OV vector search")
	}

	httpFact := "HTTP direct memory " + tok + " unique http marker"
	st, raw, addObj := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{"content": httpFact})
	if st != http.StatusCreated || addObj == nil {
		t.Fatalf("HTTP POST status=%d body=%s", st, raw)
	}
	httpID := addObj.Val("id").(string)
	httpURI, err := paths.DecodeAllowedMemoryID(httpID)
	if err != nil {
		t.Fatal(err)
	}
	cl.trackFile(httpURI)
	pyOut2, pyCode2 := runPyRead(httpURI, httpFact, false)
	t.Logf("independent python OV content/read after HTTP POST: exit=%d %s", pyCode2, strings.TrimSpace(pyOut2))
	if pyCode2 != 0 {
		t.Fatalf("HTTP POST file missing on OV: %s", pyOut2)
	}

	st, raw, _ = ovDoHTTP(t, srv, http.MethodGet, "/api/memories", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), httpID) {
		t.Fatalf("HTTP GET list missing item: %d %s", st, raw)
	}
	st, raw, _ = ovDoHTTP(t, srv, http.MethodPost, "/api/memories/search", map[string]any{"query": "HTTP direct memory " + tok, "limit": 5})
	if st != http.StatusOK || !strings.Contains(string(raw), httpID) {
		t.Fatalf("HTTP POST search missing item: %d %s", st, raw)
	}
	st, raw, putObj := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(httpID), map[string]any{"content": httpFact + " EDITED"})
	if st != http.StatusOK || putObj == nil {
		t.Fatalf("HTTP PUT status=%d body=%s", st, raw)
	}
	pyOut3, pyCode3 := runPyRead(httpURI, "EDITED", false)
	t.Logf("independent python OV content/read after HTTP PUT: exit=%d %s", pyCode3, strings.TrimSpace(pyOut3))
	if pyCode3 != 0 {
		t.Fatalf("PUT update not stored on OV: %s", pyOut3)
	}

	threadID := "live-at-" + ovRandHex(3)
	botID := "bot-live"
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }
	sid := paths.SessionID(botID, threadID)
	cl.trackSession(sid)
	msgs := []TurnMessage{
		ovTurnMsg("live-u1", "user", ovTextPart("Live session user message "+tok)),
		ovTurnMsg("live-a1", "assistant", ovTextPart("Live session assistant reply "+tok), obj("type", "reasoning", "text", "do not append reasoning")),
	}
	patch, err := s.AfterTurn(ctx, ovTurnInput(threadID, "live-a1", msgs))
	if err != nil || patch == nil {
		t.Fatalf("Live AfterTurn patch=%v err=%v", patch, err)
	}
	pySession := `
import json, os, sys, urllib.request, urllib.parse
base, key, sid = os.environ["OV_BASE"], os.environ["OV_KEY"], os.environ["OV_SID"]
assert urllib.parse.urlsplit(base).port != 1933
req = urllib.request.Request(base + "/api/v1/sessions/" + urllib.parse.quote(sid), headers={"X-API-Key": key})
with urllib.request.urlopen(req, timeout=15) as r:
    body = json.loads(r.read().decode())["result"]
tot = body.get("total_message_count")
print(f"python direct OV session total_message_count={tot} message_count={body.get('message_count')}")
assert tot == int(os.environ["OV_WANT_TOTAL"]), f"want {os.environ['OV_WANT_TOTAL']} got {tot}"
`
	outSess, codeSess := ovRunCmd(t, repoRoot, []string{"OV_BASE=" + rawURL, "OV_KEY=" + key, "OV_SID=" + sid, "OV_WANT_TOTAL=2"}, "/usr/bin/python3", "-c", pySession)
	t.Logf("independent python OV session check: exit=%d %s", codeSess, strings.TrimSpace(outSess))
	if codeSess != 0 {
		t.Fatalf("session append independent check failed: %s", outSess)
	}

	outDel, code := ovRunCmd(t, repoRoot, cliEnv, "/usr/bin/node", cliPath, "memory", "delete", cliID)
	t.Logf("$ node bin/alma memory delete %s\nexit=%d\n%s", cliID, code, strings.TrimSpace(outDel))
	if code != 0 || !strings.Contains(outDel, "Memory deleted: "+cliID) {
		t.Fatalf("CLI memory delete failed: exit=%d out=%s", code, outDel)
	}
	pyDelOut, pyDelCode := runPyRead(cliURI, "", true)
	t.Logf("independent python OV content/read after CLI delete: exit=%d %s", pyDelCode, strings.TrimSpace(pyDelOut))
	if pyDelCode != 0 {
		t.Fatalf("deleted memory still readable on OV: %s", pyDelOut)
	}

	st, _, _ = ovDoHTTP(t, srv, http.MethodDelete, "/api/memories/"+url.PathEscape(httpID), nil)
	if st != http.StatusNoContent {
		t.Fatalf("HTTP DELETE status = %d, want 204", st)
	}
	pyHttpDelOut, pyHttpDelCode := runPyRead(httpURI, "", true)
	t.Logf("independent python OV content/read after HTTP DELETE: exit=%d %s", pyHttpDelCode, strings.TrimSpace(pyHttpDelOut))
	if pyHttpDelCode != 0 {
		t.Fatalf("HTTP deleted memory still readable on OV: %s", pyHttpDelOut)
	}

	st, raw, _ = ovDoHTTP(t, srv, http.MethodDelete, "/api/memories", nil)
	if st != http.StatusBadRequest {
		t.Fatalf("HTTP DELETE clear-all status = %d body=%s, want 400", st, raw)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("Live end-to-end invoked local embedding %d times", embedCalls.Load())
	}
}
