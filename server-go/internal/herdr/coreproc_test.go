package herdr

import (
	"os"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

// TestCoreProcGolden runs every case in testdata/coreproc-cases.json and
// compares each line to testdata/coreproc-golden.jsonl, which
// electron/herdr/coreproc.golden.test.ts writes from the TypeScript code
// (HERDR_GOLDEN_UPDATE=1).
func TestAgentOfFindsAgentUnderBwrapShell(t *testing.T) {
	tm := obj("pid", 100.0, "foreground", obj("name", "bwrap", "pid", 100.0, "argv", []any{"/usr/bin/bwrap", "--unshare-pid", "--ro-bind", "/", "/", "--", "/bin/bash", "--login"}))
	procs := &Processes{
		Order: []int{100, 200, 300},
		By: map[int]ProcessInfo{
			100: {PPID: 1, Command: "/usr/bin/bwrap -- /bin/bash --login", Argv: []string{"/usr/bin/bwrap", "--", "/bin/bash", "--login"}},
			200: {PPID: 100, Command: "/bin/bash --login", Argv: []string{"/bin/bash", "--login"}},
			300: {PPID: 200, Command: "codex --no-daemon --dangerously-bypass-approvals-and-sandbox", Argv: []string{"codex", "--no-daemon", "--dangerously-bypass-approvals-and-sandbox"}},
		},
	}
	c := &CoreClaude{}
	c.SetProcesses(procs)
	if got := c.AgentOf(tm); got != "codex" {
		t.Fatalf("AgentOf under bwrap shell = %q, want codex", got)
	}

	onlyShell := &Processes{
		Order: []int{100, 200},
		By: map[int]ProcessInfo{
			100: {PPID: 1, Command: "/usr/bin/bwrap -- /bin/bash --login", Argv: []string{"/usr/bin/bwrap", "--", "/bin/bash", "--login"}},
			200: {PPID: 100, Command: "/bin/bash --login", Argv: []string{"/bin/bash", "--login"}},
		},
	}
	c2 := &CoreClaude{}
	c2.SetProcesses(onlyShell)
	if got := c2.AgentOf(tm); got != "" {
		t.Fatalf("AgentOf idle bwrap shell = %q, want empty", got)
	}
}

func TestTrustPromptCodexTrustContinueOption(t *testing.T) {
	screen := "  Folder access\n  /tmp/proj\n\n  Trust this folder? Codex can read, edit, and run files here.\n\n› 1. Trust and continue\n  2. Back to Agent Command Center\n\n  enter continue · esc back · ^c quit"
	q := trustPrompt(screen)
	if q == "" || !strings.Contains(q, "Trust this folder?") {
		t.Fatalf("trustPrompt=%q, want Trust this folder question", q)
	}
	if got := trustYes(screen); got != 1 {
		t.Fatalf("trustYes=%d, want 1", got)
	}
	if trustPrompt("ordinary shell output mentioning trust level") != "" {
		t.Fatal("plain text mentioning trust must not be classified as trust prompt")
	}
}

func TestIsShellTerminalBwrapInnerShell(t *testing.T) {
	mk := func(name string, argv ...any) *jsonx.Object {
		fg := obj("name", name)
		if len(argv) > 0 {
			fg.Set("argv", argv)
		}
		return obj("foreground", fg)
	}
	cases := []struct {
		name string
		term *jsonx.Object
		want bool
	}{
		{"wrapper bwrap bash", mk("bwrap", "/usr/bin/bwrap", "--ro-bind", "/", "/", "--", "/bin/bash", "--login"), true},
		{"bwrap argv0 only zsh", mk("", "/usr/bin/bwrap", "--", "/usr/bin/zsh", "-l"), true},
		{"bwrap inner vim not shell", mk("bwrap", "/usr/bin/bwrap", "--", "/usr/bin/vim"), false},
		{"bwrap inner python not shell", mk("bwrap", "/usr/bin/bwrap", "--unshare-pid", "/usr/bin/python3", "x.py"), false},
		{"bwrap no separator", mk("bwrap", "/usr/bin/bwrap", "--ro-bind", "/", "/"), false},
		{"bwrap empty argv", mk("bwrap"), false},
		{"plain bash unchanged", mk("bash", "/bin/bash"), true},
		{"codex foreground not shell", mk("codex", "codex"), false},
	}
	for _, tc := range cases {
		if got := IsShellTerminal(tc.term); got != tc.want {
			t.Errorf("%s: IsShellTerminal=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCoreProcGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/coreproc-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonx.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	cases, _ := doc.([]any)
	goldenRaw, err := os.ReadFile("testdata/coreproc-golden.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	golden := strings.Split(strings.TrimSuffix(string(goldenRaw), "\n"), "\n")
	if len(golden) != len(cases) {
		t.Fatalf("golden has %d lines, cases %d", len(golden), len(cases))
	}
	for i, c := range cases {
		o, _ := jsonx.AsObject(c)
		name, _ := o.Val("name").(string)
		line := jsonx.NewObject()
		line.Set("name", name)
		line.Set("out", runCoreProcCase(t, o))
		if got := jsonx.MarshalString(line); got != golden[i] {
			t.Errorf("%s:\n got %s\nwant %s", name, got, golden[i])
		}
	}
}

func procEntries(p *Processes) []any {
	out := []any{}
	for _, pid := range p.Order {
		out = append(out, []any{float64(pid), p.By[pid].JSON()})
	}
	return out
}

func strList(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

func runCoreProcCase(t *testing.T, c *jsonx.Object) any {
	str := func(k string) string { s, _ := c.Val(k).(string); return s }
	switch str("op") {
	case "parseEtime":
		if ms, ok := ParseEtime(str("raw")); ok {
			return ms
		}
		return nil
	case "parsePs":
		now, _ := c.Val("now").(float64)
		return procEntries(ParsePs(str("out"), now))
	case "windowsArgv":
		return strList(WindowsArgv(str("line")))
	case "parseWindowsProcesses":
		return procEntries(ParseWindowsProcesses(str("out")))
	case "isClaudeCommand":
		var argv []string
		if l, ok := c.Val("argv").([]any); ok {
			argv = strsOf(l)
		}
		return IsClaudeCommand(str("command"), argv)
	case "claudeArg":
		return nullStr(ClaudeArg(str("command"), str("flag")))
	case "isShell":
		return IsShellTerminal(objOf(c.Val("terminal")))
	case "rawKeys":
		var ac *bool
		if b, ok := c.Val("appCursor").(bool); ok {
			ac = &b
		}
		if s, ok := RawKeys(c.Val("keys"), ac); ok {
			return s
		}
		return nil
	case "appCursorKeys":
		return AppCursorKeys(str("redraw"))
	case "foldSameNamed":
		if out := FoldSameNamed(asList(c.Val("spaces"))); out != nil {
			return out
		}
		return nil
	}
	t.Fatalf("unknown op %s", str("op"))
	return nil
}
