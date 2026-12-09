package agent

import (
	"os"
	"testing"
)

// sendWithImage：送一則訊息（假 CLI 對含「工具」字樣的附件說明會卡住，所以先正常送、再把匯入好的附件掛到使用者項目上，
// 等同送出時 startTurnWith 做的事：項目帶附件卡與 atts、輸入區清空）
func sendWithImage(t *testing.T, h *Hub, tv *testView, id, text string) (*Item, string) {
	t.Helper()
	it := sendAndWait(t, h, tv, id, text)
	src := writeTestPNG(t, t.TempDir(), "圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	h.mu.Lock()
	c := h.convs[id]
	atts := c.takePendingAttachments()
	real := c.item(it.ID)
	real.Attachments = attachmentsOf(atts)
	real.atts = atts
	cp := *real
	h.mu.Unlock()
	if len(tv.waitAttachments(id, 0)) != 0 {
		t.Fatal("送出後輸入區要清空")
	}
	return &cp, cp.Attachments[0].Path
}

// 回溯到帶附件的訊息：附件放回輸入區（複本還在、給模型看的圖還在），不重複
func TestRewindRestoresAttachmentsToComposer(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	u2, stored := sendWithImage(t, h, tv, id, "第二則")
	if len(u2.Attachments) != 1 {
		t.Fatalf("前提：項目帶附件：%+v", u2)
	}
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u2.ID, "files": false, "conversation": true})
	tv.wait("rewound", func(m map[string]any) bool { return m["type"] == "rewound" })
	atts := tv.waitAttachments(id, 1)
	a := atts[0].(map[string]any)
	if a["id"] != u2.Attachments[0].ID || a["name"] != "圖.png" || a["path"] != stored {
		t.Fatalf("放回輸入區的附件：%v", a)
	}
	h.mu.Lock()
	pending := h.convs[id].att.pending
	h.mu.Unlock()
	if len(pending) != 1 || pending[0].SizeBytes == 0 || len(pending[0].ModelImagePaths) == 0 {
		t.Fatalf("附件要帶完整資料（可以再送出）：%+v", pending)
	}
}

// 重啟後記憶體裡的附件沒了：由項目存檔的卡片還原
func TestRestoreAttachmentsFromWireAfterRestart(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	u, stored := sendWithImage(t, h, tv, id, "帶圖")
	h.mu.Lock()
	c := h.convs[id]
	it := c.item(u.ID)
	it.atts = nil // 模擬重啟
	h.removeItem(c, it)
	c.restoreAttachments(it)
	pending := c.att.pending
	h.mu.Unlock()
	if len(pending) != 1 || pending[0].StoredPath != stored || pending[0].Kind != attKindImage || pending[0].SizeBytes == 0 || len(pending[0].ModelImagePaths) == 0 {
		t.Fatalf("由卡片還原：%+v", pending)
	}
}

func TestRestoreAttachmentsSkipsDuplicatesAndMissingFiles(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	u, stored := sendWithImage(t, h, tv, id, "帶圖")
	h.mu.Lock()
	c := h.convs[id]
	it := c.item(u.ID)
	c.restoreAttachments(it)
	c.restoreAttachments(it) // 同一個 id 不重複
	if n := len(c.att.pending); n != 1 {
		h.mu.Unlock()
		t.Fatalf("不重複加：%d", n)
	}
	c.att.pending = nil
	h.mu.Unlock()
	_ = os.Remove(stored)
	h.mu.Lock()
	c.restoreAttachments(it)
	n := len(c.att.pending)
	h.mu.Unlock()
	if n != 0 {
		t.Fatal("複本不見了就不放回")
	}
}
