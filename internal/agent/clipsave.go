package agent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// 剪貼簿與另存（照 C# 的 Hub/AgentHub.Files.cs）：copyText、copyItem、saveFile、copyMedia。
// saveFile、copyMedia 只收「畫面上出現過」的本機檔案（對應 C# 的 LocalMediaUrls.IsSaveAllowed）：產生 /media 網址（mediaURL）時登記，
// 回覆裡的本機檔案連結由渲染登記（allowSavePath）。成功與失敗的提示都只給發出指令的視窗。

func init() {
	registerCommand("copyText", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if text, ok := msg["text"].(string); ok {
			write := clipboardWriteText
			go func() { _ = write(text) }() // 失敗只記錄（C# 同：寫不進去什麼都不提示）
		}
	})
	registerCommand("copyItem", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		// 代理回覆的「複製」：網頁只有轉好的 HTML，Markdown 原文在這裡
		if c == nil {
			return
		}
		if it := c.item(str(msg, "itemId")); it != nil && it.Kind == "Assistant" && it.Text != "" {
			text, write := it.Text, clipboardWriteText
			go func() { _ = write(text) }()
		}
	})
	registerCommand("saveFile", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.saveFile(v, str(msg, "path"))
	})
	registerCommand("copyMedia", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.copyMedia(v, str(msg, "path"))
	})
}

// savablePaths：可以另存、複製的本機檔案（最近用到的 20000 筆；列一次幾千張圖的資料夾就登記幾千筆，不會無限累積）
type savablePaths struct {
	mu   sync.Mutex
	seq  int64
	last map[string]int64
}

const maxSavablePaths = 20_000

var savable = &savablePaths{last: map[string]int64{}}

func normalSavePath(p string) string {
	if !isLocalPath(p) {
		return ""
	}
	return filepath.Clean(p)
}

// allowSavePath：登記畫面上出現過的本機檔案
func allowSavePath(p string) {
	n := normalSavePath(p)
	if n == "" {
		return
	}
	s := savable
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.last[n] = s.seq
	if len(s.last) > maxSavablePaths {
		cutoff := s.seq - int64(maxSavablePaths)*9/10
		for k, v := range s.last {
			if v <= cutoff {
				delete(s.last, k)
			}
		}
	}
}

func revokeSavePath(p string) {
	if n := normalSavePath(p); n != "" {
		savable.mu.Lock()
		delete(savable.last, n)
		savable.mu.Unlock()
	}
}

func isSavePathAllowed(p string) bool {
	n := normalSavePath(p)
	if n == "" {
		return false
	}
	savable.mu.Lock()
	defer savable.mu.Unlock()
	_, ok := savable.last[n]
	return ok
}

// probeSaveTarget（goroutine）：檢查是檔案；回 false 時已提示。what＝「另存」或「複製」
func (h *Hub) probeSaveTarget(v *View, p, what string) bool {
	switch probePath(p) {
	case "timeout":
		h.toastToLocked(v, "無法存取（逾時）："+p, "error")
	case "missing":
		h.toastToLocked(v, "找不到檔案："+p, "error")
	case "dir":
		h.toastToLocked(v, "這是資料夾，不能"+what+"："+p, "error")
	default:
		return true
	}
	return false
}

// saveFile（呼叫時持有 h.mu）：「另存新檔」。原檔不動；先寫到目的資料夾的暫存檔再取代，寫到一半失敗不會毀掉已有的目的檔
func (h *Hub) saveFile(v *View, p string) {
	if strings.TrimSpace(p) == "" {
		return
	}
	if !isSavePathAllowed(p) {
		h.toastTo(v, "只能另存回覆或預覽中出現的本機檔案", "error")
		return
	}
	pick := pickSaveFileDialog
	go func() {
		if !h.probeSaveTarget(v, p, "另存") {
			return
		}
		dest := pick(filepath.Base(p))
		if dest == "" {
			return // 取消
		}
		if sameFile(p, dest) {
			h.toastToLocked(v, "選的位置就是原始檔案，不需要另存", "info")
			return
		}
		if err := copyReplacing(p, dest); err != nil {
			h.toastToLocked(v, "無法另存："+err.Error(), "error")
			return
		}
		h.toastToLocked(v, "已另存："+filepath.Base(dest), "info")
	}()
}

// copyMedia（呼叫時持有 h.mu）：把檔案以檔案清單放進剪貼簿（貼到檔案管理員就是複製這個檔；原檔不動）
func (h *Hub) copyMedia(v *View, p string) {
	if strings.TrimSpace(p) == "" {
		return
	}
	if !isSavePathAllowed(p) {
		h.toastTo(v, "只能複製回覆或預覽中出現的本機檔案", "error")
		return
	}
	write := clipboardWriteFile
	go func() {
		if !h.probeSaveTarget(v, p, "複製") {
			return
		}
		if err := write(p); err != nil {
			h.toastToLocked(v, "剪貼簿正被其他程式使用，請再試一次", "error")
			return
		}
		h.toastToLocked(v, "已複製 "+filepath.Base(p)+"，可以貼到檔案管理員或其他程式", "info")
	}()
}

// sameFile：選的目的地就是原檔（路徑相同或同一個檔案）
func sameFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

// copyReplacing：複製到目的資料夾的暫存檔再取代目的檔；失敗時刪掉暫存檔，原本的目的檔保留
func copyReplacing(src, dest string) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return fail(err)
	}
	defer in.Close()
	if _, err := io.Copy(tmp, in); err != nil {
		return fail(err)
	}
	if fi, err := in.Stat(); err == nil {
		_ = tmp.Chmod(fi.Mode().Perm())
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("%w", err)
	}
	return nil
}
