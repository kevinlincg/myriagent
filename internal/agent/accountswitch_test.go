package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 額度用完自動換帳戶的測試（accountswitch.go）。各家的假 CLI 在提問含「額度用完」時照那一家的錯誤形狀回報訂閱額度用完：
//   - MYRIAGENT_FAKE_QUOTA＝once:<檔案>：只有第一個碰到的程序用完（檔案不存在就建立並用完），之後的帳戶正常回覆
//   - MYRIAGENT_FAKE_QUOTA＝always：每個程序都用完（測試帳戶之間不來回）
//
// 形狀來源：Claude 照 C# 註解記的 2.1.310 實測（tools/probes/claude_api_error_probe.py usage-limit）、Codex 的 codexErrorInfo usageLimitExceeded、
// agy 的非重試錯誤文字（1.4.6）、Grok 的 _x.ai/billing 鎖定。這個 repo 沒有真的 CLI 的錄影，沒有一個是這次從真的 CLI 看到的。

func init() { fakeCLIs["claude-quota"] = fakeClaudeQuota }

func fakeQuotaHit() bool {
	spec := os.Getenv("MYRIAGENT_FAKE_QUOTA")
	switch {
	case spec == "always":
		return true
	case strings.HasPrefix(spec, "once:"):
		path := strings.TrimPrefix(spec, "once:")
		if _, err := os.Stat(path); err == nil {
			return false
		}
		_ = os.WriteFile(path, []byte("hit"), 0o600)
		return true
	}
	return false
}

// fakeClaudeQuota：最小的 claude stream-json：提問含「額度用完」且輪到用完 → 合成的額度用完訊息＋失敗的 result；
// 含「登入失效」→ 合成的 authentication_failed 訊息＋失敗的 result；其他把收到的整段文字說回來
func fakeClaudeQuota() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 64<<20)
	out := bufio.NewWriter(os.Stdout)
	emit(out, map[string]any{"type": "system", "subtype": "init", "session_id": "s", "permissionMode": "default"})
	turn := 0
	for in.Scan() {
		var msg map[string]any
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "control_request":
			req, _ := msg["request"].(map[string]any)
			id, _ := msg["request_id"].(string)
			resp := map[string]any{}
			if req["subtype"] == "initialize" {
				resp = map[string]any{"models": []any{map[string]any{"value": "default", "displayName": "預設"}}}
			}
			emit(out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": resp}})
		case "user":
			m, _ := msg["message"].(map[string]any)
			content, _ := m["content"].([]any)
			text := ""
			for _, c := range content {
				if cm, _ := c.(map[string]any); cm != nil {
					if t, ok := cm["text"].(string); ok {
						text += t
					}
				}
			}
			turn++
			mid := fmt.Sprintf("m%d", turn)
			switch {
			case strings.Contains(text, "額度用完") && fakeQuotaHit():
				info := map[string]any{"status": "rejected", "rateLimitType": "five_hour"}
				if r := os.Getenv("MYRIAGENT_FAKE_QUOTA_RESETS"); r != "" {
					n, _ := strconv.ParseInt(r, 10, 64)
					info["resetsAt"] = n
				}
				emit(out, map[string]any{"type": "rate_limit_event", "rate_limit_info": info})
				emit(out, map[string]any{"type": "assistant", "error": "rate_limit", "api_error": "usage_limit_reached", "is_api_error_message": true,
					"api_error_params": map[string]any{"rate_limit_info": info},
					"message":          map[string]any{"id": mid, "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "You've hit your session limit"}}}})
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": true, "api_error": "usage_limit_reached", "result": "You've hit your session limit",
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
			case strings.Contains(text, "登入失效") && fakeQuotaHit():
				const msgText = "Failed to authenticate: this login reached its time limit and cannot be renewed. Run `claude auth login`"
				emit(out, map[string]any{"type": "assistant", "error": "authentication_failed", "isApiErrorMessage": true,
					"message": map[string]any{"id": mid, "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": msgText}}}})
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": msgText, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
			default:
				streamText(out, mid, "收到："+text)
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": false, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
			}
		}
	}
}

// switchTestHub：兩個 Claude 帳戶（預設的 A 與隔離的 B，都已登入）、自動換帳戶開著、不等額度重置
func switchTestHub(t *testing.T, quota string) (*Hub, *testView, string, string) {
	t.Helper()
	h, tv := newTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_CLI", "claude-quota")
	if quota == "once" {
		quota = "once:" + filepath.Join(t.TempDir(), "hit")
	}
	t.Setenv("MYRIAGENT_FAKE_QUOTA", quota)
	h.mu.Lock()
	var a *Account
	for _, x := range h.accounts {
		if x.Provider == "Claude" {
			a = x
		}
	}
	b := &Account{ID: "acct-b", Provider: "Claude", Label: "備援", ConfigDir: t.TempDir(), status: "ready"}
	h.accounts = append(h.accounts, b)
	h.settings.Values["autoSwitchAccount"] = true
	h.settings.Values["autoResumeAfterQuota"] = false
	h.mu.Unlock()
	return h, tv, a.ID, b.ID
}

func (h *Hub) testConv(id string) *Conv {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.convs[id]
}

// waitCond 等到條件成立（持有 h.mu 檢查；最多 10 秒）
func waitCond(t *testing.T, h *Hub, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second) // 機器忙的時候每個假 CLI 程序要好幾秒才起得來
	for time.Now().Before(deadline) {
		h.mu.Lock()
		good := ok()
		h.mu.Unlock()
		if good {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.mu.Lock()
	if lf := os.Getenv("MYRIAGENT_FAKE_LOG"); lf != "" {
		for _, l := range fakeLog(lf) {
			t.Logf("假 CLI 記錄：%.400s", l)
		}
	}
	for _, c := range h.convs {
		for _, it := range c.Items {
			t.Logf("項目 %s %s %q %q", it.Kind, it.NoticeKind, it.Text, it.HTML)
		}
		t.Logf("對話 %s 帳戶 %s 執行中 %v", c.Meta.ID, c.Meta.AccountID, c.running)
	}
	h.mu.Unlock()
	t.Fatalf("等不到：%s", what)
}

func countItems(c *Conv, kind, noticeKind, contains string) int {
	n := 0
	for _, it := range c.Items {
		if it.Kind == kind && it.NoticeKind == noticeKind && strings.Contains(it.HTML+it.Text, contains) {
			n++
		}
	}
	return n
}

func (h *Hub) idle(c *Conv) bool { return !c.running }

func TestSwitchClaudeQuotaSwitchesAndContinues(t *testing.T) {
	h, tv, a, b := switchTestHub(t, "once")
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	// 接手的帳戶收到前文節錄＋接續訊息，對話在新帳戶繼續
	waitCond(t, h, "在新帳戶繼續", func() bool {
		return c.Meta.AccountID == b && !c.running && countItems(c, "Assistant", "", "系統通知：原本的帳戶訂閱額度用完") == 1
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := countItems(c, "Notice", "accountSwitch", "「"+h.account(a).Label+"」的額度已用完"); n != 1 {
		t.Fatalf("換帳戶的提示 %d 則", n)
	}
	if countItems(c, "Notice", "accountSwitch", "已自動改用「備援」") != 1 || countItems(c, "Error", "", "session limit") != 1 {
		t.Fatalf("提示或錯誤項目不對：%+v", c.Items)
	}
	var reply string
	for _, it := range c.Items {
		if it.Kind == "Assistant" {
			reply = it.Text
		}
	}
	if !strings.Contains(reply, "系統交接索引") || !strings.Contains(reply, "完整可閱讀紀錄") {
		t.Fatalf("接續訊息沒有完整交接索引：%s", reply)
	}
	archive, archiveErr := h.loadConversationHandoff(c)
	if archiveErr != nil {
		t.Fatal(archiveErr)
	}
	archiveBytes, archiveErr := os.ReadFile(archive.JSONPath)
	if archiveErr != nil || !strings.Contains(string(archiveBytes), "請處理 額度用完") {
		t.Fatalf("完整交接資料沒有原始要求：%v", archiveErr)
	}
	// 記下原帳戶：恢復後換回去；存檔讓重開之後仍記得
	if st := h.swc(c); st.home == nil || st.home.AccountID != a {
		t.Fatalf("沒有記下原帳戶：%+v", st.home)
	}
	if _, err := os.Stat(filepath.Join(h.convDir(id), "quotahome.json")); err != nil {
		t.Fatal("原帳戶沒有存檔")
	}
	if until := h.sw().exhausted[a]; !until.After(time.Now()) {
		t.Fatalf("用完的帳戶沒有記在記憶體：%v", until)
	}
}

func TestSwitchSettingOffDoesNotSwitch(t *testing.T) {
	h, tv, a, _ := switchTestHub(t, "once")
	h.mu.Lock()
	h.settings.Values["autoSwitchAccount"] = false
	h.mu.Unlock()
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "這一輪失敗結束", func() bool { return !c.running && countItems(c, "Error", "", "session limit") == 1 })
	time.Sleep(300 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.AccountID != a || countItems(c, "Notice", "accountSwitch", "") != 0 || c.running {
		t.Fatalf("設定關著不該換帳戶：帳戶 %s、項目 %+v", c.Meta.AccountID, c.Items)
	}
}

func TestSwitchNoPingPongBetweenExhaustedAccounts(t *testing.T) {
	h, tv, a, b := switchTestHub(t, "always")
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "A 用完換到 B、B 也用完", func() bool {
		return c.Meta.AccountID == b && !c.running && countItems(c, "Error", "", "session limit") == 2
	})
	time.Sleep(400 * time.Millisecond) // 沒有第三輪
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.AccountID != b || c.running || countItems(c, "Error", "", "session limit") != 2 || countItems(c, "Notice", "accountSwitch", "已自動改用") != 1 {
		t.Fatalf("帳戶之間來回了：帳戶 %s、項目 %+v", c.Meta.AccountID, c.Items)
	}
	if countItems(c, "Notice", "", "沒有自動換帳戶") != 1 {
		t.Fatalf("沒有「沒有可以接手的帳戶」提示：%+v", c.Items)
	}
	// 用完的記憶體到時間才放掉：重置時間不明時 30 分鐘後 A 又能當候選，之前不行
	now := time.Now()
	h.account(a).rt.usage = nil // 用量快照（rate_limit_event 合併進去的鎖定）另外擋著；這裡只看記憶體的 30 分鐘
	if ch := h.switchChooseFor(c, now, false); ch != nil {
		t.Fatalf("A 剛用完就被挑中：%+v", ch)
	}
	if ch := h.switchChooseFor(c, now.Add(31*time.Minute), false); ch == nil || ch.id != a {
		t.Fatalf("30 分鐘後 A 應該能當候選：%+v；候選 %+v、記憶 %+v", ch, h.switchCandidates(now.Add(31*time.Minute)), h.sw().exhausted)
	}
}

func TestSwitchSchedulesQuotaWaitWhenNothingAvailable(t *testing.T) {
	t.Setenv("MYRIAGENT_FAKE_QUOTA_RESETS", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	h, tv, _, b := switchTestHub(t, "always")
	h.mu.Lock()
	h.settings.Values["autoResumeAfterQuota"] = true
	h.mu.Unlock()
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "沒有帳戶可以接手、排了等待", func() bool {
		return !c.running && c.Meta.QuotaWait != nil && c.Meta.AccountID == b
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.QuotaWait.AccountID != b || c.Meta.QuotaWait.Until < time.Now().Add(time.Hour).UnixMilli() {
		t.Fatalf("等待的時間不對：%+v", c.Meta.QuotaWait)
	}
	if countItems(c, "Notice", "accountSwitch", "也沒有能接手的帳戶") != 1 {
		t.Fatalf("沒有等待提示：%+v", c.Items)
	}
}

func TestSwitchQuotaWaitWithSingleAccountAndSwitchOff(t *testing.T) {
	t.Setenv("MYRIAGENT_FAKE_QUOTA_RESETS", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	h, tv, a, _ := switchTestHub(t, "once")
	h.mu.Lock()
	h.settings.Values["autoSwitchAccount"] = false
	h.settings.Values["autoResumeAfterQuota"] = true
	h.mu.Unlock()
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "排了等待", func() bool { return !c.running && c.Meta.QuotaWait != nil })
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.AccountID != a || c.Meta.QuotaWait.AccountID != a {
		t.Fatalf("應該留在原帳戶等：%s %+v", c.Meta.AccountID, c.Meta.QuotaWait)
	}
}

func TestSwitchLoginLostSwitchesAndReturnsAfterRelogin(t *testing.T) {
	h, tv, a, b := switchTestHub(t, "once")
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 登入失效"})
	c := h.testConv(id)
	waitCond(t, h, "登入失效換到 B 繼續", func() bool {
		return c.Meta.AccountID == b && !c.running && countItems(c, "Assistant", "", "登入失效（要使用者重新登入才能再用）") == 1
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if countItems(c, "Notice", "accountSwitch", "登入已到期") != 1 || countItems(c, "Notice", "accountSwitch", "重新登入後會自動換回去") != 1 {
		t.Fatalf("登入失效的提示不對：%+v", c.Items)
	}
	now := time.Now()
	st := h.swc(c)
	if st.home == nil || !st.home.LoginLost || st.home.AccountID != a {
		t.Fatalf("原帳戶：%+v", st.home)
	}
	// 原帳戶還是未登入（30 分鐘內也擋著）：不換回去
	h.account(a).status = "notLoggedIn"
	later := now.Add(time.Hour)
	if h.switchTryReturnHome(c, later) {
		t.Fatal("原帳戶還沒重新登入就換回去了")
	}
	// 重新登入了、但還沒查到用量：不換（沒有正面的證據）
	h.account(a).status = "ready"
	if h.switchTryReturnHome(c, later) {
		t.Fatal("還沒查到用量就換回去了")
	}
	// 登入之後查到了用量：換回去，下一個 session 帶前文節錄
	h.account(a).rt.usage = &usageSnapshot{FetchedAt: later.UnixMilli(), Windows: []usageWindow{{Key: usageSessionKey, Label: "5 小時", Percent: 10}}}
	if !h.switchTryReturnHome(c, later) {
		t.Fatal("重新登入並查得到用量，應該換回去")
	}
	if c.Meta.AccountID != a || h.swc(c).home != nil || countItems(c, "Notice", "accountSwitch", "已重新登入，已從「備援」換回") != 1 {
		t.Fatalf("換回去的結果不對：%s %+v", c.Meta.AccountID, c.Items)
	}
	prompt, promptErr := h.withConversationHandoff(c, "接續")
	if promptErr != nil || !strings.Contains(prompt, "系統交接索引") || !strings.Contains(prompt, "請處理 登入失效") {
		t.Fatalf("換回之後的第一個 session 沒有完整交接索引：%q %v", prompt, promptErr)
	}
}

func TestSwitchReturnsHomeAfterQuotaReset(t *testing.T) {
	h, tv, a, b := switchTestHub(t, "once")
	t.Setenv("MYRIAGENT_FAKE_QUOTA_RESETS", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "換到 B", func() bool {
		return c.Meta.AccountID == b && !c.running && countItems(c, "Assistant", "", "系統通知") == 1
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.switchTryReturnHome(c, time.Now()) {
		t.Fatal("原帳戶還沒重置就換回去了")
	}
	// 重置時間過了（再加寬限）：換回去
	if !h.switchTryReturnHome(c, time.Now().Add(2*time.Hour)) || c.Meta.AccountID != a {
		t.Fatalf("重置之後應該換回 A：%s", c.Meta.AccountID)
	}
	// 設定關著：記著的原帳戶留著、不換
	c.Meta.AccountID = b
	h.swc(c).setHome(h, c, &quotaHome{AccountID: a, ResetsAt: time.Now().Add(-time.Hour).UnixMilli(), ExhaustedAt: time.Now().Add(-2 * time.Hour).UnixMilli()})
	h.settings.Values["autoSwitchAccount"] = false
	if h.switchTryReturnHome(c, time.Now()) || h.swc(c).home == nil {
		t.Fatal("設定關著不該換回去")
	}
}

func TestSwitchQuotaWaitIdleSwitchesWhenAnotherAccountRecovers(t *testing.T) {
	h, tv, a, b := switchTestHub(t, "always")
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "A、B 都用完", func() bool {
		return c.Meta.AccountID == b && !c.running && countItems(c, "Error", "", "session limit") == 2
	})
	// 等額度重置的期間：A 的 30 分鐘擋著，過了就換過去（不必等 B 的重置）
	t.Setenv("MYRIAGENT_FAKE_QUOTA", "once:"+filepath.Join(t.TempDir(), "hit2"))
	h.mu.Lock()
	h.account(a).rt.usage = nil // 用量重查過了：A 的鎖定解除
	h.settings.Values["autoResumeAfterQuota"] = true
	until := time.Now().Add(time.Hour)
	c.Meta.QuotaWait = &QuotaWait{AccountID: b, Until: until.UnixMilli()}
	h.sw().clock = func() time.Time { return time.Now().Add(31 * time.Minute) }
	h.tickQuotaWait(time.Now().Add(31 * time.Minute))
	h.mu.Unlock()
	waitCond(t, h, "等待中換到 A", func() bool { return c.Meta.AccountID == a && c.Meta.QuotaWait == nil })
}

func TestSwitchCodexQuotaSwitchesAndContinues(t *testing.T) {
	h, tv, _ := newCodexTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_QUOTA", "once:"+filepath.Join(t.TempDir(), "hit"))
	codexHome := t.TempDir()
	_ = os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{}`), 0o600)
	h.mu.Lock()
	b := &Account{ID: "codex-b", Provider: "Codex", Label: "Codex 備援", ConfigDir: codexHome, status: "ready"}
	h.accounts = append(h.accounts, b)
	h.settings.Values["autoSwitchAccount"] = true
	h.mu.Unlock()
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "Codex 換到 B 繼續", func() bool {
		return c.Meta.AccountID == "codex-b" && !c.running && countItems(c, "Assistant", "", "系統通知：原本的帳戶訂閱額度用完") >= 1
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if countItems(c, "Notice", "accountSwitch", "已自動改用「Codex 備援」") != 1 {
		t.Fatalf("沒有換帳戶提示：%+v", c.Items)
	}
}

func TestSwitchAntigravityQuotaSwitchesAndContinues(t *testing.T) {
	h, tv, _, logFile := newACPTestHub(t, "agy", "Antigravity")
	t.Setenv("MYRIAGENT_FAKE_QUOTA", "once:"+filepath.Join(t.TempDir(), "hit"))
	h.mu.Lock()
	var aid string
	for _, a := range h.accounts {
		if a.Provider == "Antigravity" {
			aid = a.ID
		}
	}
	b := &Account{ID: "agy-b", Provider: "Antigravity", Label: "agy 備援", ConfigDir: t.TempDir(), status: "ready"}
	h.accounts = append(h.accounts, b)
	h.settings.Values["autoSwitchAccount"] = true
	h.mu.Unlock()
	id := tv.draftFor(aid, "pa")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	waitCond(t, h, "agy 換到 B 繼續", func() bool {
		return c.Meta.AccountID == "agy-b" && strings.Contains(strings.Join(fakeLog(logFile), "\n"), "系統通知：原本的帳戶訂閱額度用完")
	})
}

func TestSwitchGrokBillingLockedSwitchesAndContinues(t *testing.T) {
	h, tv, aid, logFile := newACPTestHub(t, "grok", "Grok")
	t.Setenv("MYRIAGENT_FAKE_QUOTA", "once:"+filepath.Join(t.TempDir(), "hit"))
	h.mu.Lock()
	b := &Account{ID: "grok-b", Provider: "Grok", Label: "Grok 備援", ConfigDir: t.TempDir(), status: "ready"}
	h.accounts = append(h.accounts, b)
	h.settings.Values["autoSwitchAccount"] = true
	h.mu.Unlock()
	id := tv.draftFor(aid, "pg")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請處理 額度用完"})
	c := h.testConv(id)
	// 接續訊息的文字含「工具」：假 grok 會當成要跑工具而等核准，所以看假 CLI 收到的提問
	waitCond(t, h, "grok 換到 B 繼續", func() bool {
		return c.Meta.AccountID == "grok-b" && strings.Contains(strings.Join(fakeLog(logFile), "\n"), "系統通知：原本的帳戶訂閱額度用完")
	})
}
