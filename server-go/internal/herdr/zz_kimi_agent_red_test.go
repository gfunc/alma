package herdr

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/routetest"
)

func writeKimiBin(t *testing.T, name string, mode os.FileMode) string {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(d, name), mode); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestKimiAgentsOnPathAndShellProbe(t *testing.T) {
	bin := writeKimiBin(t, "kimi", 0o755)
	if found := AgentsOnPath(bin, "linux", ""); !found["kimi"] {
		t.Fatalf("AgentsOnPath with executable kimi = %v, want kimi present", found)
	}
	if found := AgentsOnPath(bin, "windows", ""); !found["kimi"] {
		t.Fatalf("AgentsOnPath windows exts with kimi binary = %v, want kimi present", found)
	}
	notX := writeKimiBin(t, "kimi", 0o644)
	if AgentsOnPath(notX, "linux", "")["kimi"] {
		t.Error("AgentsOnPath reported non-executable kimi as installed")
	}
	if got := ParseShellProbe("noise\n@@alma-agent:kimi\r\n@@alma-agent:not-kimi\n"); !reflect.DeepEqual(got, map[string]bool{"kimi": true}) {
		t.Errorf("ParseShellProbe for kimi = %v, want map[kimi:true]", got)
	}
	claudeBin := writeKimiBin(t, "claude", 0o755)
	cmd := exec.Command("/bin/sh", "-c", ShellProbeScript())
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + claudeBin}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ShellProbeScript failed to run: %v", err)
	}
	if got := orderedKinds(ParseShellProbe(string(out))); !reflect.DeepEqual(got, []string{"claude", "kimi"}) {
		t.Errorf("live shell probe ordered kinds = %v, want [claude kimi]", got)
	}
}

func TestKimiInstalledAgentsRouteListsKimi(t *testing.T) {
	ia := NewInstalledAgents(InstalledAgentsOptions{
		GOOS:   "linux",
		Home:   t.TempDir(),
		Getenv: func(string) string { return "/bin/sh" },
		OnPath: func() map[string]bool { return map[string]bool{"kimi": true} },
		Run:    func(context.Context, string, []string, string, []string) string { return "@@alma-agent:kimi\n" },
	})
	s := &Service{Runtime: &Runtime{Installed: ia}}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/herdr/agents", nil)
	if err := s.installedAgentsRoute(w, req, nil, false); err != nil {
		t.Fatalf("installedAgentsRoute err: %v", err)
	}
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"installed":["kimi"]}` {
		t.Errorf("GET /api/herdr/agents = %d %s, want 200 {\"installed\":[\"kimi\"]}", w.Code, strings.TrimSpace(w.Body.String()))
	}
}

func TestKimiLaunchAndTaskKindAccepted(t *testing.T) {
	t.Run("launch agent.start", func(t *testing.T) {
		f := &launchFake{reply: func(method string, p *jsonx.Object, n int) (any, *RPCError) {
			if method == "tab.create" {
				return tabMade("p9"), nil
			}
			return jsonx.NewObject(), nil
		}}
		reg, _ := launchSetup(t, f)
		w, err := routetest.Do(t, reg, http.MethodPost, "/api/herdr/launch", `{"id":"kimi-launch-1","workspace_id":"w1","agent":"kimi","prompt":"hello"}`)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("POST /api/herdr/launch agent=kimi: code=%d err=%v body=%s, want 200 with no handler error", w.Code, err, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["state"] != "done" {
			t.Fatalf("launch answer = %s, want state done", w.Body.String())
		}
		if !strings.Contains(f.log(), `agent.start `) || !strings.Contains(f.log(), `"kind":"kimi"`) {
			t.Errorf("launch calls did not start kind kimi:\n%s", f.log())
		}
	})
	t.Run("launch typed fallback when agent.start lacks kimi variant", func(t *testing.T) {
		f := &launchFake{reply: func(method string, p *jsonx.Object, n int) (any, *RPCError) {
			switch method {
			case "tab.create":
				return tabMade("p8"), nil
			case "agent.start":
				return nil, &RPCError{Code: "invalid_params", Message: "unknown variant `kimi`"}
			}
			return jsonx.NewObject(), nil
		}}
		reg, _ := launchSetup(t, f)
		w, err := routetest.Do(t, reg, http.MethodPost, "/api/herdr/launch", `{"id":"kimi-launch-2","workspace_id":"w1","agent":"kimi"}`)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("POST /api/herdr/launch agent=kimi fallback: code=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		if !strings.Contains(f.log(), `pane.send_text {"pane_id":"p8","text":"kimi"}`) {
			t.Errorf("fallback did not type kimi into pane:\n%s", f.log())
		}
	})
	t.Run("task validation accepts kimi and rejects unknown kind", func(t *testing.T) {
		f := newHub()
		f.snap = testSnap()
		f.stops = true
		reg, _ := hubReg(f)
		w, err := routetest.Do(t, reg, http.MethodPost, "/api/herdr/task", `{"agent":"kimi","pane":"p1","text":"go","thread_id":"t1"}`)
		body := w.Body.String()
		if err != nil || w.Code != http.StatusOK || strings.Contains(body, "agent is ") {
			t.Errorf("POST /api/herdr/task rejected kimi at kind gate: code=%d err=%v body=%s", w.Code, err, body)
		}
		wBad, errBad := routetest.Do(t, reg, http.MethodPost, "/api/herdr/task", `{"agent":"kimi-not-a-kind","text":"go"}`)
		if errBad != nil || wBad.Code != http.StatusBadRequest {
			t.Errorf("unknown agent kind not rejected: code=%d err=%v body=%s", wBad.Code, errBad, wBad.Body.String())
		}
	})
}

func TestKimiDefaultAgentForAcpProvider(t *testing.T) {
	prev := agentInstalled
	agentInstalled = func(string) bool { return false }
	t.Cleanup(func() { agentInstalled = prev })

	for _, c := range []struct {
		cmd  string
		args []string
		want string
	}{
		{"kimi", []string{"acp"}, "kimi"},
		{"kimi", nil, "kimi"},
		{"kimi-cli", []string{"acp"}, "kimi"},
		{"/home/u/.kimi-code/bin/kimi", []string{"acp"}, "kimi"},
		{`C:\Tools\kimi.exe`, []string{"acp"}, "kimi"},
		{"gemini", []string{"--experimental-acp"}, ""},
	} {
		if got := herdrAgentForAcpCommand(c.cmd, c.args); got != c.want {
			t.Errorf("herdrAgentForAcpCommand(%q, %v) = %q, want %q", c.cmd, c.args, got, c.want)
		}
	}

	db := routetest.DB(t, defaultAgentSchema)
	if _, err := db.Exec(`INSERT INTO providers (id, name, type, acp_command, acp_args) VALUES
		('kimiAcp', 'Kimi Code (ACP)', 'acp', 'kimi', '["acp"]'),
		('kimiLegacy', 'Kimi legacy', 'acp', '/usr/local/bin/kimi-cli', NULL)`); err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: func() *sql.DB { return db }}
	for _, c := range []struct{ providerID, want string }{
		{"kimiAcp", "kimi"},
		{"kimiLegacy", "kimi"},
	} {
		raw, _ := json.Marshal(map[string]any{"chat": map[string]any{"coderAgentProviderId": c.providerID}})
		if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, string(raw)); err != nil {
			t.Fatal(err)
		}
		if got := s.defaultAgent(context.Background()); got != c.want {
			t.Errorf("defaultAgent with provider %s = %q, want %q", c.providerID, got, c.want)
		}
	}
}

func TestKimiAgentVersionsLine(t *testing.T) {
	bin := writeKimiBin(t, "kimi", 0o755)
	var latestURLs []string
	u := NewAgentUpdates(AgentUpdatesOptions{
		GOOS:      "linux",
		Arch:      "amd64",
		Installed: func() []string { return []string{"kimi"} },
		Env:       func(context.Context) []string { return []string{"PATH=" + bin} },
		Run: func(_ context.Context, _ []string, file string, args []string, log func(string)) error {
			if len(args) > 0 && args[0] == "--version" {
				log("kimi 2.8.1\n")
			}
			return nil
		},
		Latest: func(_ context.Context, url string) string {
			latestURLs = append(latestURLs, url)
			return "2.11.1"
		},
	})
	lines := u.Lines(context.Background(), false)
	if len(lines) != 1 {
		t.Fatalf("Lines with only kimi installed = %+v, want 1 line", lines)
	}
	l := lines[0]
	want := AgentLine{Kind: "kimi", Name: "Kimi Code", Installed: true, Version: "2.8.1", Latest: "2.11.1", Update: true}
	if l != want {
		t.Errorf("kimi AgentLine = %+v, want %+v", l, want)
	}
	if len(latestURLs) != 1 || latestURLs[0] != "https://registry.npmjs.org/@moonshot-ai/kimi-code/latest" {
		t.Errorf("latest version URLs = %v, want the verified @moonshot-ai/kimi-code npm latest URL", latestURLs)
	}
}
