package agent

import (
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 臨時對話（quickChat／quickChatEnd；C# AgentHub.QuickChat.cs、QuickChatRules.cs）：右上角的對話鈕開一個浮動面板，問日常、不屬於任何專案的問題，
// 可以選帳戶、模型與推理強度、不用選工作資料夾，問完不留紀錄。是一般的對話（同樣的會話、權限、核准），只是：
//   - meta 的 ephemeral＝true：不列在對話清單與搜尋、工作資料夾是對話自己的工作區；
//   - 網頁關掉面板時送 quickChatEnd：停下程序、刪掉對話資料夾，連 CLI 自己留的逐字稿（Claude 的 projects/…、Codex 的 rollout）一起刪；
//   - app 下次啟動時，上次沒刪掉的（當掉、直接結束）一樣刪掉（loadConversations → cleanupEphemeral）。
//
// 朗讀（speakItem）屬語音那一組，不在這裡。「只留在這台、不同步」：同步政策那一塊還沒移植，臨時對話不在 conversationList，同步引擎照該清單取對話

const quickChatTitle = "臨時對話"

// 刪 CLI 紀錄的重試間隔（程序結束才放開檔案）；測試縮短
var quickChatTraceDelays = []time.Duration{3 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second}

func init() {
	registerCommand("quickChat", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.quickChat(v, str(msg, "accountId"), msg["paneId"])
	})
	registerCommand("quickChatEnd", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.endQuickChat(c)
		}
	})
}

// pickQuickChatAccount：指定的可用就用它，否則同一般新對話的預設：上次用的、第一個 Claude、第一個
func (h *Hub) pickQuickChatAccount(requested string) *Account {
	var ready []*Account
	for _, a := range h.accounts {
		if a.status == "ready" {
			ready = append(ready, a)
		}
	}
	for _, a := range ready {
		if a.ID == requested {
			return a
		}
	}
	for _, a := range ready {
		if a.ID == h.settings.LastAccount {
			return a
		}
	}
	for _, a := range ready {
		if a.Provider == "Claude" {
			return a
		}
	}
	if len(ready) > 0 {
		return ready[0]
	}
	return nil
}

// quickChat：開一個新的臨時對話（草稿，第一次送出才建立），嵌進網頁的浮動面板（paneId 是面板的記號）
func (h *Hub) quickChat(v *View, accountID string, paneID any) {
	a := h.pickQuickChatAccount(accountID)
	if a == nil {
		h.toastLevel(v, "沒有可用的帳戶，請先登入一個帳戶", "error")
		return
	}
	d := h.conversationDefault(a.Provider)
	model := "default"
	if d.Model != nil {
		model = *d.Model
	} else if m := h.settings.LastModel[a.ID]; m != "" {
		model = m
	}
	c := &Conv{Meta: ConvMeta{
		ID: newID("c"), AccountID: a.ID, Provider: a.Provider, Title: quickChatTitle, Model: model, Effort: "default",
		Permission: d.Permission, CreatedAt: nowMs(), UpdatedAt: nowMs(), IsDraft: true,
	}}
	c.Meta.Ephemeral = true
	c.init()
	h.convs[c.Meta.ID] = c
	v.open[c.Meta.ID] = true
	h.sendTo(v, h.conversationMsg(c, paneID))
	h.fireConvEvent(convOpened, v, c)
	h.pushAccounts()
}

// endQuickChat：關掉面板。只收臨時對話：停下、刪掉對話與 CLI 的逐字稿；草稿（還沒送出過）直接丟掉
func (h *Hub) endQuickChat(c *Conv) {
	if !c.Meta.Ephemeral {
		return
	}
	if c.Meta.IsDraft {
		delete(h.convs, c.Meta.ID)
		for v := range h.views {
			delete(v.open, c.Meta.ID)
			delete(v.visible, c.Meta.ID)
		}
		return
	}
	trace := h.cliTraceOf(c.Meta)
	h.deleteConversation(c)
	if trace != nil {
		go trace.deleteLater(quickChatTraceDelays)
	}
}

// cleanupEphemeral：啟動時上次沒刪掉的臨時對話：資料夾與 CLI 的逐字稿刪掉
func (h *Hub) cleanupEphemeral(meta ConvMeta) {
	trace := h.cliTraceOf(meta)
	_ = os.RemoveAll(h.convDir(meta.ID))
	if trace != nil {
		go trace.deleteLater([]time.Duration{0})
	}
}

// cliTrace：CLI 自己留的紀錄在哪裡：Claude 是專案資料夾、Codex 是 rollout 檔的搜尋條件；其他代理沒有可以安全找到的位置
type cliTrace struct {
	claudeProjectFolders []string // 工作資料夾與它解開符號連結後各一個可能的專案資料夾
	codexSessions        string
	codexThreadID        string
}

func (h *Hub) cliTraceOf(meta ConvMeta) *cliTrace {
	a := h.account(meta.AccountID)
	if a == nil {
		return nil
	}
	dir := a.resolveConfigDir()
	switch meta.Provider {
	case "Claude":
		t := &cliTrace{}
		for _, wd := range workDirVariants(filepath.Join(h.convDir(meta.ID), "workspace")) {
			if name := projectFolderName(wd); len(name) <= 200 {
				t.claudeProjectFolders = append(t.claudeProjectFolders, filepath.Join(dir, "projects", name))
			}
		}
		if len(t.claudeProjectFolders) > 0 {
			return t
		}
	case "Codex":
		if uuidRe.MatchString(meta.SessionID) {
			return &cliTrace{codexSessions: filepath.Join(dir, "sessions"), codexThreadID: meta.SessionID}
		}
	}
	return nil
}

// deleteLater：背景刪 CLI 的紀錄：程序結束才放開檔案，等一下再刪、刪不掉重試幾次；只記錄、不提示
func (t *cliTrace) deleteLater(delays []time.Duration) {
	for i, d := range delays {
		time.Sleep(d)
		if t.delete() == nil {
			return
		} else if i == len(delays)-1 {
			log.Printf("刪不掉臨時對話的 CLI 紀錄")
		}
	}
}

func (t *cliTrace) delete() error {
	if len(t.claudeProjectFolders) > 0 {
		var firstErr error
		for _, f := range t.claudeProjectFolders {
			if _, err := os.Stat(f); err == nil {
				if err := os.RemoveAll(f); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr
	}
	if t.codexSessions == "" || t.codexThreadID == "" {
		return nil
	}
	var firstErr error
	_ = filepath.WalkDir(t.codexSessions, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		n := strings.ToLower(d.Name())
		if strings.HasPrefix(n, "rollout-") && strings.HasSuffix(n, ".jsonl") && strings.Contains(n, strings.ToLower(t.codexThreadID)) {
			if err := os.Remove(p); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return nil
	})
	return firstErr
}
