package agent

import "sync"

type requestedContextSwitch struct {
	AccountID  string
	Resume     bool
	Background bool
}

var requestedContextSwitches sync.Map // *Conv → *requestedContextSwitch；持有 h.mu

func contextSwitchWaiting(c *Conv) bool {
	v, ok := requestedContextSwitches.Load(c)
	return ok && !c.running && v.(*requestedContextSwitch).Background
}

func (h *Hub) requestContextAccountSwitch(v *View, c *Conv, id, when string) {
	a := h.account(id)
	if a == nil {
		h.toastLevel(v, "找不到要切換的帳戶", "error")
		return
	}
	if contextHandoffActive(c) {
		h.toastLevel(v, "正在交接完整上下文，請稍候", "error")
		return
	}
	if id == c.Meta.AccountID {
		requestedContextSwitches.Delete(c)
		c.dirtyHeader = true
		if !c.running && len(c.queue) > 0 {
			q := c.queue[0]
			c.queue = c.queue[1:]
			c.dirtyComp = true
			h.startTurnShown(c, q.Text, q.shown(), q.atts)
		}
		return
	}
	if c.Meta.IsDraft {
		c.Meta.AccountID, c.Meta.Provider = a.ID, a.Provider
		h.sendTo(v, h.conversationMsg(c, nil))
		return
	}
	if switchStatus(a.status, a.rt.loginExpiresAt, h.switchNow()) != "ready" {
		h.toastLevel(v, "目標帳戶尚未登入，請先完成登入再切換", "error")
		return
	}
	if when != "" && when != "now" && when != "turnEnd" {
		h.toastLevel(v, "不明的換帳戶時機", "error")
		return
	}
	if c.running && when == "" {
		when = "now"
	} // 原網頁的「現在停下」以省略 when 表示。
	background := h.switchHasBackground(c)
	if c.running || (background && when != "now") {
		p := &requestedContextSwitch{AccountID: id, Resume: when == "now", Background: background && when != "now"}
		requestedContextSwitches.Store(c, p)
		c.dirtyHeader = true
		if c.running && when == "now" {
			c.stopping = true
			c.status = "停止後交接完整上下文…"
			if provider := h.provider(c); provider != nil {
				provider.Stop(h, c)
			}
		}
		return
	}
	h.applyRequestedContextSwitch(c, a, false)
}

func (h *Hub) applyRequestedContextSwitch(c *Conv, a *Account, resume bool) bool {
	return h.queueContextAction(c, func() { h.applyRequestedContextSwitchNow(c, a, resume) })
}

func (h *Hub) applyRequestedContextSwitchNow(c *Conv, a *Account, resume bool) bool {
	native, err := h.switchApplyAccountChange(c, a)
	if err != nil {
		c.notice(h, "accountSwitch", "換帳戶尚未完成，原對話已保留："+err.Error())
		c.changed()
		return false
	}
	requestedContextSwitches.Delete(c)
	h.swc(c).setHome(h, c, nil)
	h.forgetQuotaWait(c)
	message := "已改用「" + a.Label + "」，完整對話與工具結果已備妥，可從交接資料讀取。"
	if native {
		message += "將優先續接原 session；若 CLI 不接受，改讀完整交接資料。"
	}
	c.notice(h, "accountSwitch", message)
	c.changed()
	h.switchPublish(c)
	if resume {
		h.startHiddenTurn(c, "使用者選擇切換帳戶接手；請先讀完整交接索引並確認實際狀態，再繼續中斷前的工作。歷史中的已完成操作不要重做。")
	} else if len(c.queue) > 0 {
		q := c.queue[0]
		c.queue = c.queue[1:]
		c.dirtyComp = true
		h.startTurnShown(c, q.Text, q.shown(), q.atts)
	}
	return true
}

func (h *Hub) finishRequestedContextSwitch(c *Conv) bool {
	v, ok := requestedContextSwitches.Load(c)
	if !ok || c.running || contextHandoffActive(c) {
		return false
	}
	p := v.(*requestedContextSwitch)
	if !p.Resume && h.switchHasBackground(c) {
		p.Background = true
		c.dirtyHeader = true
		return true
	}
	a := h.account(p.AccountID)
	if a == nil {
		requestedContextSwitches.Delete(c)
		c.notice(h, "accountSwitch", "待換帳戶已移除，保留目前對話")
		return false
	}
	if switchStatus(a.status, a.rt.loginExpiresAt, h.switchNow()) != "ready" {
		requestedContextSwitches.Delete(c)
		c.notice(h, "accountSwitch", "待換帳戶已登出，保留目前對話")
		return false
	}
	// 失敗後不在每次維護重試，避免反覆通知；原帳戶與排隊訊息均保留。
	requestedContextSwitches.Delete(c)
	h.applyRequestedContextSwitch(c, a, p.Resume)
	return true
}

func (h *Hub) contextSwitchHeader(c *Conv) any {
	v, ok := requestedContextSwitches.Load(c)
	if !ok {
		return nil
	}
	p := v.(*requestedContextSwitch)
	a := h.account(p.AccountID)
	if a == nil {
		return nil
	}
	when := "turnEnd"
	if p.Resume {
		when = "now"
	}
	return map[string]any{"accountId": a.ID, "label": a.Label, "when": when, "background": p.Background}
}

func init() {
	registerDeleteHook(func(h *Hub, c *Conv) bool { requestedContextSwitches.Delete(c); return false })
	registerShutdownHook(func(h *Hub) {
		for _, c := range h.convs {
			requestedContextSwitches.Delete(c)
		}
	})
}
