package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 交接標記側存，避免換帳戶後立刻重開 App 就失去首次送出的完整歷史索引。
type contextHandoffPending struct {
	AccountID     string `json:"accountId"`
	Provider      string `json:"provider"`
	NativeAttempt bool   `json:"nativeAttempt"`
}

var contextHandoffBusy sync.Map // *Conv → bool；只在 h.mu 下改動

func contextHandoffPath(h *Hub, c *Conv) string {
	return filepath.Join(h.convDir(c.Meta.ID), "context-handoff-pending.json")
}

func contextHandoffActive(c *Conv) bool { _, ok := contextHandoffBusy.Load(c); return ok }

// result 的回呼尚未返回時，讀取迴圈也尚未結束；把交接排到回呼之後，才不會等待自己的 Done。
func (h *Hub) queueContextAction(c *Conv, action func()) bool {
	if h.closing || contextHandoffActive(c) {
		return false
	}
	contextHandoffBusy.Store(c, true)
	id, account, status := c.Meta.ID, c.Meta.AccountID, c.status
	c.running, c.status = true, "正在交接完整上下文…"
	c.dirtyHeader = true
	go func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		defer contextHandoffBusy.Delete(c)
		if h.closing || h.convs[id] != c || c.Meta.AccountID != account {
			return
		}
		contextHandoffBusy.Delete(c)
		c.running, c.stopping, c.status = false, false, status
		action()
		h.kick()
	}()
	return true
}

func saveContextHandoffPending(h *Hub, c *Conv, a *Account, native bool) error {
	b, err := json.Marshal(contextHandoffPending{AccountID: a.ID, Provider: a.Provider, NativeAttempt: native})
	if err != nil {
		return err
	}
	path := contextHandoffPath(h, c)
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".handoff-pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func loadContextHandoffPending(h *Hub, c *Conv) bool {
	p, err := readContextHandoffPending(h, c)
	return err == nil && p != nil
}

func readContextHandoffPending(h *Hub, c *Conv) (*contextHandoffPending, error) {
	path := contextHandoffPath(h, c)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("無法讀取交接狀態：%w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, fmt.Errorf("交接狀態不是私有的一般檔案，尚未送出")
	}
	if info.Size() > 4096 {
		return nil, fmt.Errorf("交接狀態檔過大，尚未送出")
	}
	b, err := handoffReadRegular(path)
	if err != nil {
		return nil, fmt.Errorf("無法讀取交接狀態：%w", err)
	}
	if len(b) > 4096 {
		return nil, fmt.Errorf("交接狀態檔過大，尚未送出")
	}
	var p contextHandoffPending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("交接狀態損壞，請重新切換帳戶重建：%w", err)
	}
	if p.AccountID != c.Meta.AccountID || p.Provider != c.Meta.Provider {
		return nil, fmt.Errorf("交接狀態與目前帳戶不符，尚未送出")
	}
	return &p, nil
}

func (h *Hub) withConversationHandoff(c *Conv, text string) (string, error) {
	archive, err := h.pendingConversationHandoff(c)
	if err != nil {
		return "", err
	}
	if archive == nil {
		return text, nil
	}
	if contextHandoffControlCommand(c, text) {
		return text, nil
	}
	c.handoffDelivered = true
	return archive.Prompt + "\n\n" + text, nil
}

func codexHandoffCommand(text string) bool {
	t := strings.TrimSpace(text)
	return t == "/compact" || t == "/review" || strings.HasPrefix(t, "/review ")
}

func contextHandoffControlCommand(c *Conv, text string) bool {
	return c.Meta.Provider == "Codex" && codexHandoffCommand(text) ||
		c.Meta.Provider == "Grok" && strings.TrimSpace(text) == "/compact"
}

func (h *Hub) pendingConversationHandoff(c *Conv) (*conversationHandoff, error) {
	p, err := readContextHandoffPending(h, c)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, nil
	}
	archive, err := h.loadConversationHandoff(c)
	if err != nil {
		return nil, fmt.Errorf("完整交接資料無法讀取，尚未送出：%w", err)
	}
	if archive == nil {
		return nil, fmt.Errorf("完整交接資料不存在，尚未送出")
	}
	return archive, nil
}

func contextHandoffDone(c *Conv) <-chan struct{} {
	if c.sess != nil {
		return c.sess.Done()
	}
	if p := codexOf(c); p != nil && p.cl != nil {
		return p.cl.Done()
	}
	if p := c.acp(); p != nil && p.conn != nil {
		return p.conn.Done()
	}
	return nil
}

// 必須在舊 writer 停止後才搬移或續接原 session；等待時放鎖，其他送出會由 busy 閘門保留輸入。
func (h *Hub) closeContextWriter(c *Conv) error {
	done := contextHandoffDone(c)
	id, account := c.Meta.ID, c.Meta.AccountID
	h.closeSession(c)
	if done != nil {
		select {
		case <-done:
		default:
			h.mu.Unlock()
			timer := time.NewTimer(6 * time.Second)
			stopped := false
			select {
			case <-done:
				stopped = true
			case <-timer.C:
			}
			timer.Stop()
			h.mu.Lock()
			if !stopped {
				if h.convs[id] == c && c.Meta.AccountID == account {
					// 不把仍可能寫入歷史的程序當成已停止，也不從佇列另開重複工作。
					c.running, c.stopping, c.status = true, true, "舊程序仍在停止，暫不切換帳戶…"
					c.dirtyHeader = true
					go func() {
						<-done
						h.mu.Lock()
						defer h.mu.Unlock()
						if h.convs[id] == c && c.Meta.AccountID == account && c.stopping && !h.alive(c) {
							c.running, c.stopping, c.status = false, false, ""
							c.dirtyHeader, c.dirtyComp = true, true
							h.kick()
						}
					}()
				}
				return fmt.Errorf("舊程序尚未確認停止，已保留原帳戶與佇列，暫不搬移 session")
			}
		}
	}
	if h.closing || h.convs[id] != c || c.Meta.AccountID != account {
		return fmt.Errorf("交接期間對話已變更")
	}
	return nil
}

func (h *Hub) prepareContextAccountChange(c *Conv, a *Account) (bool, error) {
	if contextHandoffActive(c) {
		return false, fmt.Errorf("正在交接這個對話，請稍候")
	}
	contextHandoffBusy.Store(c, true)
	defer contextHandoffBusy.Delete(c)
	h.recordContextHandoffGoal(c)
	if _, err := h.buildConversationHandoff(c); err != nil {
		return false, fmt.Errorf("無法保存完整交接資料：%w", err)
	}
	from := h.account(c.Meta.AccountID)
	if err := h.closeContextWriter(c); err != nil {
		return false, err
	}
	if h.account(a.ID) != a || switchStatus(a.status, a.rt.loginExpiresAt, h.switchNow()) != "ready" {
		return false, fmt.Errorf("交接期間目標帳戶已移除或登出")
	}
	// 先確保完整交接標記可持久化，再讓原生準備改寫目的帳戶的 sidecar。
	if err := saveContextHandoffPending(h, c, a, false); err != nil {
		return false, fmt.Errorf("無法保存交接狀態：%w", err)
	}
	var native bool
	var err error
	if from != nil && from.Provider == a.Provider && c.Meta.SessionStarted && c.Meta.SessionID != "" && c.Meta.ResumeAt == "" && c.Meta.ForkSourceTranscript == "" {
		switch a.Provider {
		case "Claude", "Codex":
			native, err = h.prepareClaudeCodexResume(c, from, a)
		case "Antigravity", "Grok":
			native, err = prepareACPSameProviderResume(c, from, a)
		}
	}
	if err != nil {
		c.notice(h, "accountSwitch", "原生 session 無法安全續接，改以完整交接資料接手："+err.Error())
	}
	if native && err == nil {
		if saveErr := saveContextHandoffPending(h, c, a, true); saveErr != nil {
			c.notice(h, "accountSwitch", "無法保存原生續接狀態，改用已保存的完整交接資料："+saveErr.Error())
			return false, nil
		}
	}
	return native && err == nil, nil
}

// CLI 的 /goal 狀態會隨程序結束；把完整原文保存為歷史項目，後續多次換帳戶仍不會逐步遺失。
func (h *Hub) recordContextHandoffGoal(c *Conv) {
	if c.goal == "" {
		return
	}
	for i := len(c.Items) - 1; i >= 0; i-- {
		it := c.Items[i]
		if it.Kind == "Notice" && it.NoticeKind == "clear" {
			break
		}
		if it.Kind == "Notice" && it.NoticeKind == "handoffGoal" {
			if it.Text == c.goal {
				return
			}
			break
		}
	}
	it := c.addItem("Notice")
	it.NoticeKind, it.Text = "handoffGoal", c.goal
	it.HTML = renderUserText("交接前的目標（歷史記錄，不表示新 CLI 已啟用 /goal）：\n" + c.goal)
	c.changed()
}

// 原生逐字稿不存在時只重試一次新 session，並保留完整交接索引；認證及網路錯誤不當成歷史遺失。
func (h *Hub) recoverClaudeContextHandoff(c *Conv, diagnostic string) bool {
	p, readErr := readContextHandoffPending(h, c)
	lower := strings.ToLower(diagnostic)
	missing := strings.Contains(lower, "no conversation found") || strings.Contains(lower, "no session found") ||
		(strings.Contains(lower, "not found") && (strings.Contains(lower, "resume") || strings.Contains(lower, "session")))
	if readErr != nil || p == nil || !p.NativeAttempt || !missing {
		return false
	}
	c.running, c.stopping, c.status = false, false, ""
	h.closeOpenCards(c, "原生 session 已無法續接，這張舊卡片不再有效")
	for _, it := range c.Items {
		if it.Status == "Running" {
			it.Status = "Cancelled"
			c.touch(it)
		}
	}
	if _, err := h.buildConversationHandoff(c); err != nil {
		c.errorItem("無法保存完整歷史，已停止自動重試：" + err.Error())
		c.changed()
		h.kick()
		return true
	}
	a := h.account(c.Meta.AccountID)
	if a == nil {
		c.errorItem("交接帳戶已移除，已停止自動重試")
		c.changed()
		h.kick()
		return true
	}
	if err := saveContextHandoffPending(h, c, a, false); err != nil {
		c.errorItem("無法保存完整交接狀態，已停止自動重試：" + err.Error())
		c.changed()
		h.kick()
		return true
	}
	c.Meta.SessionID, c.Meta.SessionStarted, c.Meta.ResumeAt, c.Meta.ForkSourceTranscript = "", false, "", ""
	c.notice(h, "accountSwitch", "Claude 找不到原生 session，已保留完整交接資料並改開新 session 接手。")
	c.changed()
	h.startHiddenTurn(c, "原生 session 已遺失；請從完整交接檔讀取已保存的對話及工具結果，處理最新的使用者要求，不重做已完成操作。")
	return true
}

func init() {
	registerInitField("fullContextHandoff", func(h *Hub, v *View) any { return true })
	registerShutdownHook(func(h *Hub) {
		for _, c := range h.convs {
			contextHandoffBusy.Delete(c)
		}
	})
}

// 先清理結束的這一輪，之後切換 hook 新建立的交接標記才不會被誤刪。
func (h *Hub) completeContextHandoffTurn(c *Conv, outcome string) {
	if outcome == turnCompleted && c.handoffDelivered && loadContextHandoffPending(h, c) {
		_ = os.Remove(contextHandoffPath(h, c))
	}
	c.handoffDelivered = false
}
