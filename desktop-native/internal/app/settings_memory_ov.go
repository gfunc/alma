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
	return ovBilingual(
		"OpenViking is the single authority for semantic memories and memory files. Alma data exports do not include OpenViking-resident memories; back up OpenViking itself or use the OpenViking export API.",
		"OpenViking 是语义记忆和记忆文件的唯一权威来源。Alma 数据导出 ZIP 不包含 OpenViking 中的记忆；请直接备份 OpenViking 或使用 OpenViking 导出接口。")
}

func memOVConfigFields(c *ui.Context, p *theme.Palette, s *settingsWindow, st *memState) {
	ui.Column(c.Key("ov-config")).Gap(sgStackY).Margin(sgCardGap, 0, 0, 0).Children(func() {
		ui.Column(c.Key("f-base")).Gap(sgTextY).Children(func() {
			sLabel(c, p, "OpenViking URL")
			s.netSInput(c, p, "memory.openviking.baseUrl", "OpenViking URL", false, false)
		})
		ui.Column(c.Key("f-key")).Gap(sgTextY).Children(func() {
			sLabel(c, p, "API Key")
			s.netSInput(c, p, "memory.openviking.apiKey", "API Key", true, true)
		})
		ui.Column(c.Key("f-acc")).Gap(sgTextY).Children(func() {
			sLabel(c, p, ovBilingual("Account (optional)", "Account（可选）"))
			s.netSInput(c, p, "memory.openviking.account", "Account", false, true)
		})
		ui.Column(c.Key("f-user")).Gap(sgTextY).Children(func() {
			sLabel(c, p, ovBilingual("User (optional)", "User（可选）"))
			s.netSInput(c, p, "memory.openviking.user", "User", false, true)
		})
		ui.Column(c.Key("f-pt")).Gap(sgTextY).Children(func() {
			sLabel(c, p, ovBilingual("Persona timeout (ms)", "档案读取超时 (ms)"))
			s.netSNumber(c.Key("n-pt"), p, "memory.openviking.personaTimeoutMs", "Persona timeout (ms)", "", 100, 30000, 1)
		})
		ui.Column(c.Key("f-rt")).Gap(sgTextY).Children(func() {
			sLabel(c, p, ovBilingual("Recall timeout (ms)", "召回超时 (ms)"))
			s.netSNumber(c.Key("n-rt"), p, "memory.openviking.recallTimeoutMs", "Recall timeout (ms)", "", 100, 60000, 1)
		})
		ui.Column(c.Key("f-rb")).Gap(sgTextY).Children(func() {
			sLabel(c, p, ovBilingual("Recall token budget", "召回 Token 预算"))
			s.netSNumber(c.Key("n-rb"), p, "memory.openviking.recallTokenBudget", "Recall token budget", "", 64, 32000, 1)
		})
		if st.stats != nil && st.stats.Extraction != nil && st.stats.Extraction.Error != "" {
			memErrorBox(c, p, st.stats.Extraction.Error)
		}
		sHint(c, p, ovExportExclusionNotice(), 0)
	})
}
