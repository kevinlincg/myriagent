package agent

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/claude"
)

// 臨時對話與歷史指令（C# AgentHub.QuickChat.cs、AgentHub.PromptHistory.cs、AgentHubRules.RecentPrompts）：
//   - quickChat：右上角的浮動面板開一個臨時對話的草稿（header.ephemeral、標題「臨時對話」、用對話自己的工作區），不列在對話清單；
//     quickChatEnd：關掉面板就停下並刪掉，連 CLI 自己留的逐字稿（Claude 的 projects/<工作區>）一起刪；app 下次啟動時上次沒刪掉的也刪掉
//   - promptHistory：這個對話最近 10 則使用者訊息的完整文字（只回給問的視窗）

const (
	quickChatTitle        = "臨時對話"
	promptHistoryLimit    = 10
	promptHistoryMaxChars = 100_000
)

// recentPrompts：由新到舊的使用者訊息，文字空白、太長與內容和較新的一則相同的略過
func recentPrompts(items []*Item, limit int) []*Item {
	var out []*Item
	seen := map[string]bool{}
	for i := len(items) - 1; i >= 0 && len(out) < limit; i-- {
		it := items[i]
		if it.Kind != "User" || strings.TrimSpace(it.Text) == "" || len([]rune(it.Text)) > promptHistoryMaxChars || seen[it.Text] {
			continue
		}
		seen[it.Text] = true
		out = append(out, it)
	}
	return out
}

// claudeTraceFolder：臨時對話的 Claude 逐字稿所在的專案資料夾（工作區是對話自己的，整個資料夾都是它的）
func (h *Hub) claudeTraceFolder(c *Conv) string {
	if c.Meta.Provider != "Claude" {
		return ""
	}
	a := h.account(c.Meta.AccountID)
	if a == nil {
		return ""
	}
	return filepath.Dir(claude.TranscriptPath(a.ConfigDir, "x", filepath.Join(h.convDir(c.Meta.ID), "workspace")))
}

// deleteLater：程序結束才放開檔案，等一下再刪、刪不掉重試幾次
func deleteLater(path string) {
	if path == "" {
		return
	}
	go func() {
		for attempt := 0; attempt < 5; attempt++ {
			if attempt == 0 {
				time.Sleep(3 * time.Second)
			} else {
				time.Sleep(10 * time.Second)
			}
			if err := os.RemoveAll(path); err == nil {
				return
			}
		}
	}()
}

func init() {
	registerCommand("promptHistory", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		prompts := []any{}
		for _, it := range recentPrompts(c.Items, promptHistoryLimit) {
			prompts = append(prompts, map[string]any{"id": it.ID, "seq": it.Seq, "time": it.Time, "text": it.Text, "attachments": len(it.Attachments)})
		}
		h.sendTo(v, map[string]any{"type": "promptHistory", "conversationId": c.Meta.ID, "requestId": msg["requestId"], "prompts": prompts})
	})
	registerCommand("quickChat", func(h *Hub, v *View, _ *Conv, msg map[string]any) {
		a := h.pickAccount(str(msg, "accountId"))
		if a == nil {
			h.toast(v, "沒有可用的帳戶，請先登入一個帳戶")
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
			Permission: d.Permission, CreatedAt: nowMs(), UpdatedAt: nowMs(), IsDraft: true, Ephemeral: true,
		}}
		c.init()
		h.convs[c.Meta.ID] = c
		v.open[c.Meta.ID] = true
		h.sendTo(v, h.conversationMsg(c, msg["paneId"]))
	})
	registerCommand("quickChatEnd", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil || !c.Meta.Ephemeral {
			return
		}
		if c.Meta.IsDraft {
			delete(h.convs, c.Meta.ID)
			delete(v.open, c.Meta.ID)
			return
		}
		trace := h.claudeTraceFolder(c)
		h.deleteConversation(c)
		deleteLater(trace)
	})
	// app 啟動時：上次沒刪掉的臨時對話（當掉、直接結束）刪掉
	registerStartHook(func(h *Hub) { h.cleanupEphemeral() })
}

// cleanupEphemeral：app 啟動時：上次沒刪掉的臨時對話（當掉、直接結束）刪掉
func (h *Hub) cleanupEphemeral() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, c := range h.convs {
		if c.Meta.Ephemeral && !c.Meta.IsDraft {
			trace := h.claudeTraceFolder(c)
			delete(h.convs, id)
			go os.RemoveAll(h.convDir(id))
			deleteLater(trace)
		}
	}
}
