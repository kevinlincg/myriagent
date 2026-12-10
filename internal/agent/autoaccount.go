package agent

import (
	"strings"
	"time"
)

// 新對話自動挑帳戶只在指定代理內選；手選帳戶仍走原有 newConversation。
// 候選只來自本機 h.accounts，不包含目錄裡 remoteOnly 的帳戶。
func (h *Hub) newAutoConversation(v *View, provider string, paneID any) {
	valid := false
	for _, p := range providerKeys {
		if p == provider {
			valid = true
			break
		}
	}
	if !valid || !h.providerAvailable(provider) {
		h.toastLevel(v, "請先選擇支援的代理種類", "error")
		return
	}
	if cli := h.clis[provider]; cli == nil || cli.path == "" {
		h.toastLevel(v, "這台電腦尚未安裝 "+switchProductName(provider)+" CLI，請先安裝", "error")
		return
	}
	model := "default"
	if configured := h.conversationDefault(provider).Model; configured != nil && strings.TrimSpace(*configured) != "" {
		model = *configured
	}
	now := h.switchNow()
	a, known := h.pickAutoAccount(provider, model, now)
	if a == nil {
		h.toastLevel(v, "沒有可自動選用的 "+switchProductName(provider)+" 帳戶：請確認登入、模型及額度；不會改用其他代理", "error")
		return
	}
	h.openNewConversation(v, a, model, paneID)
	label := orDefault(a.Label, a.ID)
	text := "已依目前用量自動選用「" + label + "」"
	if !known {
		text = "已自動選用「" + label + "」；用量尚未確認，實際額度以代理回應為準"
	}
	h.toast(v, text)
}

// 已確認的用量優先，未知或過期的快照只當備援；兩組都沿用現有換帳戶的重置時間與使用率排序。
func (h *Hub) pickAutoAccount(provider, model string, now time.Time) (*Account, bool) {
	var known, unknown []switchCandidate
	for _, c := range h.switchCandidates(now) {
		a := h.account(c.id)
		usageKnown := a != nil && a.rt.usage != nil && !a.rt.usage.Stale && a.rt.usage.Error == "" && a.rt.usage.FetchedAt > 0 && len(switchApplicable(c.windows, model, now)) > 0
		if usageKnown {
			known = append(known, c)
		} else {
			unknown = append(unknown, c)
		}
	}
	if choice := switchChoose(provider, "", model, known, h.sw().exhausted, now, false); choice != nil {
		return h.account(choice.id), true
	}
	if choice := switchChoose(provider, "", model, unknown, h.sw().exhausted, now, false); choice != nil {
		return h.account(choice.id), false
	}
	return nil, false
}
