package agent

import (
	"sort"
	"strings"
)

const quickChatKeep = 10

func init() {
	registerCommand("quickChatHistory", func(h *Hub, v *View, _ *Conv, _ map[string]any) { h.sendQuickChatHistory(v) })
	registerCommand("quickChatDelete", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if msg["all"] == true {
			for _, old := range h.quickChatHistory() {
				h.deleteQuickChat(old)
			}
		} else if c != nil && c.Meta.Ephemeral {
			h.deleteQuickChat(c)
		}
		h.sendQuickChatHistory(v)
	})
	registerTurnEndHook(func(h *Hub, c *Conv, _ string) {
		if c.Meta.Ephemeral {
			h.pruneQuickChats()
		}
	})
}

// quickChatHistory 只列本機已送出的臨時對話；同時間以 id 排序，重開後順序不跳動。
func (h *Hub) quickChatHistory() []*Conv {
	rows := []*Conv{}
	for _, c := range h.convs {
		if c.Meta.Ephemeral && !c.Meta.IsDraft {
			rows = append(rows, c)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Meta.UpdatedAt == rows[j].Meta.UpdatedAt {
			return rows[i].Meta.ID < rows[j].Meta.ID
		}
		return rows[i].Meta.UpdatedAt > rows[j].Meta.UpdatedAt
	})
	return rows
}

func (h *Hub) sendQuickChatHistory(v *View) {
	items := []map[string]any{}
	for i, c := range h.quickChatHistory() {
		if i >= quickChatKeep && !h.quickChatProtected(c) {
			continue
		}
		items = append(items, map[string]any{"id": c.Meta.ID, "title": c.Meta.Title, "updatedAt": c.Meta.UpdatedAt,
			"accountId": c.Meta.AccountID, "provider": c.Meta.Provider, "running": c.running, "waiting": c.waiting(), "background": h.hasBackgroundWork(c), "protected": h.quickChatProtected(c),
			"draft": h.quickChatHasDraft(c), "queued": len(c.queue) > 0, "quotaWait": c.Meta.QuotaWait != nil})
	}
	h.sendTo(v, map[string]any{"type": "quickChatHistory", "keep": quickChatKeep, "items": items})
}

func (h *Hub) openQuickChatHistory(v *View, id string, pane any) {
	c := h.convs[id]
	if c == nil || !c.Meta.Ephemeral || c.Meta.IsDraft {
		h.sendTo(v, map[string]any{"type": "conversationClosed", "conversationId": id})
		return
	}
	v.open[id] = true
	h.sendTo(v, h.conversationMsg(c, pane))
	h.fireConvEvent(convOpened, v, c)
}

// 放開面板不停止工作、不刪已送出的紀錄；沒有送出的草稿照舊丟掉。
func (h *Hub) releaseQuickChat(v *View, c *Conv) {
	if !c.Meta.Ephemeral {
		return
	}
	if c.Meta.IsDraft {
		h.deleteQuickChat(c)
		return
	}
	delete(v.open, c.Meta.ID)
	delete(v.visible, c.Meta.ID)
	c.save(h)
	h.sendTo(v, map[string]any{"type": "conversationClosed", "conversationId": c.Meta.ID})
	h.pruneQuickChats()
	h.sendQuickChatHistory(v)
}

// 輸入框文字、附件與匯入中的附件都還是待送內容。
func (h *Hub) quickChatHasDraft(c *Conv) bool {
	return c.hasPendingAttachments() || c.sendBlockedByImport() || c.composerDraft != nil && strings.TrimSpace(c.composerDraft.text) != ""
}

func (h *Hub) quickChatProtected(c *Conv) bool {
	if c.running || c.waiting() || h.hasBackgroundWork(c) || h.quickChatHasDraft(c) || len(c.queue) > 0 || c.Meta.QuotaWait != nil || contextHandoffActive(c) || contextSwitchWaiting(c) {
		return true
	}
	for v := range h.views {
		if v.open[c.Meta.ID] {
			return true
		}
	}
	return false
}

// 最近十則之外，尚待處理的內容也保留；同一規則用在歷史清單，避免留著卻找不到。
func (h *Hub) pruneQuickChats() {
	for i, c := range h.quickChatHistory() {
		if i >= quickChatKeep && !h.quickChatProtected(c) {
			h.deleteQuickChat(c)
		}
	}
}
