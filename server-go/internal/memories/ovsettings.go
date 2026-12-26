package memories

import (
	"database/sql"
	"math"
	"strings"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

type OpenVikingSettings struct {
	BaseURL           string
	APIKey            string
	Account           string
	User              string
	RecallTokenBudget int
	RecallTimeoutMs   int
	PersonaTimeoutMs  int
	CommitPolicy      OpenVikingCommitPolicy
}

type OpenVikingCommitPolicy struct {
	MessageCountThreshold    int `json:"message_count_threshold"`
	PendingTokenThreshold    int `json:"pending_token_threshold"`
	IdleTimeoutSeconds       int `json:"idle_timeout_seconds"`
	MinCommitIntervalSeconds int `json:"min_commit_interval_seconds"`
	KeepRecentCount          int `json:"keep_recent_count"`
}

func (p OpenVikingCommitPolicy) Map() map[string]any {
	return map[string]any{
		"message_count_threshold":     p.MessageCountThreshold,
		"pending_token_threshold":     p.PendingTokenThreshold,
		"idle_timeout_seconds":        p.IdleTimeoutSeconds,
		"min_commit_interval_seconds": p.MinCommitIntervalSeconds,
		"keep_recent_count":           p.KeepRecentCount,
	}
}

func DefaultOpenVikingSettings() OpenVikingSettings {
	return OpenVikingSettings{
		BaseURL:           "http://127.0.0.1:1933",
		RecallTokenBudget: 1600,
		RecallTimeoutMs:   3000,
		PersonaTimeoutMs:  800,
		CommitPolicy: OpenVikingCommitPolicy{
			MessageCountThreshold:    30,
			PendingTokenThreshold:    50000,
			IdleTimeoutSeconds:       1800,
			MinCommitIntervalSeconds: 1200,
			KeepRecentCount:          0,
		},
	}
}

func ParseOpenVikingSettings(raw any) OpenVikingSettings {
	s := DefaultOpenVikingSettings()
	if v, ok := settingField(raw, "baseUrl"); ok {
		if str, ok := v.(string); ok && strings.TrimSpace(str) != "" {
			s.BaseURL = strings.TrimRight(strings.TrimSpace(str), "/")
		}
	}
	if v, ok := settingField(raw, "apiKey"); ok {
		if str, ok := v.(string); ok {
			s.APIKey = str
		}
	}
	if v, ok := settingField(raw, "account"); ok {
		if str, ok := v.(string); ok {
			s.Account = str
		}
	}
	if v, ok := settingField(raw, "user"); ok {
		if str, ok := v.(string); ok {
			s.User = str
		}
	}
	if v, ok := settingField(raw, "recallTokenBudget"); ok {
		if n, ok := positiveInt(v); ok && n >= 64 && n <= 32000 {
			s.RecallTokenBudget = n
		}
	}
	if v, ok := settingField(raw, "recallTimeoutMs"); ok {
		if n, ok := positiveInt(v); ok {
			s.RecallTimeoutMs = n
		}
	}
	if v, ok := settingField(raw, "personaTimeoutMs"); ok {
		if n, ok := positiveInt(v); ok {
			s.PersonaTimeoutMs = n
		}
	}

	cp, ok := settingField(raw, "commitPolicy")
	if !ok {
		return s
	}
	for _, pair := range [][2]string{
		{"message_count_threshold", "messageCountThreshold"},
		{"pending_token_threshold", "pendingTokenThreshold"},
		{"idle_timeout_seconds", "idleTimeoutSeconds"},
		{"min_commit_interval_seconds", "minCommitIntervalSeconds"},
		{"keep_recent_count", "keepRecentCount"},
	} {
		v, ok := settingField(cp, pair[0])
		if !ok {
			v, ok = settingField(cp, pair[1])
		}
		if !ok {
			continue
		}
		n, ok := nonNegInt(v)
		if !ok {
			continue
		}
		if pair[0] == "idle_timeout_seconds" && n != 0 && n < 300 {
			continue
		}
		switch pair[0] {
		case "message_count_threshold":
			s.CommitPolicy.MessageCountThreshold = n
		case "pending_token_threshold":
			s.CommitPolicy.PendingTokenThreshold = n
		case "idle_timeout_seconds":
			s.CommitPolicy.IdleTimeoutSeconds = n
		case "min_commit_interval_seconds":
			s.CommitPolicy.MinCommitIntervalSeconds = n
		case "keep_recent_count":
			s.CommitPolicy.KeepRecentCount = n
		}
	}
	return s
}

func OpenVikingSettingsFromDB(db *sql.DB) OpenVikingSettings {
	if db == nil {
		return DefaultOpenVikingSettings()
	}
	return ParseOpenVikingSettings(memSetting(db, "openviking", nil))
}

func settingField(obj any, key string) (any, bool) {
	if o, ok := jsonx.AsObject(obj); ok {
		return o.Get(key)
	}
	if m, ok := obj.(map[string]any); ok {
		v, found := m[key]
		return v, found
	}
	return nil, false
}

func positiveInt(v any) (int, bool) {
	n, ok := numericInt(v)
	return n, ok && n > 0
}

func nonNegInt(v any) (int, bool) {
	n, ok := numericInt(v)
	return n, ok && n >= 0
}

func numericInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if math.Trunc(x) != x || x < 0 || x > math.MaxInt32 {
			return 0, false
		}
		return int(x), true
	case int:
		return x, x >= 0 && x <= math.MaxInt32
	case int64:
		return int(x), x >= 0 && x <= math.MaxInt32
	default:
		return 0, false
	}
}
