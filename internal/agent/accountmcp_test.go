package agent

import (
	"strings"
	"testing"
	"time"
)

func claudeAccountID(h *Hub) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.accounts {
		if a.Provider == "Claude" {
			return a.ID
		}
	}
	return ""
}

// mcpHub：Claude 的檢查程序換成測試執行檔扮演的假 CLI（fakeClaudeBG）；授權網址不真的開瀏覽器
func mcpHub(t *testing.T) (*Hub, *testView, string, *[]string) {
	h, tv := newTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_CLI", "claudebg")
	var opened []string
	old := openMcpAuthURL
	openMcpAuthURL = func(u string) { opened = append(opened, u) }
	t.Cleanup(func() { openMcpAuthURL = old })
	oldPoll, oldPending := mcpAuthPollInterval, mcpPendingPoll
	mcpAuthPollInterval, mcpPendingPoll = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { mcpAuthPollInterval, mcpPendingPoll = oldPoll, oldPending })
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	return h, tv, claudeAccountID(h), &opened
}

// mcpAccount：最近一則 mcp 訊息裡這個帳戶的項目符合條件
func (tv *testView) waitMcp(acc string, ok func(a map[string]any) bool, what string) map[string]any {
	tv.t.Helper()
	m := tv.wait(what, func(m map[string]any) bool {
		if m["type"] != "mcp" {
			return false
		}
		a := m["mcp"].(map[string]any)["accounts"].(map[string]any)[acc]
		am, _ := a.(map[string]any)
		return am != nil && ok(am)
	})
	return m["mcp"].(map[string]any)["accounts"].(map[string]any)[acc].(map[string]any)
}

func TestMcpCheckListsServers(t *testing.T) {
	_, tv, acc, _ := mcpHub(t)
	tv.send(map[string]any{"cmd": "mcpCheck"})
	tv.waitMcp(acc, func(a map[string]any) bool { return a["checking"] == true }, "檢查中")
	a := tv.waitMcp(acc, func(a map[string]any) bool { return a["checking"] == false && a["servers"] != nil }, "查到伺服器")
	servers := a["servers"].([]any)
	if len(servers) != 4 || a["error"] != nil || a["checkedAt"] == nil || a["safeMode"] != false {
		t.Fatalf("mcp：%v", a)
	}
	gh := servers[0].(map[string]any)
	if gh["name"] != "github" || gh["status"] != "connected" || gh["transport"] != "http" || gh["source"] != "user" || gh["tools"] != float64(3) {
		t.Fatalf("github：%v", gh)
	}
	if n := servers[1].(map[string]any); n["status"] != "needs-auth" || n["source"] != "claudeai" {
		t.Fatalf("notion：%v", n)
	}
	// pending 的每隔一下再問一次、最後以查到的為準
	if s := servers[2].(map[string]any); s["status"] != "connected" || s["source"] != "plugin" {
		t.Fatalf("slow：%v", s)
	}
	if b := servers[3].(map[string]any); b["status"] != "failed" || b["error"] != "Connection closed at x" {
		t.Fatalf("broken：%v", b)
	}
}

func TestMcpActionAuthenticateAndReconnect(t *testing.T) {
	_, tv, acc, opened := mcpHub(t)
	// 還沒查過：不認得
	tv.send(map[string]any{"cmd": "mcpAction", "accountId": acc, "server": "notion", "action": "authenticate"})
	tv.wait("找不到", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "找不到這個 MCP 伺服器")
	})
	tv.send(map[string]any{"cmd": "mcpCheck"})
	tv.waitMcp(acc, func(a map[string]any) bool { return a["servers"] != nil && a["checking"] == false }, "查到伺服器")

	tv.send(map[string]any{"cmd": "mcpAction", "accountId": acc, "server": "notion", "action": "authenticate"})
	tv.waitMcp(acc, func(a map[string]any) bool { return a["authorizing"] == "notion" }, "授權中")
	tv.wait("已授權", func(m map[string]any) bool {
		return m["type"] == "toast" && m["text"] == "MCP 伺服器「notion」已授權"
	})
	tv.waitMcp(acc, func(a map[string]any) bool {
		if a["authorizing"] != nil || a["servers"] == nil {
			return false
		}
		return a["servers"].([]any)[1].(map[string]any)["status"] == "connected"
	}, "授權完成後狀態更新")
	if len(*opened) != 1 || (*opened)[0] != "https://example.com/auth?x=1" {
		t.Fatalf("授權網址：%v", *opened)
	}

	// reconnect 連得上
	tv.send(map[string]any{"cmd": "mcpAction", "accountId": acc, "server": "github", "action": "reconnect"})
	tv.wait("連得上", func(m map[string]any) bool {
		return m["type"] == "toast" && m["text"] == "MCP 伺服器「github」連得上"
	})
	// reconnect 連不上：帶 CLI 的原因
	tv.send(map[string]any{"cmd": "mcpAction", "accountId": acc, "server": "broken", "action": "reconnect"})
	tv.wait("連不上", func(m map[string]any) bool {
		return m["type"] == "toast" && m["level"] == "error" && m["text"] == "MCP 伺服器「broken」還是連不上：Connection closed"
	})
}

func TestMcpShouldCheckInterval(t *testing.T) {
	now := int64(10_000_000)
	if !mcpShouldCheck(nil, now, false) {
		t.Fatal("沒查過要查")
	}
	if mcpShouldCheck(&accountMcpState{checkedAt: now - 1000}, now, false) {
		t.Fatal("5 分鐘內查過不重查")
	}
	if !mcpShouldCheck(&accountMcpState{checkedAt: now - 1000}, now, true) {
		t.Fatal("force 要查")
	}
	if !mcpShouldCheck(&accountMcpState{checkedAt: now - mcpMinInterval.Milliseconds()}, now, false) {
		t.Fatal("滿 5 分鐘要查")
	}
	if mcpShouldCheck(&accountMcpState{checking: true}, now, true) || mcpShouldCheck(&accountMcpState{authorizing: "x"}, now, true) {
		t.Fatal("正在查或授權時不查（連 force 也不）")
	}
}

func TestParseMcpRules(t *testing.T) {
	if _, ok := parseClaudeMcpStatus(map[string]any{}); ok {
		t.Fatal("沒有 mcpServers 要回 false")
	}
	list, _ := parseClaudeMcpStatus(map[string]any{"mcpServers": []any{map[string]any{"status": "connected"}, map[string]any{"name": "a"}}})
	if len(list) != 1 || list[0].Name != "a" || list[0].Status != "pending" {
		t.Fatalf("沒名字略過、沒狀態是 pending：%+v", list)
	}
	if safeAuthURL("javascript:alert(1)") != "" || safeAuthURL("file:///etc/passwd") != "" || safeAuthURL("/relative") != "" || safeAuthURL("http://a.b/c") == "" {
		t.Fatal("授權網址只收 http、https")
	}
	sv := parseCodexMcpServer(map[string]any{"name": "gh", "runtimeStatus": map[string]any{"status": "authenticationRequired"}, "authStatus": "notLoggedIn",
		"httpOrigin": "https://x", "pluginId": "p", "tools": map[string]any{"a": 1, "b": 2}, "toolsError": "壞了"})
	if sv.Status != "needs-auth" || sv.Transport != "http" || sv.Source != "plugin" || sv.Tools == nil || *sv.Tools != 2 || sv.AuthStatus != "notLoggedIn" || sv.Error != "壞了" {
		t.Fatalf("codex：%+v", sv)
	}
	if parseCodexMcpServer(map[string]any{"runtimeStatus": "connecting"}).Status != "starting" || parseCodexMcpServer(map[string]any{"runtimeStatus": "weird"}).Status != "unknown" {
		t.Fatal("codex 狀態對應")
	}
	// 渲染：最多 60 個、錯誤收成一行並截斷
	var many []mcpServer
	for i := 0; i < 70; i++ {
		many = append(many, mcpServer{Name: "s", Status: "failed", Error: strings.Repeat("字 ", 400)})
	}
	r := mcpRenderAccount(&accountMcpState{servers: many, hasServers: true}, false)
	got := r["servers"].([]map[string]any)
	if len(got) != mcpMaxServers || len([]rune(got[0]["error"].(string))) > mcpMaxErrorChars+1 {
		t.Fatalf("上限：%d %d", len(got), len([]rune(got[0]["error"].(string))))
	}
	if mcpRenderAccount(nil, true)["servers"] != nil {
		t.Fatal("沒查過 servers 是 null")
	}
}

func TestMcpActionBusyAccount(t *testing.T) {
	h, tv, acc, opened := mcpHub(t)
	tv.send(map[string]any{"cmd": "mcpCheck"})
	tv.waitMcp(acc, func(a map[string]any) bool { return a["servers"] != nil && a["checking"] == false }, "查到伺服器")
	h.mu.Lock()
	mcpOf(h).accounts[acc].checking = true // 正在檢查
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "mcpAction", "accountId": acc, "server": "notion", "action": "authenticate"})
	tv.wait("忙碌", func(m map[string]any) bool {
		return m["type"] == "toast" && m["text"] == "這個帳戶的 MCP 正在檢查或授權，請稍候"
	})
	if len(*opened) != 0 {
		t.Fatalf("忙碌時不能開授權頁：%v", *opened)
	}
}
