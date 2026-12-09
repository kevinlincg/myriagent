package agent

import (
	"encoding/base64"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// composerOf：一則 composer 訊息裡的附件陣列與 busy
func composerOf(m map[string]any) (atts []any, busy bool, ok bool) {
	if m["type"] != "composer" {
		return nil, false, false
	}
	c, _ := m["composer"].(map[string]any)
	atts, _ = c["attachments"].([]any)
	busy, _ = c["busy"].(bool)
	return atts, busy, true
}

// waitAttachments 等到某個對話的 composer 帶 n 個附件而且不忙
func (tv *testView) waitAttachments(id string, n int) []any {
	tv.t.Helper()
	m := tv.wait("composer 附件數 "+itoa(n), func(m map[string]any) bool {
		atts, busy, ok := composerOf(m)
		return ok && m["conversationId"] == id && len(atts) == n && !busy
	})
	atts, _, _ := composerOf(m)
	return atts
}

func (tv *testView) waitToast(sub string) map[string]any {
	tv.t.Helper()
	return tv.wait("toast "+sub, func(m map[string]any) bool {
		s, _ := m["text"].(string)
		return m["type"] == "toast" && strings.Contains(s, sub)
	})
}

func (tv *testView) countMsgs(f func(map[string]any) bool) int {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	n := 0
	for _, m := range tv.msgs {
		if f(m) {
			n++
		}
	}
	return n
}

func writeTestPNG(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, pngBytes(t, 30, 20, color.NRGBA{200, 100, 50, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAddPathAttachmentShowsInComposer(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	// 匯入中：busy 與進度文字
	tv.wait("匯入中", func(m map[string]any) bool {
		_, busy, ok := composerOf(m)
		c, _ := m["composer"].(map[string]any)
		return ok && busy && c["busyText"] == "正在處理「圖.png」…"
	})
	atts := tv.waitAttachments(id, 1)
	a := atts[0].(map[string]any)
	if a["name"] != "圖.png" || a["kind"] != "Image" || a["size"] == "" || a["thumbUrl"] == nil || a["url"] == nil {
		t.Fatalf("附件的形狀：%v", a)
	}
	stored := a["path"].(string)
	if want := filepath.Join(h.root, "conversations", id, "attachments", "圖.png"); stored != want {
		t.Fatalf("存放位置 %q，要 %q", stored, want)
	}
	if _, err := os.Stat(stored); err != nil {
		t.Fatal("複本不在", err)
	}
	// 複本登記成可另存、可複製
	if !isSavePathAllowed(stored) {
		t.Fatal("附件的複本要可以另存")
	}
	// 重新打開對話時 composer 仍帶著附件
	h.mu.Lock()
	comp := h.convs[id].composer()
	h.mu.Unlock()
	if len(comp.Attachments) != 1 || comp.Busy {
		t.Fatalf("composer：%+v", comp)
	}
}

func TestRemoveAttachmentDeletesFiles(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	dir := t.TempDir()
	// 大圖：同時有複本與縮圖
	big := filepath.Join(dir, "big.png")
	os.WriteFile(big, pngBytes(t, 3000, 50, color.NRGBA{1, 1, 1, 255}), 0o644)
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": big})
	atts := tv.waitAttachments(id, 1)
	a := atts[0].(map[string]any)
	attID, stored := a["id"].(string), a["path"].(string)
	h.mu.Lock()
	model := h.convs[id].att.pending[0].ModelImagePaths[0]
	h.mu.Unlock()
	if model == stored {
		t.Fatal("測試前提：要有縮圖")
	}
	tv.send(map[string]any{"cmd": "removeAttachment", "conversationId": id, "id": attID})
	tv.waitAttachments(id, 0)
	for _, p := range []string{stored, model} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s 要被刪掉：%v", p, err)
		}
	}
	if isSavePathAllowed(stored) {
		t.Fatal("拿掉後不再可另存")
	}
	// 拿掉不存在的 id 沒事
	tv.send(map[string]any{"cmd": "removeAttachment", "conversationId": id, "id": "不存在"})
}

func TestAttachLimitDirectoriesAndNonLocal(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	dir := t.TempDir()
	var paths []any
	for i := 0; i < 22; i++ {
		paths = append(paths, writeTestPNG(t, dir, "p"+itoa(i)+".png"))
	}
	paths = append(paths, dir, "//server/share/x.txt", "relative.txt", "   ", filepath.Join(dir, "沒有.txt"))
	tv.send(map[string]any{"cmd": "addFiles", "conversationId": id, "additionalPaths": paths})
	tv.waitToast("每則訊息最多附 20 個檔案")
	tv.waitToast("資料夾不能直接附加")
	tv.waitToast("網路共用資料夾")
	atts := tv.waitAttachments(id, 20)
	if len(atts) != 20 {
		t.Fatal(len(atts))
	}
	// 滿了再加：名額 0
	extra := writeTestPNG(t, dir, "extra.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": extra})
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.convs[id].att.pending) + h.convs[id].att.importing
		h.mu.Unlock()
		if n != 20 {
			t.Fatalf("超過名額的不能加：%d", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAddFilesWithoutPathsDoesNothing(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "addFiles", "conversationId": id})
	tv.send(map[string]any{"cmd": "addFiles", "conversationId": id, "additionalPaths": []any{}})
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id})
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.convs[id]; c.att != nil && (len(c.att.pending) > 0 || c.att.importing > 0) {
		t.Fatal("沒有路徑不該加任何東西")
	}
}

func TestAttachCommandUsesPicker(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "選的.png")
	old := pickFilesDialog
	pickFilesDialog = func() []string { return []string{src} }
	t.Cleanup(func() { pickFilesDialog = old })
	tv.send(map[string]any{"cmd": "attach", "conversationId": id})
	atts := tv.waitAttachments(id, 1)
	if atts[0].(map[string]any)["name"] != "選的.png" {
		t.Fatalf("%v", atts[0])
	}
	// 取消（空清單）什麼都不加
	pickFilesDialog = func() []string { return nil }
	tv.send(map[string]any{"cmd": "attach", "conversationId": id})
	time.Sleep(150 * time.Millisecond)
	if n := len(tv.waitAttachments(id, 1)); n != 1 {
		t.Fatal(n)
	}
}

func dataURL(mime string, b []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

func TestPasteImage(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	png := pngBytes(t, 16, 16, color.NRGBA{5, 6, 7, 255})
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": dataURL("image/png", png), "name": "image.png"})
	atts := tv.waitAttachments(id, 1)
	name := atts[0].(map[string]any)["name"].(string)
	if !strings.HasPrefix(name, "貼上的圖片_") || !strings.HasSuffix(name, ".png") {
		t.Fatalf("預設檔名：%q", name)
	}
	// 有檔名就用它；jpeg 的預設副檔名不影響（名字帶副檔名）
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": dataURL("image/png", png), "name": "我的圖.png"})
	atts = tv.waitAttachments(id, 2)
	if atts[1].(map[string]any)["name"] != "我的圖.png" {
		t.Fatalf("%v", atts[1])
	}
	// 沒帶名字、類型是 jpeg → .jpg
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": dataURL("image/jpeg", jpegWithOrientation(t, 8, 8, 0))})
	atts = tv.waitAttachments(id, 3)
	if n := atts[2].(map[string]any)["name"].(string); !strings.HasSuffix(n, ".jpg") {
		t.Fatalf("jpeg 預設副檔名：%q", n)
	}
	// 壞資料：提示、不加
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": "data:image/png;base64,###不是base64###"})
	tv.waitToast("貼上的圖片格式無法讀取")
	// 不是 data:image/ 的靜默忽略
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": dataURL("text/plain", []byte("x"))})
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": "沒有逗號"})
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": ""})
	tv.waitAttachments(id, 3)
}

func TestImportFailureToastsAndFreesSlot(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	// 貼上的內容不是圖片（但標頭說是 PNG）：照樣收下，只是沒有給模型的圖
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": dataURL("image/png", []byte("不是圖")), "name": "壞.png"})
	atts := tv.waitAttachments(id, 1)
	if atts[0].(map[string]any)["name"] != "壞.png" {
		t.Fatal(atts)
	}
	h.mu.Lock()
	n := len(h.convs[id].att.pending[0].ModelImagePaths)
	h.mu.Unlock()
	if n != 0 {
		t.Fatal("損毀的圖不給模型")
	}
	// 附件資料夾被占住而建不起來：失敗 toast，名額歸還
	blocker := filepath.Join(h.root, "conversations", id)
	os.RemoveAll(blocker)
	os.WriteFile(blocker, []byte("x"), 0o644)
	src := writeTestPNG(t, t.TempDir(), "a.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitToast("附加「a.png」失敗")
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.mu.Lock()
		imp := h.convs[id].att.importing
		h.mu.Unlock()
		if imp == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("匯入失敗後 importing 要歸零")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRemoveAttachmentByUploadID(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "up.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	atts := tv.waitAttachments(id, 1)
	attID := atts[0].(map[string]any)["id"].(string)
	// 網頁上傳的附件：上傳 id → 附件 id
	h.mu.Lock()
	h.convs[id].attState().uploadAttachments["UP1"] = attID
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "removeAttachment", "conversationId": id, "id": "UP1"})
	tv.waitAttachments(id, 0)
	// 還在下載的上傳：記下來，匯入完不加進輸入區
	h.mu.Lock()
	st := h.convs[id].attState()
	st.uploadInFlight["UP2"] = true
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "removeAttachment", "conversationId": id, "id": "UP2"})
	h.mu.Lock()
	defer h.mu.Unlock()
	if !st.uploadRemoved["UP2"] {
		t.Fatal("下載中的上傳要記成已移除")
	}
}

func TestDeletedConversationDuringImportLeavesNoFolder(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	gate := make(chan struct{})
	h.mu.Lock()
	c := h.convs[id]
	h.importAsync(c, "慢.png", func() (*attachment, error) {
		<-gate
		return attImportBytes(pngBytes(t, 10, 10, color.NRGBA{1, 2, 3, 255}), "慢.png", h.attachmentDir(id), h.modelImageDir(id), true)
	})
	delete(h.convs, id) // 匯入期間草稿被丟棄
	h.mu.Unlock()
	close(gate)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.mu.Lock()
		imp := c.att.importing
		h.mu.Unlock()
		if imp == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("匯入沒結束")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(h.root, "conversations", id)); !os.IsNotExist(err) {
		t.Fatalf("對話不在了不能留下資料夾：%v", err)
	}
	_ = tv
}

func TestTakePendingAttachmentsAndModelImages(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "給模型.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	h.mu.Lock()
	c := h.convs[id]
	list := c.takePendingAttachments()
	left := len(c.att.pending)
	h.mu.Unlock()
	if len(list) != 1 || left != 0 {
		t.Fatalf("取走：%d 剩 %d", len(list), left)
	}
	tv.waitAttachments(id, 0) // 取走後 composer 重送
	imgs := attModelImages(list)
	if len(imgs) != 1 || imgs[0][0] != "image/png" {
		t.Fatalf("模型圖片：%v", imgs)
	}
	if raw, _ := base64.StdEncoding.DecodeString(imgs[0][1]); len(raw) == 0 {
		t.Fatal("base64 空的")
	}
	if got := attachmentsOf(list); len(got) != 1 || got[0].Name != "給模型.png" {
		t.Fatalf("%v", got)
	}
}
