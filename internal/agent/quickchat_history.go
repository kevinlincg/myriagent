package agent

import "sort"

const quickChatKeep = 10

func init() {
	registerCommand("quickChatHistory", func(h *Hub, v *View, _ *Conv, _ map[string]any) { h.sdeleteQuickChatHistory(v) })
	registerCommand("quickChatDelete", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if msg["all"] == true {
			for _, old := range h.quickChatHistory() {
				h.deleteQuickChat(old)
			}
		} else if c != nil && c.Meta.Ephemeral {
			h.deleteQuickChat(c)
		}
		h.sdeleteQuickChatHistory(v)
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

func (h *Hub) sdeleteQuickChatHistory(v *View) {
	items := []map[string]any{}
	for i, c := range h.quickChatHistory() {
		if i >= quickChatKeep {
			break
		}
		items = append(items, map[string]any{"id": c.Meta.ID, "title": c.Meta.Title, "updatedAt": c.Meta.UpdatedAt,
			"accountId": c.Meta.AccountID, "provider": c.Meta.Provider, "running": c.running, "waiting": c.waiting(), "background": h.hasBackgroundWork(c)})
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
	h.sdeleteQuickChatHistory(v)
}

// 超過十則才刪，開著、執行中、背景工作或等回答的一律保留。
func (h *Hub) pruneQuickChats() {
	for i, c := range h.quickChatHistory() {
		if i < quickChatKeep || c.running || c.waiting() || h.hasBackgroundWork(c) {
			continue
		}
		opened := false
		for v := range h.views {
			if v.open[c.Meta.ID] {
				opened = true
				break
			}
		}
		if !opened {
			h.deleteQuickChat(c)
		}
	}
}
