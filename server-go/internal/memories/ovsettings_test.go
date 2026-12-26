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
		t.Fatalf("CommitPolicy missing key %q in %v", key, m)
	}
	switch n := v.(type) {
	case int:
		if n != want {
			t.Fatalf("CommitPolicy[%q] = %d, want %d", key, n, want)
		}
	case float64:
		if int(n) != want || n != float64(want) {
			t.Fatalf("CommitPolicy[%q] = %v, want %d", key, n, want)
		}
	default:
		t.Fatalf("CommitPolicy[%q] has unexpected type %T (%v), want numeric", key, v, v)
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
	assertIntInMap(t, s.CommitPolicy, "message_count_threshold", 30)
	assertIntInMap(t, s.CommitPolicy, "pending_token_threshold", 50000)
	assertIntInMap(t, s.CommitPolicy, "idle_timeout_seconds", 1800)
	assertIntInMap(t, s.CommitPolicy, "min_commit_interval_seconds", 1200)
	assertIntInMap(t, s.CommitPolicy, "keep_recent_count", 0)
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
		t.Fatalf("CommitPolicy must marshal to JSON for EnsureSessionPolicy: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(bb, &decoded); err != nil {
		t.Fatal(err)
	}
	assertIntInMap(t, decoded, "message_count_threshold", 30)
	assertIntInMap(t, decoded, "idle_timeout_seconds", 1800)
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
	assertIntInMap(t, s.CommitPolicy, "message_count_threshold", 55)
	assertIntInMap(t, s.CommitPolicy, "pending_token_threshold", 50000)
	assertIntInMap(t, s.CommitPolicy, "idle_timeout_seconds", 1800)
	assertIntInMap(t, s.CommitPolicy, "min_commit_interval_seconds", 1200)
	assertIntInMap(t, s.CommitPolicy, "keep_recent_count", 0)

	put(`{"memory":{"openviking":{"recallTokenBudget":0,"recallTimeoutMs":-5,"personaTimeoutMs":"bad","openviking2":1,"commitPolicy":{"idle_timeout_seconds":120,"pending_token_threshold":-10,"keep_recent_count":7}}}}`)
	s2 := memories.OpenVikingSettingsFromDB(db)
	if s2.RecallTokenBudget != 1600 || s2.RecallTimeoutMs != 3000 || s2.PersonaTimeoutMs != 800 {
		t.Fatalf("invalid overrides not ignored to defaults: %+v", s2)
	}
	assertIntInMap(t, s2.CommitPolicy, "idle_timeout_seconds", 1800)
	assertIntInMap(t, s2.CommitPolicy, "pending_token_threshold", 50000)
	assertIntInMap(t, s2.CommitPolicy, "keep_recent_count", 7)

	put(`{"memory":{"openviking":{"commitPolicy":{"idle_timeout_seconds":0,"message_count_threshold":0}}}}`)
	s3 := memories.OpenVikingSettingsFromDB(db)
	assertIntInMap(t, s3.CommitPolicy, "idle_timeout_seconds", 0)
	assertIntInMap(t, s3.CommitPolicy, "message_count_threshold", 0)

	put(`{"memory":{"openviking":"not-an-object"}}`)
	assertDefaults(t, memories.OpenVikingSettingsFromDB(db))

	put(`{"memory":{}}`)
	assertDefaults(t, memories.OpenVikingSettingsFromDB(db))

	put(`not json`)
	assertDefaults(t, memories.OpenVikingSettingsFromDB(db))
}
