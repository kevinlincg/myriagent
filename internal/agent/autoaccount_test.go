package agent

import (
	"strings"
	"testing"
	"time"
)

func autoAccountTestSetup(t *testing.T) (*Hub, *testView, time.Time) {
	t.Helper()
	h, tv := newTestHub(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h.mu.Lock()
	h.accounts = nil
	h.sw().clock = func() time.Time { return now }
	h.mu.Unlock()
	return h, tv, now
}
func autoAccountTestAccount(id, provider string, percent float64, reset time.Time) *Account {
	return &Account{ID: id, Provider: provider, Label: id, status: "ready", rt: accountRuntime{usage: &usageSnapshot{FetchedAt: reset.Add(-time.Hour).UnixMilli(), Windows: []usageWindow{{Key: usageSessionKey, Percent: percent, ResetsAt: reset.UnixMilli()}}}}}
}
func TestAutoAccountChoosesSameProviderAndPreservesModel(t *testing.T) {
	h, tv, now := autoAccountTestSetup(t)
	h.mu.Lock()
	h.accounts = []*Account{
		autoAccountTestAccount("full", "Claude", 100, now.Add(time.Hour)),
		autoAccountTestAccount("late", "Claude", 10, now.Add(3*time.Hour)),
		autoAccountTestAccount("early", "Claude", 80, now.Add(2*time.Hour)),
		autoAccountTestAccount("expired", "Claude", 10, now.Add(time.Minute)),
		autoAccountTestAccount("model", "Claude", 10, now.Add(time.Minute)),
		autoAccountTestAccount("recent", "Claude", 10, now.Add(time.Minute)),
		autoAccountTestAccount("codex", "Codex", 0, now.Add(time.Minute)),
	}
	h.accounts[2].models = []Option{{Value: "wanted"}}
	h.accounts[3].rt.loginExpiresAt = now.Add(-time.Second).UnixMilli()
	h.accounts[4].models = []Option{{Value: "other"}}
	h.sw().exhausted["recent"] = now.Add(time.Hour)
	h.settings.LastAccount = "full"
	h.settings.LastModel["early"] = "wrong-account-model"
	h.settings.Values["conversationDefaults"] = map[string]any{"Claude": map[string]any{"model": "wanted", "permission": "Plan"}}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "newConversation", "autoAccount": true, "provider": "Claude", "accountId": "full", "paneId": "auto-pane"})
	m := tv.wait("自動開新對話", func(m map[string]any) bool { return m["type"] == "conversation" })
	hd := m["header"].(map[string]any)
	if hd["accountId"] != "early" || hd["model"] != "wanted" || hd["permission"] != "Plan" || m["paneId"] != "auto-pane" {
		t.Fatalf("自動選擇或模型不一致：%v", hd)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[hd["id"].(string)]
	if !c.Meta.IsDraft || c.running || c.sess != nil || c.proc != nil {
		t.Fatal("開草稿不能啟動代理")
	}
	if h.settings.LastAccount != "full" {
		t.Fatal("只開草稿不能改上次正式使用帳號")
	}
}
func TestAutoAccountUnknownQuotaIsFallbackAndLabelled(t *testing.T) {
	h, tv, now := autoAccountTestSetup(t)
	unknown := &Account{ID: "unknown", Provider: "Claude", Label: "unknown", status: "ready"}
	known := autoAccountTestAccount("known", "Claude", 90, now.Add(time.Hour))
	known.rt.usage.Windows[0].ResetsAt = 0
	h.mu.Lock()
	h.accounts = []*Account{unknown, known}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "newConversation", "autoAccount": true, "provider": "Claude"})
	m := tv.wait("已知額度優先", func(m map[string]any) bool { return m["type"] == "conversation" })
	if m["header"].(map[string]any)["accountId"] != "known" {
		t.Fatal("不可把未知用量當零使用量搶先")
	}
	h.mu.Lock()
	h.accounts = []*Account{unknown}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "newConversation", "autoAccount": true, "provider": "Claude"})
	tv.wait("未知額度提示", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(str(m, "text"), "用量尚未確認")
	})
}
func TestAutoAccountDoesNotCrossProviderOrOpenUnavailable(t *testing.T) {
	h, tv, now := autoAccountTestSetup(t)
	h.mu.Lock()
	h.accounts = []*Account{autoAccountTestAccount("full", "Claude", 100, now.Add(time.Hour)), autoAccountTestAccount("codex", "Codex", 0, now.Add(time.Hour))}
	h.settings.Values["autoSwitchCrossProvider"] = true
	h.mu.Unlock()
	for _, provider := range []string{"Claude", "unknown", "Codex"} {
		tv.send(map[string]any{"cmd": "newConversation", "autoAccount": true, "provider": provider})
		tv.wait("沒有候選或CLI", func(m map[string]any) bool { return m["type"] == "toast" && m["level"] == "error" })
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.convs) != 0 {
		t.Fatal("全部不可用不能退回耗盡、跨代理或未安裝的帳號")
	}
}
func TestAutoAccountSingleCodexAndManualSelectionUnchanged(t *testing.T) {
	h, tv, now := autoAccountTestSetup(t)
	h.mu.Lock()
	h.clis["Codex"] = &cliInfo{path: "test-codex"}
	h.settings.LastModel["full"] = "manual-model"
	h.accounts = []*Account{autoAccountTestAccount("full", "Claude", 100, now.Add(time.Hour)), autoAccountTestAccount("only", "Codex", 20, now.Add(time.Hour))}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "newConversation", "autoAccount": true, "provider": "Codex"})
	tv.wait("Codex單帳號", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "conversation" && hd["accountId"] == "only"
	})
	tv.send(map[string]any{"cmd": "newConversation", "accountId": "full"})
	tv.wait("手選帳號不被自動挑選覆蓋", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "conversation" && hd["accountId"] == "full" && hd["model"] == "manual-model"
	})
}

func TestAutoAccountStaleQuotaStillRespectsExhaustion(t *testing.T) {
	h, _, now := autoAccountTestSetup(t)
	full := autoAccountTestAccount("stale-full", "Claude", 100, now.Add(time.Hour))
	full.rt.usage.Stale = true
	full.rt.usage.Error = "暫時查不到"
	fallback := &Account{ID: "unknown", Provider: "Claude", Label: "unknown", status: "ready"}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.accounts = []*Account{full, fallback}
	a, known := h.pickAutoAccount("Claude", "default", now)
	if a != fallback || known {
		t.Fatal("過期快照仍滿額，不能把它當未知而重選")
	}
	h.accounts = []*Account{full}
	if a, _ := h.pickAutoAccount("Claude", "default", now); a != nil {
		t.Fatal("滿額且未重置時不能選")
	}
	full.rt.usage.Windows[0].ResetsAt = now.Add(-time.Second).UnixMilli()
	if a, known := h.pickAutoAccount("Claude", "default", now); a != full || known {
		t.Fatal("重置已過可試用，但不能假稱用量已確認")
	}
	h.sw().exhausted[full.ID] = now.Add(time.Hour)
	if a, _ := h.pickAutoAccount("Claude", "default", now); a != nil {
		t.Fatal("本機記住的未到期耗盡標記也要尊重")
	}
}

func TestAutoAccountIgnoresUnusableLoginAndModelScopedUnknown(t *testing.T) {
	h, _, now := autoAccountTestSetup(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, status := range []string{"notInstalled", "notLoggedIn", "apiKey", "checking"} {
		h.accounts = []*Account{{ID: "unusable", Provider: "Claude", status: status}}
		if a, _ := h.pickAutoAccount("Claude", "default", now); a != nil {
			t.Fatalf("不能挑選 %s 帳號", status)
		}
	}
	scoped := autoAccountTestAccount("scoped", "Claude", 100, now.Add(time.Hour))
	scoped.rt.usage.Windows[0].Key = "weekly:opus"
	h.accounts = []*Account{scoped}
	if a, known := h.pickAutoAccount("Claude", "sonnet", now); a != scoped || known {
		t.Fatal("非本模型的時間窗不能算已確認用量")
	}
}

func TestAutoAccountDefaultModelDoesNotInheritAccountLastModel(t *testing.T) {
	h, tv, now := autoAccountTestSetup(t)
	h.mu.Lock()
	h.accounts = []*Account{autoAccountTestAccount("only", "Claude", 10, now.Add(time.Hour))}
	h.settings.LastModel["only"] = "different-model"
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "newConversation", "autoAccount": true, "provider": "Claude"})
	m := tv.wait("代理預設模型", func(m map[string]any) bool { return m["type"] == "conversation" })
	if m["header"].(map[string]any)["model"] != "default" {
		t.Fatal("自動挑帳戶後不能改用該帳戶的上次模型")
	}
}
