package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 這些接線測試只建立暫存中樞；閒置切換不啟動任何真實 CLI 或讀取登入資料。
func contextIntegrationFixture(t *testing.T, from, to string) (*Hub, *View, *Conv, *Account, *Account) {
	t.Helper()
	h := &Hub{root: t.TempDir(), convs: map[string]*Conv{}, views: map[*View]struct{}{}, clis: map[string]*cliInfo{}, flushKick: make(chan struct{}, 1)}
	h.settings = loadSettings(h.root)
	for _, provider := range providerKeys {
		h.clis[provider] = &cliInfo{path: os.Args[0], version: "test"}
	}
	a := &Account{ID: "context-from", Label: "原帳戶", Provider: from, ConfigDir: t.TempDir(), status: "ready", rt: accountRuntime{usage: &usageSnapshot{Source: "test"}}}
	b := &Account{ID: "context-to", Label: "接手帳戶", Provider: to, ConfigDir: t.TempDir(), status: "ready", rt: accountRuntime{usage: &usageSnapshot{Source: "test"}}}
	h.accounts = []*Account{a, b}
	c := &Conv{Meta: ConvMeta{ID: "c2222222222222222", AccountID: a.ID, Provider: from, Title: "完整交接", Model: "default", Effort: "default", Permission: "Ask", SessionID: "原本的識別", UpdatedAt: 1, Seq: 4}}
	c.init()
	c.goal = "完成目前尚未完成的任務"
	c.Items = []*Item{
		{ID: "i1", Seq: 1, Kind: "User", Text: "完成目前的任務", Attachments: []Attachment{{ID: "image", Name: "原始截圖.png", Kind: "image", Path: "/只記錄不讀取/原始截圖.png"}}},
		{ID: "i2", Seq: 2, Kind: "Tool", ToolName: "Bash", Detail: "原本工具的完整輸入", Output: strings.Repeat("完整工具輸出\n", 3000) + "接線測試末尾不可截斷", Status: "Completed"},
		{ID: "i3", Seq: 3, Kind: "Plan", Plan: []PlanStep{{Text: "已完成", Status: "completed"}, {Text: "待完成", Status: "inProgress"}}},
		{ID: "i4", Seq: 4, Kind: "Assistant", Text: "目前進度與下一步"},
	}
	h.convs[c.Meta.ID] = c
	v := &View{id: 1, out: make(chan []byte, 256), mode: "main", ready: true, open: map[string]bool{}, visible: map[string]bool{}}
	h.views[v] = struct{}{}
	t.Cleanup(func() {
		contextHandoffBusy.Delete(c)
		requestedContextSwitches.Delete(c)
		switchConvs.Delete(c)
		switchHubs.Delete(h)
	})
	return h, v, c, a, b
}

func contextIntegrationMessages(v *View) []map[string]any {
	var messages []map[string]any
	for {
		select {
		case data := <-v.out:
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				messages = append(messages, m)
			}
		default:
			return messages
		}
	}
}

func TestContextHandoffManualAllProviderPairs(t *testing.T) {
	for _, from := range providerKeys {
		for _, to := range providerKeys {
			t.Run(from+"到"+to, func(t *testing.T) {
				h, v, c, _, target := contextIntegrationFixture(t, from, to)
				longOutput := c.Items[1].Output
				h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID})
				waitCond(t, h, "閒置切換完成", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
				h.mu.Lock()
				defer h.mu.Unlock()
				if c.Meta.AccountID != target.ID || c.Meta.Provider != to || c.running || h.alive(c) {
					t.Fatalf("閒置手動切換應改由指定代理接手，但不能自行執行：%+v", c.Meta)
				}
				if !loadContextHandoffPending(h, c) {
					t.Fatal("四種代理的每個切換組合都必須保留完整交接標記")
				}
				result, err := h.loadConversationHandoff(c)
				if err != nil {
					t.Fatal(err)
				}
				archive, _, markdown := handoffReadArchive(t, result)
				if len(archive.Items) < 4 || archive.Items[1].Output != longOutput || len(archive.Items[0].Attachments) != 1 || archive.Items[0].Text == "" || len(archive.Items[2].Plan) != 2 {
					t.Fatal("切換帳戶接線遺失完整工具輸出、文字加附件或計畫")
				}
				if !strings.Contains(markdown, "接線測試末尾不可截斷") || archive.State.Goal != "完成目前尚未完成的任務" {
					t.Fatal("接手包不得退回摘要，目標必須在關閉舊程序前保存")
				}
				preface, err := h.withConversationHandoff(c, "這是新的使用者要求")
				if err != nil || !strings.Contains(preface, result.JSONPath) || !strings.Contains(preface, result.MarkdownPath) || !strings.HasSuffix(preface, "這是新的使用者要求") {
					t.Fatalf("接手時沒有提供完整交接索引：%v", err)
				}
				c.save(h)
				restarted := &Hub{root: h.root, convs: map[string]*Conv{}}
				restarted.loadConversations()
				restored := restarted.convs[c.Meta.ID]
				if restored == nil || !loadContextHandoffPending(restarted, restored) {
					t.Fatal("切換後重啟遺失尚未使用的交接標記")
				}
				preface, err = restarted.withConversationHandoff(restored, "重啟後第一則")
				if err != nil || !strings.Contains(preface, result.JSONPath) || !strings.HasSuffix(preface, "重啟後第一則") {
					t.Fatalf("重啟後沒有再帶完整交接索引：%v", err)
				}
			})
		}
	}
}

func TestContextHandoffArchiveFailureKeepsOriginalAccount(t *testing.T) {
	h, v, c, original, target := contextIntegrationFixture(t, "Claude", "Codex")
	c.Meta.SessionStarted = true
	c.Meta.ResumeAt, c.Meta.ForkSourceTranscript = "舊續接點", "舊分支來源"
	if err := os.MkdirAll(h.convDir(c.Meta.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.convDir(c.Meta.ID), "handoff"), []byte("阻擋交接目錄"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID})
	waitCond(t, h, "交接失敗已回報", func() bool { return !contextHandoffActive(c) && len(c.Items) > 4 })
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.AccountID != original.ID || c.Meta.Provider != original.Provider || c.Meta.SessionID != "原本的識別" || !c.Meta.SessionStarted || c.Meta.ResumeAt != "舊續接點" || c.Meta.ForkSourceTranscript != "舊分支來源" || c.goal != "完成目前尚未完成的任務" {
		t.Fatal("完整存檔失敗時不能改帳戶、模型脈絡或清掉原目標")
	}
	if c.running || loadContextHandoffPending(h, c) || contextHandoffActive(c) {
		t.Fatal("交接失敗不能開始新的工作或留下假的成功標記")
	}
	for _, item := range c.Items {
		if item.Kind == "User" && strings.Contains(item.Text, "先前對話的節錄") {
			t.Fatal("完整存檔失敗不能偷偷以舊摘要接手")
		}
	}
	last := c.Items[len(c.Items)-1]
	if last.Kind != "Notice" || !strings.Contains(last.HTML, "無法保存完整交接") {
		t.Fatal("使用者應能看到完整交接失敗原因")
	}
}

func TestContextHandoffClearRemovesArchiveAndPending(t *testing.T) {
	h, v, c, _, target := contextIntegrationFixture(t, "Codex", "Grok")
	h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID})
	waitCond(t, h, "清除測試之前已換帳戶", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
	if !loadContextHandoffPending(h, c) {
		t.Fatal("切換後應有待使用的交接資料")
	}
	requestedContextSwitches.Store(c, &requestedContextSwitch{AccountID: "其他帳戶"})
	h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "/clear"})
	h.mu.Lock()
	defer h.mu.Unlock()
	if loadContextHandoffPending(h, c) {
		t.Fatal("clear後不能帶回舊交接標記")
	}
	if _, err := os.Stat(filepath.Join(h.convDir(c.Meta.ID), "handoff")); !os.IsNotExist(err) {
		t.Fatal("clear後舊完整交接檔應移除")
	}
	if _, ok := requestedContextSwitches.Load(c); ok {
		t.Fatal("clear後不應再套用清除前的換帳戶要求")
	}
	preface, err := h.withConversationHandoff(c, "清除後的新任務")
	if err != nil || preface != "清除後的新任務" || c.Meta.SessionID != "" || c.Meta.SessionStarted {
		t.Fatal("clear後應從新的脈絡開始")
	}
}

func TestContextHandoffBusyQueuesAndSteerKeepsAttachments(t *testing.T) {
	h, v, c, _, _ := contextIntegrationFixture(t, "Claude", "Claude")
	file := &attachment{ID: "file-one", FileName: "保留.txt", StoredPath: "/僅參照/保留.txt", Kind: attKindDocument}
	c.attState().pending = []*attachment{file}
	contextHandoffBusy.Store(c, true)
	h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "晚一點再做", "sendMode": "queue"})
	if len(c.queue) != 1 || c.queue[0].Text != "晚一點再做" || len(c.queue[0].atts) != 1 || c.queue[0].atts[0] != file || len(c.att.pending) != 0 {
		t.Fatal("交接期間的普通送出應完整排隊並保留附件")
	}
	second := &attachment{ID: "file-two", FileName: "不能遺失.txt", Kind: attKindDocument}
	c.att.pending = []*attachment{second}
	h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "現在引導", "sendMode": "steer"})
	if len(c.queue) != 1 || len(c.att.pending) != 1 || c.att.pending[0] != second || c.running {
		t.Fatal("交接期間拒絕引導必須保留輸入區附件，不能偷偷排隊或開新輪次")
	}
	found := false
	for _, message := range contextIntegrationMessages(v) {
		if message["type"] == "sendRejected" && message["text"] == "現在引導" {
			found = true
		}
	}
	if !found {
		t.Fatal("拒絕引導應回覆保留文字的sendRejected")
	}
}

func TestContextHandoffManualTurnEndKeepsPendingForTarget(t *testing.T) {
	h, v, c, original, target := contextIntegrationFixture(t, "Claude", "Codex")
	c.running = true
	h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID, "when": "turnEnd"})
	h.mu.Lock()
	if c.Meta.AccountID != original.ID || c.stopping || h.contextSwitchHeader(c) == nil || h.finishRequestedContextSwitch(c) {
		h.mu.Unlock()
		t.Fatal("等本輪完成不能提早切換或停止原工作")
	}
	h.endTurn(c)
	h.mu.Unlock()
	waitCond(t, h, "來源輪次結束後交接完成", func() bool { return c.Meta.AccountID == target.ID && !c.running && !contextHandoffActive(c) })
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.AccountID != target.ID || c.running || h.contextSwitchHeader(c) != nil {
		t.Fatal("本輪結束後應套用手動換帳戶要求")
	}
	if !loadContextHandoffPending(h, c) {
		t.Fatal("來源輪次的completed不能刪掉剛建立給目標帳戶的交接標記")
	}
	preface, err := h.withConversationHandoff(c, "目標帳戶的第一則")
	if err != nil || !strings.Contains(preface, "archive.json") {
		t.Fatalf("目標帳戶第一則必須帶完整索引：%v", err)
	}
}

func TestContextHandoffManualNowResumesThroughFakeCLI(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MYRIAGENT_FAKE_CLI", "claude-quota")
	t.Setenv("MYRIAGENT_FAKE_QUOTA", "")
	h, v, c, original, target := contextIntegrationFixture(t, "Claude", "Claude")
	t.Cleanup(h.shutdown)
	c.running = true
	h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID, "when": "now"})
	h.mu.Lock()
	if c.Meta.AccountID != original.ID || !c.stopping || h.contextSwitchHeader(c) == nil {
		h.mu.Unlock()
		t.Fatal("立即換帳戶應先停止來源工作並記下接續要求")
	}
	c.running = false // 假舊程序已收尾，再由中樞套用待換要求。
	applied := h.finishRequestedContextSwitch(c)
	h.mu.Unlock()
	if !applied {
		t.Fatal("舊工作收尾後沒有接續換帳戶")
	}
	waitCond(t, h, "新帳戶收到完整交接前綴並完成", func() bool {
		if c.Meta.AccountID != target.ID || c.running {
			return false
		}
		for _, item := range c.Items {
			if item.Kind == "Assistant" && strings.Contains(item.Text, "archive.json") && strings.Contains(item.Text, "archive.md") {
				return true
			}
		}
		return false
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if loadContextHandoffPending(h, c) {
		t.Fatal("目標帳戶真正完成接手輪次後才應清掉待使用標記")
	}
}

func TestContextHandoffAutomaticQuotaContinuesWithFullArchive(t *testing.T) {
	h, tv, original, target := switchTestHub(t, "once")
	id := tv.newDraft()
	h.mu.Lock()
	c := h.convs[id]
	fullOutput := strings.Repeat("自動交接的完整結果", 2500) + "自動交接末尾不可截斷"
	tool := c.addItem("Tool")
	tool.ToolName = "Read"
	tool.Output = fullOutput
	tool.Status = "Completed"
	plan := c.addItem("Plan")
	plan.Plan = []PlanStep{{Text: "先前完成", Status: "completed"}, {Text: "接續項目", Status: "inProgress"}}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請接續處理 額度用完"})
	waitCond(t, h, "額度耗盡後新帳戶以完整索引接續", func() bool {
		if c.Meta.AccountID != target || c.running {
			return false
		}
		for _, item := range c.Items {
			if item.Kind == "Assistant" && strings.Contains(item.Text, "archive.json") && strings.Contains(item.Text, "archive.md") {
				return true
			}
		}
		return false
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.AccountID == original || loadContextHandoffPending(h, c) {
		t.Fatal("新帳戶完成交接輪次後才應清掉待使用索引")
	}
	result, err := h.loadConversationHandoff(c)
	if err != nil {
		t.Fatal(err)
	}
	archive, _, _ := handoffReadArchive(t, result)
	foundTool, foundPlan := false, false
	for _, item := range archive.Items {
		if item.ToolName == "Read" && item.Output == fullOutput {
			foundTool = true
		}
		if item.Kind == "Plan" && len(item.Plan) == 2 {
			foundPlan = true
		}
	}
	if !foundTool || !foundPlan {
		t.Fatal("真實CLI額度接續路徑沒有交接完整工具結果與待辦")
	}
}

func TestContextHandoffFailedClearKeepsPendingContext(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("管理員無法重現一般使用者的目錄權限錯誤")
	}
	h, v, c, _, target := contextIntegrationFixture(t, "Codex", "Grok")
	h.handle(v, map[string]any{"cmd": "setAccount", "conversationId": c.Meta.ID, "accountId": target.ID})
	waitCond(t, h, "失敗清除測試之前已完成交接", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
	dir := filepath.Join(h.convDir(c.Meta.ID), "handoff")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "/clear"})
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, item := range c.Items {
		if item.NoticeKind == "clear" {
			t.Fatal("刪除交接檔失敗時不應聲稱已清除對話")
		}
	}
	if !loadContextHandoffPending(h, c) {
		t.Fatal("清除失敗不能先丟掉待使用的上下文標記，否則下一則會默默跳過完整歷史")
	}
}

func TestContextHandoffHiddenOutcomeIgnoresPreviousTurnError(t *testing.T) {
	c := &Conv{Items: []*Item{
		{Kind: "User", Text: "原任務"},
		{Kind: "Error", Text: "上一輪額度耗盡", Status: "Failed"},
		{Kind: "Assistant", Text: "新帳戶接手成功"},
	}}
	c.turnStartIndex, c.turnBounded = 2, true
	if outcome := turnOutcome(c); outcome != turnCompleted {
		t.Fatalf("隱藏續作成功不能沿用上一輪失敗：%s", outcome)
	}
	c.Items = append(c.Items, &Item{Kind: "Error", Text: "本輪真正失敗", Status: "Failed"})
	if outcome := turnOutcome(c); outcome != turnFailed {
		t.Fatalf("本輪新增的失敗仍須回報：%s", outcome)
	}
	c.stopping = true
	if outcome := turnOutcome(c); outcome != turnInterrupted {
		t.Fatalf("使用者停止不能誤算成功：%s", outcome)
	}
}
