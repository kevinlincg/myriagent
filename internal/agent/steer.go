package agent

import (
	"strings"
)

// 執行中插入（C# AgentHub.SteerQueuedAsync、AgentHub.SteerCancel.cs）：代理執行中送出的訊息先排進佇列，支援插入的代理
// （header.steer）立即把它寫進這一輪、移出佇列並加成使用者訊息，代理下一步就讀到；插不進去（按了停止、程序不在）就留在佇列，
// 這一輪正常結束後照常送出。最近插入的那則在 composer.steered 可以試著取消（cancelSteer）。

// steerer：能把訊息插進執行中這一輪的代理（選用的介面，Provider 實作了才用）
type steerer interface {
	// SteerMessage 把一則訊息寫進執行中的這一輪；回 false＝插不進去（留在佇列）。uuid 是這則訊息的 id（取消時用）
	SteerMessage(h *Hub, c *Conv, text string, images [][2]string, uuid string) bool
}

// steerCanceller：插入之後還能取消（CLI 還沒讀走時）；回呼在 goroutine 上（不持有鎖），回 true＝取消了
type steerCanceller interface {
	CancelSteer(h *Hub, c *Conv, uuid string, done func(cancelled bool)) bool
}

// steerTarget：最近插進這一輪、還可以試著取消的那則
type steerTarget struct {
	itemID string
	uuid   string
	text   string
}

func (h *Hub) canSteer(c *Conv) bool {
	p := h.provider(c)
	_, ok := p.(steerer)
	return c.running && !c.stopping && ok && p.Steer() && p.Alive(c)
}

// steerQueued 把佇列裡的訊息依序插進這一輪；插不進去就停下，剩下的留在佇列等這一輪結束
func (h *Hub) steerQueued(c *Conv) {
	defer func() { c.dirtyComp = true }()
	for len(c.queue) > 0 && h.canSteer(c) {
		q := c.queue[0]
		uuid := newUUID()
		full, images := attachmentPayload(q.Text, q.Attachments)
		if !h.provider(c).(steerer).SteerMessage(h, c, full, images, uuid) {
			break
		}
		c.queue = c.queue[1:]
		it := c.addItem("User")
		it.Text = q.Text
		it.HTML = renderUserText(q.Text)
		it.Attachments = q.Attachments
		it.CliUUID = uuid
		c.Meta.UpdatedAt = nowMs()
		c.dirtyList = true
		if _, ok := h.provider(c).(steerCanceller); ok {
			c.x.steered = &steerTarget{itemID: it.ID, uuid: uuid, text: q.Text}
		} else {
			c.x.steered = nil
		}
	}
}

func init() {
	registerComposerDecorator(func(c *Conv, comp *Composer) {
		if t := c.x.steered; t != nil && c.running {
			comp.Steered = &SteeredRef{ID: t.itemID, Text: strings.TrimSpace(strings.SplitN(t.text, "\n", 2)[0])}
		}
	})
	// 這一輪結束：插入的那則一定已經讀走或作廢了
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) { c.x.steered = nil })
	registerCommand("cancelSteer", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil || c.x.steered == nil || c.x.steered.itemID != str(msg, "id") {
			return
		}
		target := *c.x.steered
		c.x.steered = nil
		c.dirtyComp = true
		sc, ok := h.provider(c).(steerCanceller)
		if !ok {
			return
		}
		convID := c.Meta.ID
		started := sc.CancelSteer(h, c, target.uuid, func(cancelled bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			defer h.kick()
			c := h.convs[convID]
			if c == nil {
				return
			}
			if !cancelled {
				h.toast(v, "代理已經讀到這則訊息，取消不了")
				return
			}
			if it := c.item(target.itemID); it != nil {
				for _, a := range it.Attachments {
					c.x.atts = append(c.x.atts, a)
				}
				h.removeItem(c, it.ID)
			}
			c.dirtyComp = true
			h.sendTo(v, map[string]any{"type": "steerCancelled", "conversationId": convID, "text": target.text})
		})
		if !started {
			h.toast(v, "代理已經讀到這則訊息，取消不了")
		}
	})
}
