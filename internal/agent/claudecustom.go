package agent

import (
	"strings"
)

// Claude 對話的主代理與輸出風格（輸入列的「代理」「風格」選單；web-protocol 的 Header.agent／agents／outputStyle／outputStyles、
// setAgent、setOutputStyle；C# AgentHub.ClaudeCustomizations.cs、ClaudeCustomizationRules.cs）。清單是各帳戶上次 CLI 在 initialize 回報的；
// 主代理只在啟動時套用（換了下一則訊息重開程序、續接同一個 session），輸出風格對活著的程序以 apply_flag_settings 立即套用
// （沒套上的下一次啟動生效）。清單存在設定檔（settings.json 的 claudeAgents、outputStyles，以帳戶 id 為鍵）

const defaultMainAgent = "claude" // Claude 內建的預設主代理（不帶 --agent 就是它）

type namedOption struct{ Value, Description string }

func init() {
	registerCommand("setAgent", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.setAgent(v, c, str(msg, "agent"))
		}
	})
	registerCommand("setOutputStyle", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.setOutputStyle(v, c, str(msg, "style"))
		}
	})
	// 換了主代理而這一輪還在執行：結束後才重開程序（下一則訊息以新的代理續接同一個 session）
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		if c.agentDirty {
			c.agentDirty = false
			h.closeSession(c)
		}
	})
}

// normalizeAgent：null、空字串、"default"、內建的 "claude" 都是預設主代理（不帶 --agent）
func normalizeAgent(a string) string {
	a = strings.TrimSpace(a)
	if a == "" || strings.EqualFold(a, "default") || a == defaultMainAgent {
		return ""
	}
	return a
}

// normalizeStyle：空字串＝照帳戶的設定（不帶 outputStyle）；其他原樣（風格名稱分大小寫）
func normalizeStyle(s string) string { return strings.TrimSpace(s) }

// validAgentName：自訂代理名稱：外掛的帶命名空間（autopilot:debugger），只收英數字與 . _ - :，最多 128 字
func validAgentName(name string) bool {
	if strings.TrimSpace(name) == "" || len(name) > 128 {
		return false
	}
	for _, ch := range name {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-' || ch == ':') {
			return false
		}
	}
	return true
}

// agentForLaunch：啟動時要帶的值：沒選、名稱不合格時不帶；這個帳戶回報過清單而清單裡沒有它時也不帶
// （換到另一個帳戶、外掛被移除——帶了不存在的名稱 CLI 怎麼處理沒有保證，寧可用預設）。還沒回報過清單的帳戶照帶
func agentForLaunch(agent string, known []namedOption) string {
	a := normalizeAgent(agent)
	if a == "" || !validAgentName(a) {
		return ""
	}
	if len(known) > 0 {
		for _, k := range known {
			if k.Value == a {
				return a
			}
		}
		return ""
	}
	return a
}

// styleForLaunch：同 agentForLaunch：輸出風格
func styleForLaunch(style string, known []string) string {
	s := normalizeStyle(style)
	if s == "" || len(s) > 100 {
		return ""
	}
	if len(known) > 0 {
		for _, k := range known {
			if k == s {
				return s
			}
		}
		return ""
	}
	return s
}

// parseClaudeAgents：initialize 回應的 agents（[{name, description, model}]）→ 自訂主代理的清單：claude 是內建的預設主代理（不列），
// 沒有名字或名字不合格的略過，照 CLI 的順序、同名只留第一個
func parseClaudeAgents(resp map[string]any) []namedOption {
	var list []namedOption
	arr, _ := resp["agents"].([]any)
	for _, x := range arr {
		m, _ := x.(map[string]any)
		name := strings.TrimSpace(str(m, "name"))
		if name == "" || !validAgentName(name) || name == defaultMainAgent {
			continue
		}
		dup := false
		for _, e := range list {
			dup = dup || e.Value == name
		}
		if dup {
			continue
		}
		desc := strings.Join(strings.Fields(str(m, "description")), " ")
		if r := []rune(desc); len(r) > 300 {
			desc = string(r[:300])
		}
		list = append(list, namedOption{name, desc})
	}
	return list
}

// parseOutputStyles：initialize 回應的 available_output_styles（字串陣列）
func parseOutputStyles(resp map[string]any) []string {
	var list []string
	seen := map[string]bool{}
	arr, _ := resp["available_output_styles"].([]any)
	for _, x := range arr {
		s, _ := x.(string)
		s = strings.TrimSpace(s)
		if s != "" && len(s) <= 100 && !seen[s] {
			seen[s] = true
			list = append(list, s)
		}
	}
	return list
}

// ---- 清單的存取（settings.json） ----

func (h *Hub) claudeAgentList(acct string) []namedOption {
	all, _ := h.settings.Values["claudeAgents"].(map[string]any)
	arr, _ := all[acct].([]any)
	var out []namedOption
	for _, x := range arr {
		if m, ok := x.(map[string]any); ok {
			out = append(out, namedOption{str(m, "value"), str(m, "description")})
		}
	}
	return out
}

func (h *Hub) claudeAgentNames(acct string) []namedOption { return h.claudeAgentList(acct) }

func (h *Hub) claudeOutputStyles(acct string) []string {
	all, _ := h.settings.Values["outputStyles"].(map[string]any)
	arr, _ := all[acct].([]any)
	var out []string
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sameAgents(a, b []namedOption) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// claudeInitialized：CLI 的 initialize 回應來了（ensureSession 呼叫；持有 h.mu）：記下這個帳戶的主代理與輸出風格清單，變了才存檔、重送標頭
func (h *Hub) claudeInitialized(a *Account, resp map[string]any) {
	agents, styles := parseClaudeAgents(resp), parseOutputStyles(resp)
	if sameAgents(h.claudeAgentList(a.ID), agents) && sameStrings(h.claudeOutputStyles(a.ID), styles) {
		return
	}
	as, _ := h.settings.Values["claudeAgents"].(map[string]any)
	if as == nil {
		as = map[string]any{}
	}
	arr := []any{}
	for _, x := range agents {
		arr = append(arr, map[string]any{"value": x.Value, "description": x.Description})
	}
	as[a.ID] = arr
	h.settings.Values["claudeAgents"] = as
	ss, _ := h.settings.Values["outputStyles"].(map[string]any)
	if ss == nil {
		ss = map[string]any{}
	}
	sa := []any{}
	for _, s := range styles {
		sa = append(sa, s)
	}
	ss[a.ID] = sa
	h.settings.Values["outputStyles"] = ss
	h.saveSettings()
	for _, c := range h.convs {
		if c.Meta.AccountID == a.ID {
			c.dirtyHeader = true
		}
	}
}

// fillClaudeCustomizations：標頭的 Claude 主代理與輸出風格（精簡模式的帳戶不給）
func (h *Hub) fillClaudeCustomizations(c *Conv, hd *Header) {
	a := h.account(c.Meta.AccountID)
	if a != nil && a.SafeMode {
		return
	}
	hd.Agent = orDefault(c.Meta.Agent, "default")
	agents := h.claudeAgentList(c.Meta.AccountID)
	if len(agents) > 0 || c.Meta.Agent != "" {
		items := []map[string]any{{"value": "default", "label": "預設", "description": "Claude Code 內建的主代理"}}
		for _, x := range agents {
			items = append(items, map[string]any{"value": x.Value, "label": x.Value, "description": nilIfEmpty(x.Description)})
		}
		hd.Agents = items
	}
	if c.Meta.OutputStyle != "" {
		hd.OutputStyle = c.Meta.OutputStyle
	}
	styles := h.claudeOutputStyles(c.Meta.AccountID)
	if styles == nil {
		styles = []string{}
	}
	hd.OutputStyles = styles
}

// setAgent（setAgent）：Claude 的主代理：隨時可以換，下一則訊息起生效（程序重開、續接同一個 session）。
// Antigravity 的自訂代理（首輪建立時帶 --agent）在 agyworkspace_hub.go：其他代理種類忽略
func (h *Hub) setAgent(v *View, c *Conv, agent string) {
	if c.Meta.Provider == "Antigravity" {
		h.setAgyAgent(v, c, agent)
		return
	}
	if c.Meta.Provider != "Claude" {
		return
	}
	if a := h.account(c.Meta.AccountID); a != nil && a.SafeMode {
		h.toast(v, "這個帳戶開啟了精簡模式，不載入自訂代理")
		return
	}
	n := normalizeAgent(agent)
	if n != "" && !validAgentName(n) {
		return
	}
	if known := h.claudeAgentList(c.Meta.AccountID); n != "" && len(known) > 0 {
		found := false
		for _, k := range known {
			found = found || k.Value == n
		}
		if !found {
			h.toast(v, "這個帳戶沒有「"+n+"」這個代理")
			return
		}
	}
	if c.Meta.Agent == n {
		return
	}
	c.Meta.Agent = n
	c.needSave = true
	c.dirtyHeader = true
	if c.running {
		c.agentDirty = true
		h.toast(v, "主代理從下一則訊息起生效")
	} else if !c.Meta.IsDraft {
		h.closeSession(c) // 下一則訊息以新的代理續接
	}
}

// setOutputStyle（setOutputStyle）：Claude 的輸出風格（空＝照帳戶的設定）；活著的程序立即套用（apply_flag_settings）
func (h *Hub) setOutputStyle(v *View, c *Conv, style string) {
	if c.Meta.Provider != "Claude" {
		return
	}
	n := normalizeStyle(style)
	if n != "" {
		known := h.claudeOutputStyles(c.Meta.AccountID)
		ok := len(n) <= 100
		if ok && len(known) > 0 {
			ok = false
			for _, k := range known {
				ok = ok || k == n
			}
		}
		if !ok {
			h.toast(v, "這個帳戶沒有「"+n+"」這個輸出風格")
			return
		}
	}
	if c.Meta.OutputStyle == n {
		return
	}
	c.Meta.OutputStyle = n
	c.needSave = true
	c.dirtyHeader = true
	// 活著的程序立即套用（回到「照設定」要拿掉旗標的設定，下一次啟動才準：關掉程序）
	if c.sess != nil && c.sess.Alive() {
		if n != "" {
			_ = c.sess.ControlAsync(map[string]any{"subtype": "apply_flag_settings", "settings": map[string]any{"outputStyle": n}})
		} else if !c.running {
			h.closeSession(c)
		} else {
			c.agentDirty = true
		}
	}
}
