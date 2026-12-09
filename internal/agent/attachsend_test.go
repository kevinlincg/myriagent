package agent

import (
	"strings"
	"testing"
	"time"
)

// assistantTextEventually：等到這個對話的代理回覆（完整文字，不是串流中的片段）含有 want
func assistantTextEventually(t *testing.T, h *Hub, id, want string) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		var got string
		for _, it := range h.convs[id].Items {
			if it.Kind == "Assistant" {
				got += it.Text
			}
		}
		h.mu.Unlock()
		if strings.Contains(got, want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等不到代理回覆含 %q", want)
}

// 輸入區的附件送出時跟著這一則走：使用者項目帶附件卡、代理收到附件說明、輸入區清空
func TestSendTakesPendingAttachments(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "看這張"})
	// 代理收到的文字有附件說明（種類、檔名）
	assistantTextEventually(t, h, id, "收到：看這張")
	assistantTextEventually(t, h, id, "圖片「圖.png」")
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	var user *Item
	for _, it := range c.Items {
		if it.Kind == "User" {
			user = it
		}
	}
	if user == nil || len(user.Attachments) != 1 || user.Attachments[0].Name != "圖.png" {
		t.Fatalf("使用者項目沒帶附件：%+v", user)
	}
	if strings.Contains(user.Text, "圖.png") {
		t.Fatalf("畫面上的字不該混進附件說明：%q", user.Text)
	}
	if c.hasPendingAttachments() {
		t.Fatal("送出後輸入區要清空")
	}
}

// 只有附件、沒有字也能送
func TestSendAttachmentOnly(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "只有圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": ""})
	assistantTextEventually(t, h, id, "圖片「只有圖.png」")
}

// 執行中帶附件的訊息不插進那一輪、改排隊；輪到它時附件才送出，不會丟
func TestQueuedMessageKeepsAttachments(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢一點"})
	tv.wait("執行中", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "header" && hd["running"] == true
	})
	src := writeTestPNG(t, t.TempDir(), "排隊圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "第二則"})
	tv.wait("排進佇列", func(m map[string]any) bool {
		c, _ := m["composer"].(map[string]any)
		q, _ := c["queue"].([]any)
		return m["type"] == "composer" && len(q) == 1
	})
	h.mu.Lock()
	queuedAtts := len(h.convs[id].queue[0].atts)
	h.mu.Unlock()
	if queuedAtts != 1 {
		t.Fatalf("排隊的訊息要帶著附件，現在 %d 個", queuedAtts)
	}
	tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	assistantTextEventually(t, h, id, "收到：第二則")
	assistantTextEventually(t, h, id, "圖片「排隊圖.png」")
}
