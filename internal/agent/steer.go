package agent

import (
	"context"
	"log"
	"strings"
	"time"
)

// 執行中插入訊息與取消插入（web-protocol 的 send、composer.steered、cancelSteer、steerCancelled；C# AgentHub.SteerCancel.cs、
// ClaudeAgentSession.SteerAsync／CancelSteerAsync）。
// 執行中送出的訊息帶新的 uuid 直接寫進 stdin：工具執行中寫入的，CLI 在工具結果之後併進同一輪（result 的 user_message_uuid 仍是這一輪開頭那則）；
// 沒有工具邊界時，CLI 在這一輪的 result 之後把它當成下一輪開始。兩種都算同一輪：這一輪的訊息改成插入的這則，
// 它開始之前到的 result（user_message_uuid 是前一則）以 isResultForOtherTurn 認出不是這一輪的結尾。

// steerTarget：最近插進這一輪、還可以試著取消的那則；這一輪結束、又插了一則、試過取消就清掉
type steerTarget struct {
	itemID string
	uuid   string
	text   string
	// 取消成功時回到插入之前的狀態
	prevTurnUuid string
	prevStarted  bool
	prevRemember bool
}

// 看過的其他指令 uuid 的上限（先進先出）
const maxOtherCmds = 200

func init() {
	registerCommand("cancelSteer", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.cancelSteer(v, c, str(msg, "id"))
		}
	})
	// 這一輪結束：插入的那則一定已經讀走或作廢了
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		if c.steered != nil {
			c.steered = nil
			c.dirtyComp = true
		}
	})
}

// beginClaudeTurn：送出一輪的第一則訊息（claudeProvider.Send 呼叫）：記下 uuid，使用者項目帶上它
func (h *Hub) beginClaudeTurn(c *Conv, uuid string) {
	c.turnUuid, c.turnStarted, c.steered = uuid, false, nil
	if c.otherCmds == nil {
		c.otherCmds = map[string]bool{}
	}
	for i := len(c.Items) - 1; i >= 0; i-- {
		if it := c.Items[i]; it.Kind == "User" {
			if it.CliUuid == "" {
				it.CliUuid = uuid
				c.touch(it)
			}
			return
		}
	}
}

// canSteer：現在可以把訊息插進這一輪（在執行、沒按停止、Claude 的程序活著）
func (h *Hub) canSteer(c *Conv) bool {
	return c.running && !c.stopping && c.Meta.Provider == "Claude" && c.sess != nil && c.sess.Alive() && len(c.queue) == 0
}

// trySteer：執行中送出的訊息直接插進這一輪；插不進去（回 false）就由呼叫端排進佇列等這一輪結束
func (h *Hub) trySteer(c *Conv, text string) bool {
	return h.tryClaudeSteer(c, text, false)
}

func (h *Hub) tryClaudeSteer(c *Conv, text string, explicit bool) bool {
	if !h.canSteer(c) && !(explicit && h.explicitClaudeSteerReady(c)) {
		return false
	}
	uuid := newUUID()
	if err := c.sess.SendUser(text, uuid, nil); err != nil {
		log.Printf("插入訊息失敗：%v", err)
		return false
	}
	// 前一則（這一輪開頭那則或上一則插入的）的 result 從此不算這一輪的結尾
	prev, prevStarted := c.turnUuid, c.turnStarted
	remember := false
	if prev != "" {
		remember = !c.otherCmds[prev]
		h.rememberCmd(c, prev)
	}
	it := c.addItem("User")
	it.Text = text
	it.HTML = renderUserText(text)
	it.CliUuid = uuid
	c.turnUuid, c.turnStarted = uuid, false
	c.steered = &steerTarget{itemID: it.ID, uuid: uuid, text: text, prevTurnUuid: prev, prevStarted: prevStarted, prevRemember: remember}
	c.Meta.UpdatedAt = nowMs()
	c.changed()
	c.dirtyComp = true
	return true
}

func (h *Hub) rememberCmd(c *Conv, uuid string) {
	if c.otherCmds == nil {
		c.otherCmds = map[string]bool{}
	}
	c.otherCmds[uuid] = true
	if len(c.otherCmds) > maxOtherCmds {
		for k := range c.otherCmds {
			if k != uuid {
				delete(c.otherCmds, k)
				break
			}
		}
	}
}

// steerObserved：CLI 開始處理某則訊息（回送或 command_lifecycle started）
func (h *Hub) steerObserved(c *Conv, uuid string, started bool) {
	if uuid == "" {
		return
	}
	if uuid == c.turnUuid && started {
		c.turnStarted = true
	}
	// 讀走了就取消不了
	if s := c.steered; s != nil && s.uuid == uuid {
		c.steered = nil
		c.dirtyComp = true
	}
}

// isResultForOtherTurn：執行中的一輪收到的 result 是不是另一則訊息那一輪的（這一輪的訊息還排在 CLI 的佇列裡）。
// 只在能確定時才算：這一輪的訊息有 uuid、CLI 還沒開始處理它、result 的 user_message_uuid 是看過的另一則指令。
// 舊版 CLI 沒有這些欄位、對不上的 uuid 一律當成這一輪的結果（寧可提早結束，也不要一直卡在執行中）
func isResultForOtherTurn(turnUuid string, turnStarted bool, resultUuid string, others map[string]bool) bool {
	return turnUuid != "" && !turnStarted && resultUuid != "" && !strings.EqualFold(resultUuid, turnUuid) && others[resultUuid]
}

// toolRunning：有沒有工具在執行（取消插入只在這時試：插入的訊息在工具結果之後才被讀走）
func (c *Conv) toolRunning() bool {
	for _, it := range c.toolItems {
		if it.Status == "Running" {
			return true
		}
	}
	return false
}

// cancelSteer：取消最近插入、CLI 還沒讀走的那則（cancel_async_message）。CLI 說取消了才把那則從對話移除、文字放回輸入框
func (h *Hub) cancelSteer(v *View, c *Conv, itemID string) {
	t := c.steered
	if t == nil || t.itemID != itemID || c.sess == nil || !c.sess.Alive() {
		return
	}
	c.steered = nil
	c.dirtyComp = true
	// 沒有工具在執行時那則排在 result 之後，result 可能在還原之前就到：不試
	if !c.running || c.stopping || c.turnUuid != t.uuid || c.turnStarted || !c.toolRunning() {
		h.toast(v, "代理已經讀到這則訊息，取消不了")
		return
	}
	sess, convID := c.sess, c.Meta.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := sess.Control(ctx, map[string]any{"subtype": "cancel_async_message", "message_uuid": t.uuid})
		cancelled := false
		if err == nil {
			cancelled, _ = resp["cancelled"].(bool)
		} else {
			log.Printf("取消插入的訊息失敗：%v", err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		live := h.convs[convID]
		if live != c {
			return
		}
		if !cancelled {
			h.toast(v, "代理已經讀到這則訊息，取消不了")
			return
		}
		if c.sess == sess && c.turnUuid == t.uuid {
			c.turnUuid, c.turnStarted = t.prevTurnUuid, t.prevStarted
			if t.prevRemember {
				delete(c.otherCmds, t.prevTurnUuid)
			}
		}
		if it := c.item(t.itemID); it != nil {
			h.removeItem(c, it)
			c.restoreAttachments(it)
		}
		c.dirtyComp = true
		h.sendTo(v, map[string]any{"type": "steerCancelled", "conversationId": c.Meta.ID, "text": t.text})
	}()
}
