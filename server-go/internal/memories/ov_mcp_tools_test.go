package memories

import (
	"reflect"
	"sort"
	"testing"
)

func TestOpenVikingReadOnlyMCPFilterDefaultDeny(t *testing.T) {
	// Real 18 tools reported by OpenViking v0.5.10 /mcp tools/list, plus synthetic dispatch/write names.
	all := []string{
		"find_mcp_tools", "invoke_mcp_tool", "find", "search", "read", "download", "list", "tree",
		"remember", "write", "edit", "add_resource", "add_skill", "grep", "session_history", "glob",
		"rm", "mv", "ls", "mkdir", "call_tool", "delete", "write_file", "tool_search", "run_tool", "bash",
	}
	got := OpenVikingReadOnlyToolFilter(append([]string(nil), all...))
	sort.Strings(got)
	want := []string{"download", "find", "glob", "grep", "list", "read", "search", "session_history", "tree"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OpenVikingReadOnlyToolFilter = %v, want allowlist %v", got, want)
	}
	if len(OpenVikingReadOnlyToolFilter(nil)) != 0 {
		t.Fatal("nil input must yield empty filter result")
	}

	keys := OpenVikingReadOnlyToolKeys("openviking", all)
	sort.Strings(keys)
	wantKeys := []string{
		"openviking__download", "openviking__find", "openviking__glob", "openviking__grep",
		"openviking__list", "openviking__read", "openviking__search", "openviking__session_history", "openviking__tree",
	}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("OpenVikingReadOnlyToolKeys = %v, want %v", keys, wantKeys)
	}
}
