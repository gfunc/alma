package memories

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/router"
)

func TestU1FixLiveHTTPCLIAndIsolation(t *testing.T) {
	cA, rawA, keyA, pathsA := liveOVTestEnv(t)
	cB, rawB, keyB, pathsB := liveOVTestEnvB(t)
	_, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cliPath := filepath.Join(repoRoot, "bin", "alma")
	if st, err := os.Stat(cliPath); err != nil || st.IsDir() {
		t.Fatalf("bin/alma missing at %s: %v", cliPath, err)
	}
	if st, err := os.Stat("/usr/bin/node"); err != nil || st.IsDir() {
		t.Fatalf("/usr/bin/node missing: %v", err)
	}
	homeDir, _ := os.UserHomeDir()

	runProc := func(name string, args []string, kv map[string]string) (string, int) {
		env := []string{"PATH=/usr/bin:/bin", "HOME=" + homeDir}
		for k, v := range kv {
			env = append(env, k+"="+v)
		}
		cmd := osexec.Command(name, args...)
		cmd.Dir = repoRoot
		cmd.Env = env
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			code = -1
			if ee, ok := err.(*osexec.ExitError); ok {
				code = ee.ExitCode()
			}
		}
		combined := strings.TrimSpace(out.String())
		if errBuf.Len() > 0 {
			combined += "\n[stderr] " + strings.TrimSpace(errBuf.String())
		}
		return combined, code
	}

	runCLI := func(kv map[string]string, args ...string) (string, int) {
		full := append([]string{cliPath}, args...)
		return runProc("/usr/bin/node", full, kv)
	}
	runPy := func(script string, kv map[string]string) (string, int) {
		return runProc("/usr/bin/python3", []string{"-c", script}, kv)
	}

	urisA := &uriTracker{t: t, c: cA}
	urisB := &uriTracker{t: t, c: cB}

	auditState := &liveAuditState{}

	t.Cleanup(func() {
		urisA.mu.Lock()
		aU := append([]string(nil), urisA.uris...)
		urisA.mu.Unlock()
		urisB.mu.Lock()
		bU := append([]string(nil), urisB.uris...)
		urisB.mu.Unlock()
		auditState.mu.Lock()
		aSess := append([]string(nil), auditState.aSessions...)
		bSess := append([]string(nil), auditState.bSessions...)
		auditState.mu.Unlock()

		script := `
import json, os, sys, urllib.request, urllib.parse, urllib.error
def status_of(url, key, method="GET"):
    r = urllib.request.Request(url, method=method, headers={"X-API-Key": key})
    try:
        with urllib.request.urlopen(r, timeout=15) as resp:
            resp.read()
            return resp.status
    except urllib.error.HTTPError as e:
        e.read()
        return e.code

a_base, a_key, b_base, b_key = os.environ["A_BASE"], os.environ["A_KEY"], os.environ["B_BASE"], os.environ["B_KEY"]
assert urllib.parse.urlsplit(a_base).port != 1933 and urllib.parse.urlsplit(b_base).port != 1933
a_uris = json.loads(os.environ["A_URIS"])
b_uris = json.loads(os.environ["B_URIS"])
a_sess = json.loads(os.environ["A_SESS"])
b_sess = json.loads(os.environ["B_SESS"])
leftover = []
for base, key, uris, sess in [(a_base, a_key, a_uris, a_sess), (b_base, b_key, b_uris, b_sess)]:
    for u in uris:
        st = status_of(base + "/api/v1/fs/stat?uri=" + urllib.parse.quote(u, safe=""), key)
        if st != 404:
            leftover.append({"uri": u, "status": st})
    for sid in sess:
        st = status_of(base + "/api/v1/sessions/" + urllib.parse.quote(sid, safe=""), key)
        if st != 404:
            leftover.append({"session": sid, "status": st})
        duri = "viking://user/" + os.environ["USER_ID"] + "/sessions/" + sid
        st2 = status_of(base + "/api/v1/fs/stat?uri=" + urllib.parse.quote(duri, safe=""), key)
        if st2 != 404:
            leftover.append({"session_agfs": duri, "status": st2})
print("LIVE_RESIDUE_AUDIT leftover_count=" + str(len(leftover)) + " files_checked=" + str(len(a_uris)+len(b_uris)) + " sessions_checked=" + str(len(a_sess)+len(b_sess)))
if leftover:
    print(json.dumps(leftover[:10]))
    sys.exit(1)
`
		out, code := runPy(script, map[string]string{
			"A_BASE": rawA, "A_KEY": keyA, "B_BASE": rawB, "B_KEY": keyB,
			"A_URIS": jsonxList(aU), "B_URIS": jsonxList(bU), "A_SESS": jsonxList(aSess), "B_SESS": jsonxList(bSess),
			"USER_ID": pathsA.UserID,
		})
		t.Logf("independent post-cleanup audit: exit=%d %s", code, out)
		if code != 0 {
			t.Errorf("live residue audit failed: %s", out)
		}
	})

	regTrackSession := func(which string, sid string) {
		if which == "A" {
			auditState.mu.Lock()
			auditState.aSessions = append(auditState.aSessions, sid)
			auditState.mu.Unlock()
			trackOVCleanSession(t, cA, rawA, keyA, pathsA.UserID, sid)
		} else {
			auditState.mu.Lock()
			auditState.bSessions = append(auditState.bSessions, sid)
			auditState.mu.Unlock()
			trackOVCleanSession(t, cB, rawB, keyB, pathsB.UserID, sid)
		}
	}

	var failA atomic.Bool
	proxyA := newOVForwardProxy(t, rawA, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if failA.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batch") {
			ovWriteBlock502(w, "LIVE_A_DOWN")
			return true
		}
		return false
	})

	s, db, reg, embedCalls, _ := ovNewTestService(t, proxyA.srv.URL, keyA, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	bots := map[string]string{"thrBotLiveA": "botLiveA", "thrBotLiveB": "botLiveB", "threadIncLive": "bot-inc-live", "threadCrossLive": "bot-cross-live"}
	s.ThreadBot = func(_ context.Context, tid string) (string, string) { return bots[tid], "" }

	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()
	su, err := url.Parse(srv.URL)
	if err != nil || su.Port() == "" || su.Port() == "23001" || su.Port() == "23011" || su.Port() == "1933" {
		t.Fatalf("unsafe ephemeral HTTP test URL %q", srv.URL)
	}
	t.Logf("LIVE_HTTP_SERVER url=%s node=%s", srv.URL, "/usr/bin/node")

	liveTok := "livetok" + ovRandHex(4)
	exec(t, db, `INSERT INTO workspaces (id, name, is_temporary, is_session, is_worktree, parent_workspace_id) VALUES
		('projLive', 'LiveProjectAlpha', 0, 0, 0, NULL), ('projLiveOther', 'LiveProjectBeta', 0, 0, 0, NULL)`)
	ovInsertThreadRow(t, db, "thrProjLive1", false, "projLive")
	ovInsertThreadRow(t, db, "thrProjLive2", false, "projLiveOther")
	ovInsertThreadRow(t, db, "thrBotLiveA", false, "")
	ovInsertThreadRow(t, db, "thrBotLiveB", false, "")
	exec(t, db, `INSERT INTO memories (id, content, metadata, thread_id, message_id, created_at, updated_at, user_id) VALUES ('local-live-sentinel', 'LOCAL_LIVE_SECRET_BODY', '{"source":"manual"}', NULL, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', NULL)`)

	pyReadScript := `
import json, os, sys, urllib.request, urllib.parse, urllib.error
base, key, uri = os.environ["OV_BASE"], os.environ["OV_KEY"], os.environ["OV_URI"]
assert urllib.parse.urlsplit(base).port != 1933
url = base + "/api/v1/content/read?uri=" + urllib.parse.quote(uri, safe="") + "&with_meta=true"
r = urllib.request.Request(url, headers={"X-API-Key": key})
try:
    with urllib.request.urlopen(r, timeout=15) as resp:
        body = json.loads(resp.read().decode())
except urllib.error.HTTPError as e:
    if os.environ.get("WANT_MISSING") == "1" and e.code == 404:
        print("PY_READ_404_OK uri_suffix=" + uri[-12:])
        sys.exit(0)
    sys.exit(f"unexpected HTTP {e.code} for {uri}")
if os.environ.get("WANT_MISSING") == "1":
    sys.exit("expected 404 but file exists")
text = body.get("result", "")
want = os.environ.get("WANT", "")
if want and want not in text:
    sys.exit(f"missing expected text {want!r} in OV content")
print(f"PY_READ_OK bytes={len(text)} uri_suffix={uri[-12:]}")
`
	runPyRead := func(uri, want string, missing bool) (string, int) {
		kv := map[string]string{"OV_BASE": rawA, "OV_KEY": keyA, "OV_URI": uri, "WANT": want}
		if missing {
			kv["WANT_MISSING"] = "1"
		}
		return runPy(pyReadScript, kv)
	}

	cliKV1 := map[string]string{"ALMA_API_URL": srv.URL, "ALMA_THREAD_ID": "thrProjLive1"}
	outAdd1, codeAdd1 := runCLI(cliKV1, "memory", "add", "Project Alpha espresso beans "+liveTok)
	t.Logf("$ ALMA_THREAD_ID=thrProjLive1 alma memory add ... exit=%d %s", codeAdd1, outAdd1)
	if codeAdd1 != 0 || !strings.Contains(outAdd1, "Memory added: ov_") {
		t.Fatalf("CLI add 1 failed: %d %s", codeAdd1, outAdd1)
	}
	idCli1 := firstOvID(outAdd1)
	if idCli1 == "" {
		t.Fatalf("CLI add 1 returned no ov_ id: %s", outAdd1)
	}
	uriCli1, err := pathsA.DecodeAllowedMemoryID(idCli1)
	if err != nil {
		t.Fatal(err)
	}
	urisA.add(uriCli1)

	outAdd2, codeAdd2 := runCLI(map[string]string{"ALMA_API_URL": srv.URL, "ALMA_THREAD_ID": "thrProjLive2"}, "memory", "add", "Project Beta espresso beans "+liveTok)
	if codeAdd2 != 0 {
		t.Fatalf("CLI add 2 failed: %d %s", codeAdd2, outAdd2)
	}
	idCli2 := firstOvID(outAdd2)
	uriCli2, err := pathsA.DecodeAllowedMemoryID(idCli2)
	if err != nil {
		t.Fatal(err)
	}
	urisA.add(uriCli2)

	pyOut1, pyCode1 := runPyRead(uriCli1, liveTok, false)
	t.Logf("independent python direct OV read after CLI add: exit=%d %s", pyCode1, pyOut1)
	if pyCode1 != 0 {
		t.Fatalf("independent python OV read failed: %s", pyOut1)
	}

	searchCLIUntil := func(kv map[string]string, wantID string, queryArgs ...string) string {
		args := append([]string{"memory", "search"}, queryArgs...)
		var lastOut string
		var lastCode int
		for attempt := 0; attempt < 20; attempt++ {
			out, code := runCLI(kv, args...)
			lastOut, lastCode = out, code
			if code == 0 && strings.Contains(out, wantID) {
				return out
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("CLI search %v never matched %s: lastExit=%d lastOut=%s", queryArgs, wantID, lastCode, lastOut)
		return ""
	}
	cliBase := map[string]string{"ALMA_API_URL": srv.URL}
	sOutProjID := searchCLIUntil(cliBase, idCli1, "espresso "+liveTok, "--project", "projLive")
	t.Logf("$ alma memory search espresso... --project projLive exit=0\n%s", sOutProjID)
	if !strings.Contains(sOutProjID, idCli1) || strings.Contains(sOutProjID, idCli2) {
		t.Fatalf("CLI --project projLive filter wrong: got idCli1=%v idCli2=%v out=%s",
			strings.Contains(sOutProjID, idCli1), strings.Contains(sOutProjID, idCli2), sOutProjID)
	}
	sOutProjName := searchCLIUntil(cliBase, idCli1, "espresso "+liveTok, "--project", "LiveProjectAlpha")
	if !strings.Contains(sOutProjName, idCli1) || strings.Contains(sOutProjName, idCli2) {
		t.Fatalf("CLI --project by project name filter wrong:\n%s", sOutProjName)
	}
	sOutProjOther := searchCLIUntil(cliBase, idCli2, "espresso "+liveTok, "--project", "projLiveOther")
	if !strings.Contains(sOutProjOther, idCli2) || strings.Contains(sOutProjOther, idCli1) {
		t.Fatalf("CLI --project projLiveOther filter wrong:\n%s", sOutProjOther)
	}
	t.Logf("CLI --project id and name and other-project isolation verified on real CLI")

	addTaggedBot := func(botID, marker string) (string, string) {
		st, raw, o := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{
			"content":  "bot espresso note " + marker + " " + liveTok + " commonbotword",
			"metadata": map[string]any{"botId": botID},
		})
		if st != http.StatusCreated || o == nil {
			t.Fatalf("bot seed create failed: %d %s", st, raw)
		}
		id := o.Val("id").(string)
		u, derr := pathsA.DecodeAllowedMemoryID(id)
		if derr != nil {
			t.Fatal(derr)
		}
		urisA.add(u)
		return id, u
	}
	idBA, _ := addTaggedBot("botLiveA", "BOT_A_LIVE")
	idBB, _ := addTaggedBot("botLiveB", "BOT_B_LIVE")

	botSearchCLI := func(botID, wantID, forbidID string) {
		for attempt := 0; attempt < 20; attempt++ {
			out, code := runCLI(map[string]string{"ALMA_API_URL": srv.URL, "ALMA_BOT_ID": botID}, "memory", "search", liveTok+" commonbotword")
			if code == 0 && strings.Contains(out, wantID) {
				if strings.Contains(out, forbidID) {
					t.Fatalf("real CLI ALMA_BOT_ID=%s leaked other bot memory:\n%s", botID, out)
				}
				t.Logf("$ ALMA_BOT_ID=%s alma memory search ... exit=0 matched id_suffix=%s and excluded id_suffix=%s", botID, wantID[len(wantID)-12:], forbidID[len(forbidID)-12:])
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("CLI bot search for %s never returned %s", botID, wantID)
	}
	botSearchCLI("botLiveA", idBA, idBB)
	botSearchCLI("botLiveB", idBB, idBA)

	outList, codeList := runCLI(map[string]string{"ALMA_API_URL": srv.URL}, "memory", "list")
	if codeList != 0 || !strings.Contains(outList, idCli1) || strings.Contains(outList, "LOCAL_LIVE_SECRET") {
		t.Fatalf("CLI memory list incompatible or leaked local row: exit=%d out=%s", codeList, outList)
	}
	t.Logf("$ alma memory list verified (contains ov_ item, excludes local sqlite sentinel)")

	stGet, rawGet, getObj := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/"+url.PathEscape(idCli1), nil)
	if stGet != http.StatusOK || getObj == nil || getObj.Val("id") != idCli1 {
		t.Fatalf("HTTP single GET OV id failed: %d %s", stGet, rawGet)
	}
	caVal, _ := getObj.Val("createdAt").(string)
	t.Logf("single GET ov_ id status=200 createdAt=%q", caVal)
	stGetL, rawGetL, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/local-live-sentinel", nil)
	if stGetL != http.StatusNotFound || strings.Contains(string(rawGetL), "LOCAL_LIVE_SECRET_BODY") {
		t.Fatalf("single GET local builtin ID leaked local row: %d %s", stGetL, rawGetL)
	}

	outDel, codeDel := runCLI(map[string]string{"ALMA_API_URL": srv.URL}, "memory", "delete", idCli1)
	t.Logf("$ alma memory delete %s exit=%d %s", idCli1[:14], codeDel, outDel)
	if codeDel != 0 {
		t.Fatalf("CLI delete failed: %d %s", codeDel, outDel)
	}
	pyDelOut, pyDelCode := runPyRead(uriCli1, "", true)
	if pyDelCode != 0 {
		t.Fatalf("independent python direct OV read after CLI delete expected 404: %s", pyDelOut)
	}
	t.Logf("independent python confirmed CLI delete removed OV file (404): %s", strings.TrimSpace(pyDelOut))

	threadInc := "threadIncLive"
	ovInsertThreadRow(t, db, threadInc, false, "")
	sidInc := pathsA.SessionID("bot-inc-live", threadInc)
	regTrackSession("A", sidInc)
	ovInsertChatRow(t, db, threadInc, "iu1", "user", "LIVE_INC_A_USER "+liveTok, 1)
	ovInsertChatRow(t, db, threadInc, "ia1", "assistant", "LIVE_INC_A_ASSISTANT "+liveTok, 2)
	mustHTTPOKAfterTurn := func(tid, mid string, wantStatus int) {
		st, raw, _ := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/ov-afterturn", map[string]any{"threadId": tid, "messageId": mid})
		if st != wantStatus {
			t.Fatalf("POST /api/memories/ov-afterturn tid=%s status=%d body=%s, want %d", tid, st, raw, wantStatus)
		}
	}
	mustHTTPOKAfterTurn(threadInc, threadInc+"--ia1", 200)

	db.Exec(`UPDATE chat_threads SET is_incognito = 1 WHERE id = ?`, threadInc)
	ovInsertChatRow(t, db, threadInc, "iu2", "user", "LIVE_INC_B_USER "+liveTok, 3)
	ovInsertChatRow(t, db, threadInc, "ia2", "assistant", "LIVE_INC_B_SECRET_ASSISTANT "+liveTok, 4)
	mustHTTPOKAfterTurn(threadInc, threadInc+"--ia2", 200)

	db.Exec(`UPDATE chat_threads SET is_incognito = 0 WHERE id = ?`, threadInc)
	ovInsertChatRow(t, db, threadInc, "iu3", "user", "LIVE_INC_C_USER "+liveTok, 5)
	ovInsertChatRow(t, db, threadInc, "ia3", "assistant", "LIVE_INC_C_ASSISTANT "+liveTok, 6)
	mustHTTPOKAfterTurn(threadInc, threadInc+"--ia3", 200)

	pySessionProof := `
import json, os, sys, urllib.request, urllib.parse
base, key, sid = os.environ["OV_BASE"], os.environ["OV_KEY"], os.environ["SID"]
assert urllib.parse.urlsplit(base).port != 1933
def get(p):
    r = urllib.request.Request(base + p, headers={"X-API-Key": key})
    with urllib.request.urlopen(r, timeout=15) as resp:
        return json.loads(resp.read().decode())
info = get("/api/v1/sessions/" + urllib.parse.quote(sid))["result"]
ctx = get("/api/v1/sessions/" + urllib.parse.quote(sid) + "/context")["result"]
msgs = ctx.get("messages", [])
texts = []
for m in msgs:
    parts = m.get("parts") or []
    t = "\n".join(p.get("text", "") for p in parts if isinstance(p, dict) and p.get("type") == "text")
    texts.append(t)
joined = "\n".join(texts)
tok = os.environ["TOK"]
tot = info.get("total_message_count")
if os.environ.get("PROOF_KIND") == "incognito":
    ok = tot == 4 and ("LIVE_INC_A_USER " + tok in joined) and ("LIVE_INC_C_ASSISTANT " + tok in joined) and ("LIVE_INC_B_SECRET_ASSISTANT" not in joined)
else:
    ok = tot == int(os.environ["WANT_TOT"]) and all(mk in joined for mk in json.loads(os.environ["WANT_MARKERS"])) and all(mk not in joined for mk in json.loads(os.environ.get("FORBID_MARKERS", "[]")))
jsonl_note = ""
if os.environ.get("PROOF_KIND") == "incognito":
    muri = "viking://user/" + os.environ.get("UID_OVERRIDE", "") + "/sessions/" + sid + "/messages.jsonl"
    r = urllib.request.Request(base + "/api/v1/content/read?uri=" + urllib.parse.quote(muri, safe=""), headers={"X-API-Key": key})
    with urllib.request.urlopen(r, timeout=15) as resp:
        mbody = json.loads(resp.read().decode()).get("result", "")
    jlines = [ln for ln in mbody.splitlines() if ln.strip()]
    if "LIVE_INC_B_SECRET_ASSISTANT" in mbody or "LIVE_INC_A_USER " + tok not in mbody or "LIVE_INC_C_ASSISTANT " + tok not in mbody or len(jlines) != 4:
        ok = False
    jsonl_note = " messages.jsonl_lines=%d jsonl_has_B=%s" % (len(jlines), str("LIVE_INC_B_SECRET_ASSISTANT" in mbody))
print("PY_OV_PROOF kind=%s total=%d active_ctx_msgs=%d turn_ids_present=%d%s ok=%s" % (os.environ.get("PROOF_KIND"), tot, len(msgs), sum(1 for m in msgs if m.get("turn_id")), jsonl_note, ok))
if not ok:
    print(joined)
    sys.exit(1)
`
	runSessionProof := func(base, key string, sid string, kv map[string]string) {
		env := map[string]string{"OV_BASE": base, "OV_KEY": key, "SID": sid, "TOK": liveTok, "UID_OVERRIDE": pathsA.UserID}
		for k, v := range kv {
			env[k] = v
		}
		out, code := runPy(pySessionProof, env)
		t.Logf("independent python direct OV session read (base=%s): exit=%d %s", base, code, strings.TrimSpace(out))
		if code != 0 {
			t.Fatalf("python direct OV session proof failed: %s", out)
		}
	}
	runSessionProof(rawA, keyA, sidInc, map[string]string{"PROOF_KIND": "incognito"})
	t.Logf("LIVE proof: incognito A->B->C sequence via HTTP ov-afterturn has A and C in real OV session and never B text (verified by Python outside Alma)")

	threadCross := "threadCrossLive"
	ovInsertThreadRow(t, db, threadCross, false, "")
	sidCrossA := pathsA.SessionID("bot-cross-live", threadCross)
	sidCrossB := pathsB.SessionID("bot-cross-live", threadCross)
	regTrackSession("A", sidCrossA)
	regTrackSession("B", sidCrossB)

	failA.Store(true)
	ovInsertChatRow(t, db, threadCross, "cua", "user", "CROSS_A_ONLY_USER "+liveTok, 1)
	ovInsertChatRow(t, db, threadCross, "caa", "assistant", "CROSS_A_ONLY_ASSISTANT "+liveTok, 2)
	mustHTTPOKAfterTurn(threadCross, threadCross+"--caa", 503)

	if err := ovWriteSettings(db, ovBaseSettings(rawB, keyB)); err != nil {
		t.Fatal(err)
	}
	ovInsertChatRow(t, db, threadCross, "cub", "user", "CROSS_B_ONLY_USER "+liveTok, 3)
	ovInsertChatRow(t, db, threadCross, "cab", "assistant", "CROSS_B_ONLY_ASSISTANT "+liveTok, 4)
	mustHTTPOKAfterTurn(threadCross, threadCross+"--cab", 200)
	runSessionProof(rawB, keyB, sidCrossB, map[string]string{
		"PROOF_KIND": "xendB", "WANT_TOT": "2", "WANT_MARKERS": jsonxList([]string{"CROSS_B_ONLY_USER " + liveTok}),
		"FORBID_MARKERS": jsonxList([]string{"CROSS_A_ONLY"}),
	})

	failA.Store(false)
	if err := ovWriteSettings(db, ovBaseSettings(proxyA.srv.URL, keyA)); err != nil {
		t.Fatal(err)
	}
	ovInsertChatRow(t, db, threadCross, "cuad", "user", "CROSS_A2_ONLY_USER "+liveTok, 5)
	ovInsertChatRow(t, db, threadCross, "caad", "assistant", "CROSS_A2_ONLY_ASSISTANT "+liveTok, 6)
	mustHTTPOKAfterTurn(threadCross, threadCross+"--caad", 200)
	runSessionProof(rawA, keyA, sidCrossA, map[string]string{
		"PROOF_KIND": "xendA", "WANT_TOT": "4", "WANT_MARKERS": jsonxList([]string{"CROSS_A_ONLY_ASSISTANT " + liveTok, "CROSS_A2_ONLY_ASSISTANT " + liveTok}),
		"FORBID_MARKERS": jsonxList([]string{"CROSS_B_ONLY"}),
	})

	for _, r := range proxyA.snapshot() {
		if strings.Contains(r.Path, "/commit") {
			t.Fatalf("Alma issued manual /commit in live run: %s", r.Path)
		}
	}

	fpDrop := newOVFaultProxy(t, rawA)
	var dropOnce sync.Once
	fpDrop.setHook(func(_ int, method, path string, _ []byte) string {
		if method == http.MethodPost && strings.HasSuffix(path, "/messages/batch") {
			isFirst := false
			dropOnce.Do(func() { isFirst = true })
			if isFirst {
				return "drop-after-forward"
			}
		}
		return ""
	})
	dbDrop := ovOpenTestDB(t, t.TempDir()+"/live-drop.db")
	defer dbDrop.Close()
	ovEnsureChatTables(t, dbDrop)
	sDrop, err := buildOVService(dbDrop, fpDrop.srv.URL, keyA, nil, &atomic.Int32{}, &atomic.Int32{}, ovServiceOpts{})
	if err != nil {
		t.Fatal(err)
	}
	threadDrop := "thr-live-drop"
	sDrop.ThreadBot = func(context.Context, string) (string, string) { return "bot-drop-live", "" }
	sidDrop := pathsA.SessionID("bot-drop-live", threadDrop)
	regTrackSession("A", sidDrop)
	ovInsertThreadRow(t, dbDrop, threadDrop, false, "")
	ovInsertChatRow(t, dbDrop, threadDrop, "du1", "user", "LIVE_DROP_USER "+liveTok, 1)
	ovInsertChatRow(t, dbDrop, threadDrop, "da1", "assistant", "LIVE_DROP_ASSISTANT "+liveTok, 2)
	regDrop := router.New("")
	sDrop.Register(regDrop)
	srvDrop := httptest.NewServer(ovHTTPHandler(regDrop))
	defer srvDrop.Close()
	for i := 0; i < 2; i++ {
		st, raw, _ := ovDoHTTP(t, srvDrop, http.MethodPost, "/api/memories/ov-afterturn", map[string]any{
			"threadId": threadDrop, "messageId": threadDrop + "--da1",
		})
		if st != http.StatusOK {
			t.Fatalf("dropped-response HTTP handoff %d status=%d body=%s", i, st, raw)
		}
	}
	if fpDrop.countBatchPosts() < 1 {
		t.Fatal("expected dropped response batch POST to happen")
	}
	runSessionProof(rawA, keyA, sidDrop, map[string]string{
		"PROOF_KIND":     "drop-retry",
		"WANT_TOT":       "2",
		"WANT_MARKERS":   jsonxList([]string{"LIVE_DROP_USER " + liveTok, "LIVE_DROP_ASSISTANT " + liveTok}),
		"FORBID_MARKERS": jsonxList([]string{}),
	})
	t.Logf("LIVE proof: drop-after-forward response via HTTP ov-afterturn final OV session total_message_count=2 exact no duplicates")

	if embedCalls.Load() != 0 {
		t.Fatalf("Live HTTP/CLI session handoffs called local Embed %d times", embedCalls.Load())
	}
	t.Logf("LIVE_ALL_GATES_PASSED=1")
}

type uriTracker struct {
	mu   sync.Mutex
	t    *testing.T
	c    openvikingClientDeleter
	uris []string
}

type openvikingClientDeleter interface {
	DeleteFile(ctx context.Context, uri string, recursive bool) error
}

type liveAuditState struct {
	mu        sync.Mutex
	aSessions []string
	bSessions []string
}

func (u *uriTracker) add(uri string) {
	u.mu.Lock()
	u.uris = append(u.uris, uri)
	u.mu.Unlock()
	u.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := u.c.DeleteFile(ctx, uri, false); err != nil {
			u.t.Errorf("cleanup DeleteFile %s: %v", uri, err)
		}
	})
}

func jsonxList(ss []string) string {
	if ss == nil {
		return "[]"
	}
	b, err := json.Marshal(ss)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func firstOvID(s string) string {
	for _, f := range strings.Fields(s) {
		if strings.HasPrefix(f, "ov_") {
			return strings.TrimSpace(f)
		}
	}
	return ""
}

func TestU1FixLiveTSClientToGoHandoff(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	_, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	t.Setenv("ALMA_NODE_GEN_FINALIZE", "1")

	s, db, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	ovEnsureChatTables(t, db)
	threadID := "thr-ts-live-" + ovRandHex(3)
	s.ThreadBot = func(context.Context, string) (string, string) { return "bot-ts-live", "" }
	sid := paths.SessionID("bot-ts-live", threadID)
	trackOVCleanSession(t, c, rawURL, key, paths.UserID, sid)
	ovInsertThreadRow(t, db, threadID, false, "")
	tok := "tslive" + ovRandHex(4)
	ovInsertChatRow(t, db, threadID, "tsu1", "user", "TS client handoff user "+tok, 1)
	ovInsertChatRow(t, db, threadID, "tsa1", "assistant", "TS client handoff assistant "+tok, 2)

	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	guardsTS := filepath.Join(repoRoot, "electron", "memory-openviking-guards.ts")
	if st, err := os.Stat(guardsTS); err != nil || st.IsDir() {
		t.Fatalf("guards TS module missing at %s: %v", guardsTS, err)
	}
	scriptSrc := "import { runNodeOpenVikingTurnMemory } from " + strconv.Quote(guardsTS) + `;

const ok = await runNodeOpenVikingTurnMemory({
    goBaseUrl: process.env.U1FIX_GO_BASE || '',
    threadId: process.env.U1FIX_THREAD_ID || '',
    messageId: process.env.U1FIX_MESSAGE_ID || '',
    timeoutMs: 20000,
    writeExtractedMetadata: patch => {
        console.log('NODE_METADATA_WRITE ' + JSON.stringify(patch));
    },
});
console.log('NODE_TS_HANDOFF_RESULT ok=' + String(ok));
process.exit(ok === (process.env.U1FIX_EXPECT_OK === '1') ? 0 : 1);
`
	scriptPath := filepath.Join(t.TempDir(), "u1fix-handoff.mts")
	if err := os.WriteFile(scriptPath, []byte(scriptSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	runTS := func(expectOK bool) string {
		expectStr := "0"
		if expectOK {
			expectStr = "1"
		}
		cmd := osexec.Command("/usr/bin/corepack", "pnpm", "exec", "tsx", scriptPath)
		cmd.Dir = repoRoot
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + os.Getenv("HOME"),
			"U1FIX_GO_BASE=" + srv.URL,
			"U1FIX_THREAD_ID=" + threadID,
			"U1FIX_MESSAGE_ID=" + threadID + "--tsa1",
			"U1FIX_EXPECT_OK=" + expectStr,
		}
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		err := cmd.Run()
		t.Logf("$ tsx %s expectOK=%v exit_err=%v\nstdout:\n%s\nstderr:\n%s", scriptPath, expectOK, err, strings.TrimSpace(out.String()), strings.TrimSpace(errBuf.String()))
		if err != nil {
			t.Fatalf("real tsx Node handoff script failed: %v", err)
		}
		return out.String()
	}

	runTS(true)
	runTS(true)

	active, _ := ovActiveMessages(t, rawURL, key, sid)
	if len(active) != 2 {
		t.Fatalf("OV active messages after two TS->Go handoffs = %d, want exactly 2 (dedup via receipts/turn_id)", len(active))
	}

	builtinS := ovBaseSettings(rawURL, key)
	builtinS["source"] = "builtin"
	if err := ovWriteSettings(db, builtinS); err != nil {
		t.Fatal(err)
	}
	runTS(false)
	if activeAfter, _ := ovActiveMessages(t, rawURL, key, sid); len(activeAfter) != 2 {
		t.Fatalf("non-OV mode TS handoff appended to OV: count=%d", len(activeAfter))
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("TS->Go handoff invoked local Embed %d times", embedCalls.Load())
	}
	t.Logf("TS_TO_GO_TO_REAL_OV_LIVE=PASS ALMA_NODE_GEN_FINALIZE=1 env set")
}
