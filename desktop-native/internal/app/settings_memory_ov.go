package app

import (
	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/i18n"
	"github.com/yetone/alma/desktop-native/internal/theme"
)

func ovBilingual(en, zh string) string {
	if i18n.Language() == "zh" {
		return zh
	}
	return en
}

func (a *App) applyMemSource(st *memState, v string) {
	s := &a.sw
	s.set("memory.source", v)
	if v == "mcp" && s.str("memory.mcpServer") == "" && len(st.mcpServers) > 0 {
		s.set("memory.mcpServer", st.mcpServers[0])
	}
	s.pendingSourceRefresh = st
}

func ovExportExclusionNotice() string {
	return i18n.T("settings.memory.ovExportNotice", "OpenViking is the single authority for semantic memories and memory files. Alma data exports do not include OpenViking-resident memories; back up OpenViking itself or use the OpenViking export API.")
}

type ovFieldKind uint8

const (
	ovFieldText ovFieldKind = iota
	ovFieldSecret
	ovFieldNumber
)

type ovConfigField struct {
	path                    string
	labelKey, labelFallback string
	descKey, descFallback   string
	placeholder             string
	kind                    ovFieldKind
	lo, hi, scale           float64
	unit                    string
	unset                   bool
}

var ovConfigFieldTable = []ovConfigField{
	{path: "memory.openviking.baseUrl", labelKey: "ovBaseUrl", labelFallback: "OpenViking URL", descKey: "ovBaseUrlDesc", descFallback: "OpenViking server URL for memory recall and capture.", placeholder: "http://127.0.0.1:1933", kind: ovFieldText},
	{path: "memory.openviking.apiKey", labelKey: "ovAPIKey", labelFallback: "API Key", descKey: "ovAPIKeyDesc", descFallback: "OpenViking API key. Clear the field to remove the saved key.", placeholder: "API Key", kind: ovFieldSecret, unset: true},
	{path: "memory.openviking.account", labelKey: "ovAccount", labelFallback: "Account (optional)", descKey: "ovAccountDesc", descFallback: "OpenViking account namespace. Empty uses the server default account.", placeholder: "Account", kind: ovFieldText, unset: true},
	{path: "memory.openviking.user", labelKey: "ovUser", labelFallback: "User (optional)", descKey: "ovUserDesc", descFallback: "OpenViking user ID that owns memories. Empty uses the server default user.", placeholder: "User", kind: ovFieldText, unset: true},
	{path: "memory.openviking.personaTimeoutMs", labelKey: "ovPersonaTimeout", labelFallback: "Persona timeout (ms)", descKey: "ovPersonaTimeoutDesc", descFallback: "Max wait for persona profile context from OpenViking.", kind: ovFieldNumber, lo: 100, hi: 30000, scale: 1},
	{path: "memory.openviking.recallTimeoutMs", labelKey: "ovRecallTimeout", labelFallback: "Recall timeout (ms)", descKey: "ovRecallTimeoutDesc", descFallback: "Max wait for each OpenViking memory recall.", kind: ovFieldNumber, lo: 100, hi: 60000, scale: 1},
	{path: "memory.openviking.recallTokenBudget", labelKey: "ovRecallBudget", labelFallback: "Recall token budget", descKey: "ovRecallBudgetDesc", descFallback: "Max tokens of recalled OpenViking memories added to context per turn.", kind: ovFieldNumber, lo: 64, hi: 32000, scale: 1},
}

func ovConfigFieldRow(c *ui.Context, p *theme.Palette, s *settingsWindow, st *memState, f ovConfigField) {
	T := i18n.T
	title := T("settings.memory."+f.labelKey, f.labelFallback)
	desc := T("settings.memory."+f.descKey, f.descFallback)
	switch f.kind {
	case ovFieldNumber:
		s.numRow(c, p, "", f.path, title, desc, f.unit, f.lo, f.hi, f.scale)
	case ovFieldSecret:
		sRowOf(c.Key(f.path), p, sRowSpec{title: title, desc: desc, control: func() {
			ux23Mask(s.netSInput(c, p, f.path, f.placeholder, false, f.unset).Width(sTextW), st.ovShowKey).Label(title)
			ux23Reveal(c.Key("reveal"), p, &st.ovShowKey, swControlH)
		}})
	default:
		s.textRow(c, p, "", f.path, title, desc, f.placeholder, false, f.unset)
	}
}

func memOVConfigFields(c *ui.Context, p *theme.Palette, s *settingsWindow, st *memState) {
	for _, f := range ovConfigFieldTable {
		ovConfigFieldRow(c, p, s, st, f)
	}
	if st.stats != nil && st.stats.Extraction != nil && st.stats.Extraction.Error != "" {
		sBlock(c.Key("ov-error"), p, func() {
			memErrorBox(c, p, st.stats.Extraction.Error)
		})
	}
	sBlock(c.Key("ov-export"), p, func() {
		sHint(c, p, ovExportExclusionNotice(), 0)
	})
}
