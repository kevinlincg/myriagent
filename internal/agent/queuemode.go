package agent

import (
	"errors"
	"github.com/kevinlincg/myriagent/internal/codex"
	"strings"
	"unicode/utf8"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func init() {
	registerCommand("editQueued", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		id, text := str(msg, "id"), strings.TrimRight(str(msg, "text"), " \t\r\n")
		result := map[string]any{"type": "editQueuedResult", "conversationId": str(msg, "conversationId"), "id": id, "requestId": msg["requestId"], "ok": false}
		fail := func(reason string) { result["error"] = reason; h.sendTo(v, result) }
		if c == nil {
			fail("這個對話已不存在，編輯內容尚未儲存")
			return
		}
		if _, ok := msg["text"].(string); !ok || utf8.RuneCountInString(text) > syncproto.MaxRemoteText {
			fail("訊息內容不合格或超過 16000 字，編輯內容尚未儲存")
			return
		}
		for i := range c.queue {
			q := &c.queue[i]
			if q.ID != id {
				continue
			}
			if strings.TrimSpace(text) == "" && len(q.atts) == 0 {
				fail("訊息不能空白，請輸入文字或取消這則排隊訊息")
				return
			}
			q.Text, q.display = text, ""
			c.dirtyComp = true
			result["ok"], result["text"] = true, text
			h.sendTo(v, result)
			return
		}
		fail("這則訊息已不在佇列中，可能已送出或取消；編輯內容尚未儲存")
	})
}

func (h *Hub) explicitClaudeSteerReady(c *Conv) bool {
	return c.running && !c.stopping && c.Meta.Provider == "Claude" && c.sess != nil && c.sess.Alive()
}

// 明確選擇引導時不能偷偷排隊，也不能另開一輪；附件尚未取走，拒絕時仍留在輸入區。
func (h *Hub) sendExplicitSteer(v *View, c *Conv, text string) {
	reject := func(reason string) { h.rejectSend(v, c, text, reason) }
	if strings.TrimSpace(text) == "" {
		reject("請先輸入要引導代理的文字")
		return
	}
	if !c.running || c.stopping {
		reject("這一輪已結束或正在停止，請重新選擇送出方式")
		return
	}
	if c.sendBlockedByImport() || c.hasAttachmentsFor(v) {
		reject("帶附件的訊息目前不能作為引導，請選擇排隊")
		return
	}
	switch c.Meta.Provider {
	case "Claude":
		if !h.tryClaudeSteer(c, text, true) {
			reject("目前無法插入引導訊息，請稍後再試或選擇排隊")
		}
	case "Codex":
		p := codexOf(c)
		if p == nil || p.cl == nil || !p.cl.Alive() || p.turnID == "" || p.threadID == "" || p.interruptRequested {
			reject("Codex 尚未準備好接收引導，請稍後再試或選擇排隊")
			return
		}
		thread, turn := p.threadID, p.turnID
		// app-server 的通知會取得 h.mu；等待 RPC 時必須放鎖，遠端呼叫仍可同步取得拒絕結果。
		h.mu.Unlock()
		_, err := p.cl.CallTimeout("turn/steer", map[string]any{"threadId": thread, "expectedTurnId": turn, "input": codexUserInput(text, nil)}, codexRequestTimeout)
		h.mu.Lock()
		if h.convs[c.Meta.ID] != c {
			return
		}
		if err != nil {
			var rpc *codex.RPCError
			if errors.As(err, &rpc) {
				reject("Codex 沒有接受這則引導：" + err.Error())
			} else {
				reject("無法確認 Codex 是否已接受引導，請先檢查對話再決定是否重送：" + err.Error())
			}
			return
		}
		if c.proc != p || p.threadID != thread || c.Meta.SessionID != thread {
			// RPC 已確認送達先前脈絡；不能寫進清除後的新脈絡，也不能當成未送出誘發重送。
			reason := "先前輪次已接受這則引導；目前已切換對話脈絡，請勿重送"
			h.sendTo(v, map[string]any{"type": "sendAccepted", "conversationId": c.Meta.ID, "text": text, "html": renderUserText(text), "reason": reason})
			h.toastLevel(v, reason, "info")
			return
		}
		it := c.addItem("User")
		it.Text, it.HTML = text, renderUserText(text)
		c.Meta.UpdatedAt = nowMs()
		c.changed()
	default:
		reject("這個代理目前不支援引導，請選擇排隊")
	}
}
