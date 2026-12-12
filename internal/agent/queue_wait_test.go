package agent

import (
	"strings"
	"testing"
)

func TestQueueWaitEmptySendExplainsAccountBlock(t *testing.T) {
	h, v, c, source, target := contextIntegrationFixture(t, "Claude", "Claude")
	c.goal = ""
	c.queue = []QueuedMessage{{ID: "keep", Text: "保留的訊息"}}
	requestedContextSwitches.Store(c, &requestedContextSwitch{AccountID: target.ID, Background: true})
	h.handle(v, map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": ""})
	if len(c.queue) != 1 || c.queue[0].ID != "keep" || c.running || c.Meta.AccountID != source.ID {
		t.Fatal("等待期間不應取走訊息、切換帳戶或啟動代理")
	}
	for _, m := range contextIntegrationMessages(v) {
		if m["type"] == "toast" && strings.Contains(str(m, "text"), "等待背景工作") && strings.Contains(str(m, "text"), "取消換帳戶") {
			return
		}
	}
	t.Fatal("空白送出被擋住時，必須說明原因與解除方法")
}
