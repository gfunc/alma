package herdr

import (
	"reflect"
	"slices"
	"testing"
)

func TestKimiAgentKindInRegistryAndNewTabMenu(t *testing.T) {
	idxKimi := slices.IndexFunc(AgentKinds, func(k AgentKindInfo) bool { return k.Kind == "kimi" })
	if idxKimi < 0 {
		t.Fatal("AgentKinds does not contain kind kimi")
	}
	if AgentKinds[idxKimi].Title != "Kimi Code" {
		t.Errorf("kimi title = %q, want %q", AgentKinds[idxKimi].Title, "Kimi Code")
	}
	idxCodex := slices.IndexFunc(AgentKinds, func(k AgentKindInfo) bool { return k.Kind == "codex" })
	if idxCodex < 0 || idxKimi < idxCodex {
		t.Errorf("kimi index %d not after codex index %d", idxKimi, idxCodex)
	}
	got := InstalledKinds([]AgentKind{"kimi"})
	want := []AgentKindInfo{{Kind: "kimi", Title: "Kimi Code"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("InstalledKinds([kimi]) = %+v, want %+v", got, want)
	}
	if SupportsPermissionMode("kimi") {
		t.Error("SupportsPermissionMode(kimi) must stay false until kimi permission flags are supported")
	}
}
