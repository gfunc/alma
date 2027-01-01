package memories_test

import (
	"encoding/json"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memories"
	"github.com/yetone/alma/server-go/internal/routetest"
)

func assertIntInMap(t *testing.T, m map[string]any, key string, want int) {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("CommitPolicy map missing key %q in %v", key, m)
	}
	n, ok := v.(int)
	if !ok {
		t.Fatalf("CommitPolicy map key %q has type %T (%v), want int", key, v, v)
	}
	if n != want {
		t.Fatalf("CommitPolicy map[%q] = %d, want %d", key, n, want)
	}
}

func assertPolicy(t *testing.T, p memories.OpenVikingCommitPolicy, msg, tok, idle, minInt, keep int) {
	t.Helper()
	if p.MessageCountThreshold != msg || p.PendingTokenThreshold != tok ||
		p.IdleTimeoutSeconds != idle || p.MinCommitIntervalSeconds != minInt ||
		p.KeepRecentCount != keep {
		t.Fatalf("CommitPolicy = %+v, want msg=%d tok=%d idle=%d minInt=%d keep=%d",
			p, msg, tok, idle, minInt, keep)
	}
}

func assertDefaults(t *testing.T, s memories.OpenVikingSettings) {
	t.Helper()
	if s.BaseURL != "http://127.0.0.1:1933" || s.APIKey != "" || s.Account != "" || s.User != "" {
		t.Fatalf("connection defaults wrong: %+v", s)
	}
	if s.RecallTokenBudget != 1600 || s.RecallTimeoutMs != 3000 || s.PersonaTimeoutMs != 800 {
		t.Fatalf("timeout/budget defaults wrong: got (%d, %d, %d), want (1600, 3000, 800)", s.RecallTokenBudget, s.RecallTimeoutMs, s.PersonaTimeoutMs)
	}
	assertPolicy(t, s.CommitPolicy, 30, 50000, 1800, 1200, 0)
}

func TestOpenVikingSettingsDefaults(t *testing.T) {
	assertDefaults(t, memories.DefaultOpenVikingSettings())
	assertDefaults(t, memories.ParseOpenVikingSettings(nil))
	assertDefaults(t, memories.OpenVikingSettingsFromDB(nil))

	parsed, err := jsonx.Parse([]byte(`{"baseUrl":"http://x:1","recallTimeoutMs":10}`))
	if err != nil {
		t.Fatal(err)
	}
	s := memories.ParseOpenVikingSettings(parsed)
	bb, err := json.Marshal(s.CommitPolicy)
	if err != nil {
		t.Fatalf("CommitPolicy must marshal to JSON: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(bb, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 5 {
		t.Fatalf("CommitPolicy JSON keys count = %d (%v), want exactly 5 snake_case keys", len(decoded), decoded)
	}
}

func TestOpenVikingCommitPolicyTypedMapAndJSON(t *testing.T) {
	def := memories.DefaultOpenVikingSettings()
	m := def.CommitPolicy.Map()
	if len(m) != 5 {
		t.Fatalf("Map() keys = %v (count %d), want exactly 5 wire keys", m, len(m))
	}
	assertIntInMap(t, m, "message_count_threshold", 30)
	assertIntInMap(t, m, "pending_token_threshold", 50000)
	assertIntInMap(t, m, "idle_timeout_seconds", 1800)
	assertIntInMap(t, m, "min_commit_interval_seconds", 1200)
	assertIntInMap(t, m, "keep_recent_count", 0)
	for _, k := range []string{
		"message_count_threshold", "pending_token_threshold", "idle_timeout_seconds",
		"min_commit_interval_seconds", "keep_recent_count",
	} {
		if _, ok := m[k]; !ok {
			t.Fatalf("Map() missing wire key %q: %v", k, m)
		}
	}

	var p memories.OpenVikingCommitPolicy
	if err := json.Unmarshal([]byte(`{"message_count_threshold":45,"idle_timeout_seconds":600,"keep_recent_count":3}`), &p); err != nil {
		t.Fatalf("json.Unmarshal into OpenVikingCommitPolicy: %v", err)
	}
	if p.MessageCountThreshold != 45 || p.IdleTimeoutSeconds != 600 || p.KeepRecentCount != 3 {
		t.Fatalf("unmarshaled OpenVikingCommitPolicy fields = %+v, want msg=45 idle=600 keep=3", p)
	}
	parsed := memories.ParseOpenVikingSettings(map[string]any{
		"commitPolicy": map[string]any{
			"messageCountThreshold": 41,
			"idleTimeoutSeconds":    900,
		},
	})
	if parsed.CommitPolicy.MessageCountThreshold != 41 || parsed.CommitPolicy.IdleTimeoutSeconds != 900 {
		t.Fatalf("camelCase commitPolicy override not parsed into struct: %+v", parsed.CommitPolicy)
	}
	assertPolicy(t, parsed.CommitPolicy, 41, 50000, 900, 1200, 0)
}

func TestOpenVikingSettingsRecallTokenBudgetBounds(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{`{"recallTokenBudget":32}`, 1600},
		{`{"recallTokenBudget":63}`, 1600},
		{`{"recallTokenBudget":64}`, 64},
		{`{"recallTokenBudget":1000}`, 1000},
		{`{"recallTokenBudget":32000}`, 32000},
		{`{"recallTokenBudget":32001}`, 1600},
		{`{"recallTokenBudget":0}`, 1600},
		{`{"recallTokenBudget":-5}`, 1600},
		{`{"recallTokenBudget":"bad"}`, 1600},
		{`{"recallTokenBudget":12.5}`, 1600},
	}
	for _, tc := range cases {
		v, err := jsonx.Parse([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		s := memories.ParseOpenVikingSettings(v)
		if s.RecallTokenBudget != tc.want {
			t.Errorf("ParseOpenVikingSettings(%s).RecallTokenBudget = %d, want %d", tc.raw, s.RecallTokenBudget, tc.want)
		}
	}
}

func TestOpenVikingSettingsIdleTimeoutBounds(t *testing.T) {
	cases := []struct {
		idle int
		want int
	}{
		{120, 1800},
		{1, 1800},
		{299, 1800},
		{0, 0},
		{300, 300},
		{600, 600},
	}
	for _, tc := range cases {
		s := memories.ParseOpenVikingSettings(map[string]any{
			"commitPolicy": map[string]any{"idle_timeout_seconds": tc.idle},
		})
		if s.CommitPolicy.IdleTimeoutSeconds != tc.want {
			t.Errorf("idle_timeout_seconds=%d -> %d, want %d", tc.idle, s.CommitPolicy.IdleTimeoutSeconds, tc.want)
		}
	}
}

func TestOpenVikingSettingsDBAndPartialOverrides(t *testing.T) {
	db := routetest.DB(t, `CREATE TABLE app_settings (id TEXT PRIMARY KEY, settings_data TEXT NOT NULL);`)
	put := func(js string) {
		t.Helper()
		if _, err := db.Exec(`INSERT OR REPLACE INTO app_settings (id, settings_data) VALUES ('default', ?)`, js); err != nil {
			t.Fatal(err)
		}
	}

	put(`{"memory":{"openviking":{"baseUrl":"http://127.0.0.1:19331/","apiKey":"secret-key","account":"acct1","user":"usr1","recallTimeoutMs":1500,"commitPolicy":{"message_count_threshold":55}}}}`)
	s := memories.OpenVikingSettingsFromDB(db)
	if s.BaseURL != "http://127.0.0.1:19331" {
		t.Fatalf("BaseURL = %q, want trimmed trailing slash http://127.0.0.1:19331", s.BaseURL)
	}
	if s.APIKey != "secret-key" || s.Account != "acct1" || s.User != "usr1" {
		t.Fatalf("connection fields wrong: %+v", s)
	}
	if s.RecallTimeoutMs != 1500 || s.RecallTokenBudget != 1600 || s.PersonaTimeoutMs != 800 {
		t.Fatalf("partial recall settings wrong: %+v", s)
	}
	assertPolicy(t, s.CommitPolicy, 55, 50000, 1800, 1200, 0)

	put(`{"memory":{"openviking":{"recallTokenBudget":0,"recallTimeoutMs":-5,"personaTimeoutMs":"bad","openviking2":1,"commitPolicy":{"idle_timeout_seconds":120,"pending_token_threshold":-10,"keep_recent_count":7}}}}`)
	s2 := memories.OpenVikingSettingsFromDB(db)
	if s2.RecallTokenBudget != 1600 || s2.RecallTimeoutMs != 3000 || s2.PersonaTimeoutMs != 800 {
		t.Fatalf("invalid overrides not ignored to defaults: %+v", s2)
	}
	assertPolicy(t, s2.CommitPolicy, 30, 50000, 1800, 1200, 7)

	put(`{"memory":{"openviking":{"commitPolicy":{"idle_timeout_seconds":0,"message_count_threshold":0}}}}`)
	s3 := memories.OpenVikingSettingsFromDB(db)
	assertPolicy(t, s3.CommitPolicy, 0, 50000, 0, 1200, 0)

	put(`{"memory":{"openviking":"not-an-object"}}`)
	assertDefaults(t, memories.OpenVikingSettingsFromDB(db))

	put(`{"memory":{}}`)
	assertDefaults(t, memories.OpenVikingSettingsFromDB(db))

	put(`not json`)
	assertDefaults(t, memories.OpenVikingSettingsFromDB(db))
}
