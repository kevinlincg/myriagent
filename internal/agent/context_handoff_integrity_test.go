package agent

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// 交接標記存在但不可讀或不合格時，不能把它當成沒有交接需求而裸送。
func TestContextHandoffPendingIntegrityBlocksBareSend(t *testing.T) {
	cases := []struct {
		name   string
		damage func(*testing.T, *Hub, *Conv, *Account)
	}{
		{"損壞JSON", func(t *testing.T, h *Hub, c *Conv, _ *Account) {
			if err := os.WriteFile(contextHandoffPath(h, c), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"標記是目錄", func(t *testing.T, h *Hub, c *Conv, _ *Account) {
			path := contextHandoffPath(h, c)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{"超過大小上限", func(t *testing.T, h *Hub, c *Conv, _ *Account) {
			if err := os.WriteFile(contextHandoffPath(h, c), []byte(strings.Repeat(" ", 4097)), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"帳號不符", func(t *testing.T, h *Hub, c *Conv, a *Account) {
			b, _ := json.Marshal(contextHandoffPending{AccountID: "另一個帳號", Provider: a.Provider})
			if err := os.WriteFile(contextHandoffPath(h, c), b, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"代理種類不符", func(t *testing.T, h *Hub, c *Conv, a *Account) {
			b, _ := json.Marshal(contextHandoffPending{AccountID: a.ID, Provider: "另一種代理"})
			if err := os.WriteFile(contextHandoffPath(h, c), b, 0600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, v, c, _, target := contextIntegrationFixture(t, "Claude", "Codex")
			h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID})
			waitCond(t, h, "建立完整交接後已切換帳號", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
			h.mu.Lock()
			defer h.mu.Unlock()
			tc.damage(t, h, c, target)
			text, err := h.withConversationHandoff(c, "不能裸送的新要求")
			if err == nil || text != "" {
				t.Fatalf("不合格交接標記必須停送，不能回傳未帶完整上下文的文字：text=%q err=%v", text, err)
			}
		})
	}
}

func TestContextHandoffNoPendingMarkerKeepsOrdinarySend(t *testing.T) {
	h, _, c, _, _ := contextIntegrationFixture(t, "Claude", "Codex")
	h.mu.Lock()
	defer h.mu.Unlock()
	text, err := h.withConversationHandoff(c, "一般新要求")
	if err != nil || text != "一般新要求" {
		t.Fatalf("真正沒有交接標記時仍應保留普通送出：%q %v", text, err)
	}
}

func TestContextHandoffGoalSurvivesRepeatedAccountChanges(t *testing.T) {
	h, v, c, _, second := contextIntegrationFixture(t, "Claude", "Codex")
	originalGoal := "目標唯一識別：" + strings.Repeat("保留完整目標而不是新CLI的啟用狀態。", 70) + "目標末尾不可截斷"
	h.mu.Lock()
	c.goal = originalGoal
	third := &Account{ID: "context-third", Label: "第三帳戶", Provider: "Grok", ConfigDir: t.TempDir(), status: "ready"}
	h.accounts = append(h.accounts, third)
	h.mu.Unlock()
	for _, target := range []*Account{second, third} {
		h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID})
		waitCond(t, h, "連續切換完成", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
		h.mu.Lock()
		result, err := h.loadConversationHandoff(c)
		if err != nil {
			h.mu.Unlock()
			t.Fatal(err)
		}
		archive, _, markdown := handoffReadArchive(t, result)
		found := false
		for _, item := range archive.Items {
			if item != nil && item.Kind == "Notice" && item.NoticeKind == "handoffGoal" && item.Text == originalGoal {
				found = true
			}
		}
		if !found || !strings.Contains(markdown, "目標末尾不可截斷") {
			h.mu.Unlock()
			t.Fatal("連續換帳戶不能丟失完整歷史目標")
		}
		if c.goal != "" {
			h.mu.Unlock()
			t.Fatal("歷史目標保存不能假稱新CLI已啟用goal")
		}
		// 第一代包建立時runtime goal仍在；之後包必須由歷史Notice提供可見的目標引用。
		if target == third && !strings.Contains(result.Prompt, "最近交接前的目標") {
			h.mu.Unlock()
			t.Fatal("新交接索引應提示可讀的歷史目標")
		}
		h.mu.Unlock()
	}
}

// 等背景程序完成的換帳戶請求，不能讓既有或新加入的佇列先在舊帳戶啟動。
func TestContextHandoffBackgroundWaitKeepsQueueUntilTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MYRIAGENT_FAKE_CLI", "claude-quota")
	t.Setenv("MYRIAGENT_FAKE_QUOTA", "")
	h, v, c, source, target := contextIntegrationFixture(t, "Claude", "Claude")
	t.Cleanup(h.shutdown)
	h.mu.Lock()
	c.running = true
	c.queue = []QueuedMessage{{ID: "before", Text: "背景完成後才執行第一則"}}
	program := bgProgram{Pid: 777, Name: "等待中的背景工作", Start: 123}
	st := h.bg()
	st.scan = bgScan{Programs: map[string][]bgProgram{c.Meta.ID: {program}}}
	st.confirmed[program.id()] = true
	h.mu.Unlock()
	h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID, "when": "turnEnd"})
	h.mu.Lock()
	h.endTurn(c)
	if !contextSwitchWaiting(c) || c.Meta.AccountID != source.ID || c.running || len(c.queue) != 1 || h.alive(c) {
		h.mu.Unlock()
		t.Fatal("背景尚在執行時，第一則佇列必須留在等待狀態")
	}
	h.mu.Unlock()
	for _, mode := range []string{"", "queue"} {
		h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "等待中的新要求" + mode, "sendMode": mode})
	}
	h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "不得在舊帳戶引導", "sendMode": "steer"})
	h.mu.Lock()
	if c.Meta.AccountID != source.ID || c.running || len(c.queue) != 3 || h.alive(c) {
		h.mu.Unlock()
		t.Fatal("等待期間新送出應排隊，引導應拒絕，不能啟動舊帳戶")
	}
	for _, item := range c.Items {
		if item.Kind == "User" && strings.Contains(item.Text, "背景完成後才執行第一則") {
			h.mu.Unlock()
			t.Fatal("背景未完成就已取出排隊訊息")
		}
	}
	st.scan.Programs[c.Meta.ID] = nil
	h.finishRequestedContextSwitch(c)
	h.mu.Unlock()
	waitCond(t, h, "背景完成後在目標帳戶完成佇列", func() bool {
		return c.Meta.AccountID == target.ID && !contextHandoffActive(c) && !c.running && len(c.queue) == 0
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	found := false
	for _, item := range c.Items {
		if item.Kind == "Assistant" && strings.Contains(item.Text, "背景完成後才執行第一則") {
			found = true
		}
	}
	if !found {
		t.Fatal("目標帳戶應接續處理原本排隊的要求")
	}
}

// 已排程的控制操作在取得鎖後，仍必須重新核對交接狀態與對話身分。
func TestContextHandoffCodexControlGuardNeverStartsStaleProcess(t *testing.T) {
	for _, guard := range []string{"交接中", "已換代理", "舊帳號快照"} {
		t.Run(guard, func(t *testing.T) {
			h, tv, logPath := newCodexTestHub(t)
			id := tv.newCodexDraft()
			h.mu.Lock()
			c := h.convs[id]
			snap := h.codexControlSnapshot(c)
			before, _ := os.ReadFile(logPath)
			switch guard {
			case "交接中":
				contextHandoffBusy.Store(c, true)
				t.Cleanup(func() { contextHandoffBusy.Delete(c) })
			case "已換代理":
				c.Meta.Provider = "Claude"
			case "舊帳號快照":
				snap.accountID = "已切走的帳戶"
			}
			h.mu.Unlock()
			result, err := h.codexControlRun(c, "inspect", nil, snap)
			if err == nil || result != nil {
				t.Fatalf("過期控制操作應直接拒絕：result=%v err=%v", result, err)
			}
			h.mu.Lock()
			proc := codexOf(c)
			h.mu.Unlock()
			after, _ := os.ReadFile(logPath)
			if proc != nil || string(before) != string(after) {
				t.Fatalf("守門失敗：不應啟動Codex程序或寫入RPC，proc=%v before=%q after=%q", proc != nil, before, after)
			}
		})
	}
}
