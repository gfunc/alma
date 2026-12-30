package app

import (
	"testing"

	"github.com/yetone/alma/desktop-native/internal/api"
	"github.com/yetone/alma/desktop-native/internal/herdr"
)

func TestKimiCodingAgentSettingLines(t *testing.T) {
	st := herdr.State{Installed: []herdr.AgentKind{"kimi"}, Installable: []herdr.AgentKind{}}
	lines := hdsAgentsLines(st)
	if len(lines) != 1 {
		t.Fatalf("hdsAgentsLines with installed kimi = %+v, want exactly 1 line", lines)
	}
	l := lines[0]
	if l.kind != herdr.AgentKind("kimi") || l.title != "Kimi Code" || !l.installed || l.job != nil {
		t.Errorf("kimi settings line = %+v, want kind=kimi title='Kimi Code' installed=true job=nil", l)
	}

	vlines := hdsVersionLines([]api.AgentVersion{{Kind: "kimi", Name: "Kimi Code", Installed: true, Version: "2.8.1"}})
	if len(vlines) != 1 || vlines[0].kind != "kimi" || vlines[0].title != "Kimi Code" || vlines[0].version != "2.8.1" || !vlines[0].installed {
		t.Errorf("hdsVersionLines for kimi = %+v, want one installed Kimi Code line at 2.8.1", vlines)
	}

	kind, configured := hdsParseDefaultAgent("kimi")
	if kind != herdr.AgentKind("kimi") || !configured {
		t.Errorf("hdsParseDefaultAgent(kimi) = (%q, %v), want (kimi, true)", kind, configured)
	}
}
