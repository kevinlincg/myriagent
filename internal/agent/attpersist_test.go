package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPendingAttachmentsSurviveRestart(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	source := filepath.Join(t.TempDir(), "待送.txt")
	if err := os.WriteFile(source, []byte("保留尚未送出的附件"), 0600); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	c := h.convs[id]
	c.Meta.IsDraft = false
	h.addAttachments(tv.v, c, []string{source})
	h.mu.Unlock()
	waitFor(t, "匯入待送附件", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return c.hasPendingAttachments() })
	h.shutdown()
	h2 := &Hub{root: h.root, convs: map[string]*Conv{}}
	h2.loadConversations()
	restored := h2.convs[id]
	if restored == nil || !restored.hasPendingAttachments() {
		t.Fatal("背景重啟後未送出的附件遺失")
	}
	if got := restored.att.pending[0].FileName; got != "待送.txt" {
		t.Fatalf("附件名稱：%s", got)
	}
}

func TestPendingAttachmentRemovalAndSendStayCleared(t *testing.T) {
	for _, operation := range []string{"remove", "send"} {
		t.Run(operation, func(t *testing.T) {
			h := &Hub{root: t.TempDir()}
			c := &Conv{Meta: ConvMeta{ID: "c_pending", Title: "待送附件"}}
			c.init()
			a, err := attImportBytes([]byte("待送文件"), "文件.txt", h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID), false)
			if err != nil {
				t.Fatal(err)
			}
			c.attState().pending = append(c.att.pending, a)
			c.save(h)
			if operation == "remove" {
				h.removeAttachment(c, a.ID)
			} else {
				list := c.takePendingAttachments()
				c.Items = []*Item{{Kind: "User", Status: "Done", Attachments: attachmentsOf(list)}}
			}
			c.save(h)
			h.convs = map[string]*Conv{}
			h.loadConversations()
			if restored := h.convs[c.Meta.ID]; restored == nil || restored.hasPendingAttachments() {
				t.Fatal("已移除或送出的附件不應重新出現在輸入區")
			}
			if operation == "send" && len(h.convs[c.Meta.ID].Items[0].Attachments) != 1 {
				t.Fatal("送出後仍須保留訊息的附件")
			}
		})
	}
}

func TestPendingAttachmentRestoreSkipsInvalidAndDoesNotWrite(t *testing.T) {
	h := &Hub{root: t.TempDir()}
	c := &Conv{Meta: ConvMeta{ID: "c_pending"}}
	c.init()
	a, err := attImportBytes([]byte("尚可讀取"), "文件.txt", h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID), false)
	if err != nil {
		t.Fatal(err)
	}
	missing := *a
	missing.ID = "missing"
	missing.StoredPath = filepath.Join(h.attachmentDir(c.Meta.ID), "消失.txt")
	outside := *a
	outside.ID = "outside"
	outside.StoredPath = filepath.Join(t.TempDir(), "別的文件.txt")
	if err := os.WriteFile(outside.StoredPath, []byte("不該載入"), 0600); err != nil {
		t.Fatal(err)
	}
	a.ModelImagePaths = []string{outside.StoredPath, missing.StoredPath}
	c.attState().pending = []*attachment{nil, &missing, &outside, a, a}
	c.save(h)
	path := filepath.Join(h.convDir(c.Meta.ID), "pending-attachments.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.attachmentDir(c.Meta.ID), 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.attachmentDir(c.Meta.ID), 0700) })
	h.convs = map[string]*Conv{}
	h.loadConversations()
	restored := h.convs[c.Meta.ID]
	if restored == nil || len(restored.attState().pending) != 1 {
		t.Fatal("只能還原一個存在於本對話的附件")
	}
	if len(restored.att.pending[0].ModelImagePaths) != 0 {
		t.Fatal("不能沿用外部或遺失的模型圖片")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatal("載入不應修改側存檔")
	}
}

func TestPendingAttachmentsDoNotPersistNewDraft(t *testing.T) {
	h := &Hub{root: t.TempDir()}
	c := &Conv{Meta: ConvMeta{ID: "c_draft", IsDraft: true}}
	c.init()
	c.attState().pending = []*attachment{{ID: "pending"}}
	c.save(h)
	if _, err := os.Stat(h.convDir(c.Meta.ID)); !os.IsNotExist(err) {
		t.Fatal("未送出新草稿仍不保存")
	}
}

func TestPendingAttachmentComposerChangeMarksSave(t *testing.T) {
	h := &Hub{root: t.TempDir(), views: map[*View]struct{}{}}
	c := &Conv{Meta: ConvMeta{ID: "c_pending"}}
	c.init()
	c.dirtyComp = true
	c.flush(h)
	if !c.needSave {
		t.Fatal("待送附件變更必須沿用定期存檔")
	}
}
