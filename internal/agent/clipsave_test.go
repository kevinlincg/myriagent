package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClipboard：換掉系統剪貼簿與另存對話框；回傳收到的東西
type fakeClipboard struct {
	mu    sync.Mutex
	texts []string
	files []string
	save  string // 另存對話框要回的路徑（空＝取消）
	fail  bool
	asked []string
}

func installFakeClipboard(t *testing.T) *fakeClipboard {
	t.Helper()
	f := &fakeClipboard{}
	oldT, oldF, oldS := clipboardWriteText, clipboardWriteFile, pickSaveFileDialog
	clipboardWriteText = func(s string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.texts = append(f.texts, s)
		return nil
	}
	clipboardWriteFile = func(p string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail {
			return errors.New("busy")
		}
		f.files = append(f.files, p)
		return nil
	}
	pickSaveFileDialog = func(name string) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.asked = append(f.asked, name)
		return f.save
	}
	t.Cleanup(func() { clipboardWriteText, clipboardWriteFile, pickSaveFileDialog = oldT, oldF, oldS })
	return f
}

func (f *fakeClipboard) waitText(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		for _, x := range f.texts {
			if x == want {
				f.mu.Unlock()
				return
			}
		}
		f.mu.Unlock()
	}
	t.Fatalf("剪貼簿沒收到 %q", want)
}

func (f *fakeClipboard) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.texts) + len(f.files)
}

func TestCopyTextWritesClipboard(t *testing.T) {
	f := installFakeClipboard(t)
	_, tv := newTestHub(t)
	tv.send(map[string]any{"cmd": "copyText", "text": "驗證碼 ABCD"})
	f.waitText(t, "驗證碼 ABCD")
	tv.send(map[string]any{"cmd": "copyText", "text": ""}) // 空字串也算有 text
	f.waitText(t, "")
	before := f.count()
	tv.send(map[string]any{"cmd": "copyText"}) // 沒有 text 欄位不處理
	tv.send(map[string]any{"cmd": "copyText", "text": 42})
	time.Sleep(100 * time.Millisecond)
	if f.count() != before {
		t.Fatal("沒有字串的 copyText 不該寫剪貼簿")
	}
}

func TestCopyItemOnlyAssistantMarkdown(t *testing.T) {
	f := installFakeClipboard(t)
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	c := h.convs[id]
	asst := c.addItem("Assistant")
	asst.Text = "## 標題\n\n**粗體** 原文"
	asst.HTML = "<h2>標題</h2>"
	user := c.addItem("User")
	user.Text = "使用者的話"
	empty := c.addItem("Assistant")
	asstID, userID, emptyID := asst.ID, user.ID, empty.ID
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "copyItem", "conversationId": id, "itemId": asstID})
	f.waitText(t, "## 標題\n\n**粗體** 原文") // 複製的是 Markdown 原文不是 HTML
	tv.send(map[string]any{"cmd": "copyItem", "conversationId": id, "itemId": userID})
	tv.send(map[string]any{"cmd": "copyItem", "conversationId": id, "itemId": emptyID})
	tv.send(map[string]any{"cmd": "copyItem", "conversationId": id, "itemId": "不存在"})
	tv.send(map[string]any{"cmd": "copyItem", "conversationId": "沒這個對話", "itemId": asstID})
	time.Sleep(100 * time.Millisecond)
	if f.count() != 1 {
		t.Fatalf("只有助理回覆可以複製：%d 次", f.count())
	}
}

func TestSaveFileOnlyAllowedLocalFiles(t *testing.T) {
	f := installFakeClipboard(t)
	_, tv := newTestHub(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "報告.txt")
	os.WriteFile(src, []byte("內容"), 0o644)
	dest := filepath.Join(t.TempDir(), "另存.txt")
	f.save = dest

	// 沒登記過（畫面上沒出現過）的檔案不能存
	tv.send(map[string]any{"cmd": "saveFile", "path": src})
	tv.waitToast("只能另存回覆或預覽中出現的本機檔案")
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("沒登記的檔案不能被存出去")
	}
	if len(f.asked) != 0 {
		t.Fatal("連對話框都不該開")
	}

	allowSavePath(src)
	tv.send(map[string]any{"cmd": "saveFile", "path": src})
	tv.waitToast("已另存：另存.txt")
	if b, _ := os.ReadFile(dest); string(b) != "內容" {
		t.Fatalf("目的檔：%q", b)
	}
	if len(f.asked) != 1 || f.asked[0] != "報告.txt" {
		t.Fatalf("預設檔名要是原檔名：%v", f.asked)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("原檔要保留")
	}
	// 目的資料夾沒有殘留的暫存檔
	entries, _ := os.ReadDir(filepath.Dir(dest))
	if len(entries) != 1 {
		t.Fatalf("目的資料夾：%v", entries)
	}
}

func TestSaveFileCancelSameFileMissingAndDir(t *testing.T) {
	f := installFakeClipboard(t)
	_, tv := newTestHub(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	os.WriteFile(src, []byte("x"), 0o644)
	allowSavePath(src)
	allowSavePath(dir)
	missing := filepath.Join(dir, "不在.txt")
	allowSavePath(missing)

	// 取消：不提示、不寫
	f.save = ""
	tv.send(map[string]any{"cmd": "saveFile", "path": src})
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		n := len(f.asked)
		f.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("對話框沒開")
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := tv.countMsgs(func(m map[string]any) bool { return m["type"] == "toast" }); n != 0 {
		t.Fatalf("取消不該有提示：%d", n)
	}
	// 選到原檔
	f.save = src
	tv.send(map[string]any{"cmd": "saveFile", "path": src})
	tv.waitToast("選的位置就是原始檔案，不需要另存")
	if b, _ := os.ReadFile(src); string(b) != "x" {
		t.Fatal("原檔不能被動到")
	}
	tv.send(map[string]any{"cmd": "saveFile", "path": missing})
	tv.waitToast("找不到檔案：" + missing)
	tv.send(map[string]any{"cmd": "saveFile", "path": dir})
	tv.waitToast("這是資料夾，不能另存")
	// 非本機路徑與空路徑
	tv.send(map[string]any{"cmd": "saveFile", "path": "relative.txt"})
	tv.send(map[string]any{"cmd": "saveFile", "path": ""})
}

func TestCopyMedia(t *testing.T) {
	f := installFakeClipboard(t)
	_, tv := newTestHub(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "影片.mp4")
	os.WriteFile(src, []byte("v"), 0o644)
	tv.send(map[string]any{"cmd": "copyMedia", "path": src})
	tv.waitToast("只能複製回覆或預覽中出現的本機檔案")
	if len(f.files) != 0 {
		t.Fatal("沒登記的不能複製")
	}
	allowSavePath(src)
	tv.send(map[string]any{"cmd": "copyMedia", "path": src})
	tv.waitToast("已複製 影片.mp4")
	if len(f.files) != 1 || f.files[0] != src {
		t.Fatalf("剪貼簿的檔案：%v", f.files)
	}
	f.fail = true
	tv.send(map[string]any{"cmd": "copyMedia", "path": src})
	tv.waitToast("剪貼簿正被其他程式使用，請再試一次")
	missing := filepath.Join(dir, "不在.png")
	allowSavePath(missing)
	tv.send(map[string]any{"cmd": "copyMedia", "path": missing})
	tv.waitToast("找不到檔案：" + missing)
	allowSavePath(dir)
	tv.send(map[string]any{"cmd": "copyMedia", "path": dir})
	tv.waitToast("這是資料夾，不能複製")
}

// 提示只給發出指令的視窗
func TestSaveToastsOnlyToSender(t *testing.T) {
	installFakeClipboard(t)
	h, tv := newTestHub(t)
	var mu sync.Mutex
	var other []map[string]any
	v2 := h.addView(func(b []byte) error {
		mu.Lock()
		other = append(other, map[string]any{"raw": string(b)})
		mu.Unlock()
		return nil
	})
	h.mu.Lock()
	v2.ready = true
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "saveFile", "path": "/不在/登記.txt"})
	tv.waitToast("只能另存")
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, m := range other {
		if strings.Contains(m["raw"].(string), "只能另存") {
			t.Fatal("別的視窗不該收到另存的提示")
		}
	}
}

func TestSavablePathsRegistryAndEviction(t *testing.T) {
	old := savable
	savable = &savablePaths{last: map[string]int64{}}
	t.Cleanup(func() { savable = old })
	allowSavePath("/a/b/../c.txt")
	if !isSavePathAllowed("/a/c.txt") {
		t.Fatal("路徑要正規化")
	}
	allowSavePath("相對路徑")
	allowSavePath("//server/x")
	if isSavePathAllowed("相對路徑") || isSavePathAllowed("//server/x") || isSavePathAllowed("") {
		t.Fatal("只認這台的完整路徑")
	}
	revokeSavePath("/a/c.txt")
	if isSavePathAllowed("/a/c.txt") {
		t.Fatal("撤銷")
	}
	for i := 0; i < maxSavablePaths+500; i++ {
		allowSavePath("/f/" + itoa(i))
	}
	savable.mu.Lock()
	n := len(savable.last)
	savable.mu.Unlock()
	if n > maxSavablePaths || !isSavePathAllowed("/f/"+itoa(maxSavablePaths+499)) || isSavePathAllowed("/f/0") {
		t.Fatalf("超過上限時先丟最久沒用的：%d", n)
	}
}

func TestMediaURLRegistersForSave(t *testing.T) {
	p := "/tmp/attach-test-registered/圖.png"
	if isSavePathAllowed(p) {
		t.Fatal("前提")
	}
	_ = mediaURL(p)
	if !isSavePathAllowed(p) {
		t.Fatal("產生 /media 網址時要登記")
	}
}

func TestCopyReplacingKeepsDestOnFailure(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "目的.txt")
	os.WriteFile(dest, []byte("舊的"), 0o644)
	if err := copyReplacing(filepath.Join(dir, "不存在"), dest); err == nil {
		t.Fatal("來源不存在要失敗")
	}
	if b, _ := os.ReadFile(dest); string(b) != "舊的" {
		t.Fatal("失敗時已有的目的檔要保留")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("暫存檔要清掉：%v", entries)
	}
	src := filepath.Join(dir, "新.txt")
	os.WriteFile(src, []byte("新的"), 0o600)
	if err := copyReplacing(src, dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "新的" {
		t.Fatal("要取代")
	}
	// 目的資料夾不存在
	if err := copyReplacing(src, filepath.Join(dir, "沒有", "x")); err == nil {
		t.Fatal("目的資料夾不存在要失敗")
	}
}
