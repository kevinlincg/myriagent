package agent

import (
	"os"
	"testing"
	"time"
)

func waitPathGone(t *testing.T, p string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("資料夾沒被刪掉：%s", p)
}

func TestCloseDraftRemovesAttachmentFolder(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	h.mu.Lock()
	dir := h.convDir(id)
	stored := h.convs[id].att.pending[0].StoredPath
	h.mu.Unlock()
	if _, err := os.Stat(h.attachmentDir(id)); err != nil {
		t.Fatalf("前提：附件資料夾要存在：%v", err)
	}
	if !isMediaAllowed(stored) {
		t.Fatal("前提：附件已登記 /media")
	}
	tv.send(map[string]any{"cmd": "close", "conversationId": id})
	waitPathGone(t, dir)
	h.mu.Lock()
	_, still := h.convs[id]
	h.mu.Unlock()
	if still {
		t.Fatal("草稿要從清單移除")
	}
	if isMediaAllowed(stored) {
		t.Fatal("丟棄後附件的 /media 登記要撤銷")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("原檔不能動")
	}
}

func TestCloseDraftKeptWhileOpenElsewhere(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	// 另一個視窗也開著這個草稿
	other := h.addView(func([]byte) error { return nil })
	h.mu.Lock()
	other.open[id] = true
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "close", "conversationId": id})
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(h.attachmentDir(id)); err != nil {
		t.Fatalf("還有視窗開著，不能刪：%v", err)
	}
}

func TestSentConversationCloseKeepsFolder(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.wait("回覆", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["kind"] == "Assistant" && it["status"] == "Done"
	})
	h.mu.Lock()
	h.convs[id].save(h)
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "close", "conversationId": id})
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(h.convDir(id)); err != nil {
		t.Fatalf("已送出的對話關分頁不能刪資料夾：%v", err)
	}
}

func TestCloseQuickChatDraftRemovesAttachmentFolder(t *testing.T) {
	h, tv := newTestHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	tv.send(map[string]any{"cmd": "quickChat", "paneId": "qc"})
	m := tv.wait("臨時草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "qc" })
	id := m["conversationId"].(string)
	src := writeTestPNG(t, t.TempDir(), "臨時圖片.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	h.mu.Lock()
	dir := h.convDir(id)
	stored := h.convs[id].att.pending[0].StoredPath
	h.mu.Unlock()
	if !isMediaAllowed(stored) {
		t.Fatal("前提：附件必須已登記")
	}
	tv.send(map[string]any{"cmd": "quickChatEnd", "conversationId": id})
	waitPathGone(t, dir)
	if isMediaAllowed(stored) {
		t.Fatal("臨時草稿丟棄後不能保留附件的媒體存取")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("不可動到使用者原始檔案")
	}
}
