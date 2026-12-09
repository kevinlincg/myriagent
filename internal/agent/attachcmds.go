package agent

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 輸入區的附件（照 C# 的 Hub/AgentHub.Files.cs「附件」一節）：attach（選檔對話框）、addFiles（拖放的檔案路徑）、addPathAttachment
// （檔案瀏覽器的「加入附件」）、pasteImage（貼上的圖片）、removeAttachment。匯入（複製、縮圖、影片抽畫面）都在背景，
// 進度以 composer 的 busy／busyText 讓網頁顯示；失敗跳錯誤 toast。待送附件放在 Conv.att，送出時由送出流程取走（takePendingAttachments）。

func init() {
	registerCommand("attach", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			go h.attachPicked(v, c.Meta.ID, pickFilesDialog)
		}
	})
	registerCommand("addFiles", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		// 路徑由外殼（Mac 的視窗程式）在拖放時代填進 additionalPaths；瀏覽器沒有檔案路徑，網頁會自己提示
		if c != nil {
			h.addAttachments(v, c, stringList(msg["additionalPaths"]))
		}
	})
	registerCommand("addPathAttachment", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if p := str(msg, "path"); c != nil && p != "" {
			h.addAttachments(v, c, []string{p})
		}
	})
	registerCommand("pasteImage", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.pasteImage(v, c, str(msg, "dataUrl"), str(msg, "name"))
	})
	registerCommand("removeAttachment", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if id, ok := msg["id"].(string); ok {
			h.removeAttachment(c, id)
		}
	})
}

func stringList(x any) []string {
	var out []string
	switch l := x.(type) {
	case []string:
		return l
	case []any:
		for _, e := range l {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// attState：一個對話輸入區的附件狀態（都在 h.mu 之下）
type attState struct {
	pending       []*attachment
	importing     int    // 匯入中的個數（也佔每則訊息的名額）
	importingText string // 匯入中的進度文字
	// 網頁上傳的附件（瀏覽器版、其他電腦的桌面）：網頁只知道上傳 id。已匯入的記對應的附件 id；還在下載或匯入的記在 inFlight，
	// 這時被 removeAttachment 就記進 removed，匯入完不加進輸入區
	uploadAttachments map[string]string
	uploadInFlight    map[string]bool
	uploadRemoved     map[string]bool
}

func (c *Conv) attState() *attState {
	if c.att == nil {
		c.att = &attState{uploadAttachments: map[string]string{}, uploadInFlight: map[string]bool{}, uploadRemoved: map[string]bool{}}
	}
	return c.att
}

func (h *Hub) attachmentDir(convID string) string {
	return filepath.Join(h.convDir(convID), "attachments")
}
func (h *Hub) modelImageDir(convID string) string {
	return filepath.Join(h.attachmentDir(convID), ".model")
}

// attWire：給網頁看的附件（docs/web-protocol.md 的 Attachment）。圖片的縮圖是 /thumb（320，同 C# 的 ItemRenderer）；
// 影片用第一張擷取的畫面的縮圖，沒有擷取到畫面就沒有縮圖（C# 用 Windows 外殼的影片縮圖，這裡沒有）
const attThumbSize = 320

func attWire(a *attachment) Attachment {
	w := Attachment{ID: a.ID, Name: a.FileName, Kind: a.Kind, Size: attFormatSize(a.SizeBytes), Path: a.StoredPath, Wave: a.Waveform}
	switch a.Kind {
	case attKindImage:
		t := thumbURL(a.StoredPath, attThumbSize, "")
		w.ThumbURL = &t
	case attKindVideo:
		if len(a.ModelImagePaths) > 0 {
			t := thumbURL(a.ModelImagePaths[0], attThumbSize, "")
			w.ThumbURL = &t
		}
		info := fmt.Sprintf("%d 張畫面", len(a.ModelImagePaths))
		if a.DurationSeconds > 0 {
			info = attFormatSeconds(a.DurationSeconds) + "・" + info
		}
		w.VideoInfo = &info
	}
	if isDisplayableMedia(a.StoredPath) {
		u := mediaURL(a.StoredPath)
		w.URL = &u
	}
	return w
}

// fillComposerAttachments：c.composer() 用：待送的附件與匯入進度
func (c *Conv) fillComposerAttachments(comp *Composer) {
	if c.att == nil {
		return
	}
	for _, a := range c.att.pending {
		comp.Attachments = append(comp.Attachments, attWire(a))
	}
	if c.att.importing > 0 {
		comp.Busy = true
		t := c.att.importingText
		if t == "" {
			t = "正在處理附件…"
		}
		comp.BusyText = &t
	}
}

// hasPendingAttachments：輸入區有沒有待送的附件
func (c *Conv) hasPendingAttachments() bool { return c.att != nil && len(c.att.pending) > 0 }

// takePendingAttachments：送出時取走輸入區的附件（清空並通知網頁）。呼叫時持有 h.mu
func (c *Conv) takePendingAttachments() []*attachment {
	if c.att == nil || len(c.att.pending) == 0 {
		return nil
	}
	list := c.att.pending
	c.att.pending = nil
	c.dirtyComp = true
	return list
}

// attModelImages：給 Claude 的圖片區塊（media_type、base64）：只取讀得到、而且 media_type 認得的
func attModelImages(list []*attachment) [][2]string {
	var out [][2]string
	for _, a := range list {
		for _, p := range a.ModelImagePaths {
			mt := attClaudeImageMediaType(p)
			if mt == "" {
				continue
			}
			if data, err := os.ReadFile(p); err == nil {
				out = append(out, [2]string{mt, base64.StdEncoding.EncodeToString(data)})
			}
		}
	}
	return out
}

// attachmentsOf：存進 User 項目的附件形狀
func attachmentsOf(list []*attachment) []Attachment {
	out := make([]Attachment, 0, len(list))
	for _, a := range list {
		out = append(out, attWire(a))
	}
	return out
}

// toastTo：toast 帶等級（level：info／error／success）。v 是 nil 時給所有視窗
func (h *Hub) toastTo(v *View, text, level string) {
	m := map[string]any{"type": "toast", "text": text, "level": level}
	if v != nil {
		h.sendTo(v, m)
		return
	}
	h.broadcast(m)
}

func (h *Hub) toastToLocked(v *View, text, level string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.toastTo(v, text, level)
	h.kick()
}

// addAttachments（呼叫時持有 h.mu）：把一批本機檔案加進輸入區
func (h *Hub) addAttachments(v *View, c *Conv, paths []string) {
	if len(paths) == 0 {
		return
	}
	var candidates, files []string
	for _, p := range paths {
		if strings.TrimSpace(p) != "" {
			candidates = append(candidates, p)
		}
	}
	// 先過濾掉不是這台電腦完整路徑的再碰檔案系統（網路共用路徑上的檔案不直接附加）
	for _, p := range candidates {
		if isLocalPath(p) {
			files = append(files, p)
		}
	}
	if len(files) < len(candidates) {
		h.toastTo(nil, "網路共用資料夾上的檔案不能直接附加，請先複製到這台電腦", "error")
	}
	hasDir := false
	var existing []string
	for _, p := range files {
		fi, err := os.Stat(p)
		switch {
		case err != nil:
		case fi.IsDir():
			hasDir = true
		default:
			existing = append(existing, p)
		}
	}
	if hasDir {
		h.toastTo(nil, "資料夾不能直接附加，請把資料夾設為工作資料夾，或選資料夾裡的檔案", "info")
	}
	files = existing

	st := c.attState()
	room := attMaxPerMessage - len(st.pending) - st.importing
	if len(files) > room {
		h.toastTo(nil, fmt.Sprintf("每則訊息最多附 %d 個檔案", attMaxPerMessage), "info")
		files = files[:max(0, room)]
	}
	attDir, modelDir := h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID)
	for _, f := range files {
		f := f
		h.importAsync(c, filepath.Base(f), func() (*attachment, error) { return attImportFile(f, attDir, modelDir) })
	}
}

// importAsync（呼叫時持有 h.mu）：在背景匯入一個附件。匯入中算進名額，composer 帶「正在處理…」；
// 完成後如果對話已被刪或草稿被丟棄，不留下孤兒資料夾
func (h *Hub) importAsync(c *Conv, displayName string, imp func() (*attachment, error)) {
	h.importAsyncDone(c, displayName, imp, nil)
}

// importAsyncDone：同 importAsync，匯入完（持有 h.mu、成功與否都會呼叫）再呼叫 done；attached＝有沒有加進輸入區
func (h *Hub) importAsyncDone(c *Conv, displayName string, imp func() (*attachment, error), done func(a *attachment, err error) (add bool)) {
	st := c.attState()
	st.importing++
	st.importingText = "正在處理「" + displayName + "」…"
	c.dirtyComp = true
	h.kick()
	go func() {
		a, err := imp()
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		st.importing--
		c.dirtyComp = true
		add := err == nil
		if done != nil {
			add = done(a, err) && add
		}
		switch {
		case err != nil:
			h.toastTo(nil, "附加「"+displayName+"」失敗："+err.Error(), "error")
		case !add:
			attRemoveFiles(a)
		case h.convs[c.Meta.ID] == c:
			st.pending = append(st.pending, a)
		default:
			// 匯入期間對話被刪或草稿被丟棄：不留下孤兒資料夾
			_ = os.RemoveAll(h.convDir(c.Meta.ID))
		}
	}()
}

// attRemoveFiles：刪掉附件的複本與給模型看的圖
func attRemoveFiles(a *attachment) {
	if a == nil {
		return
	}
	paths := []string{}
	for _, p := range a.ModelImagePaths {
		if p != a.StoredPath {
			paths = append(paths, p)
		}
	}
	paths = append(paths, a.StoredPath)
	for _, p := range paths {
		revokeSavePath(p)
		_ = os.Remove(p)
	}
}

// pasteImage（呼叫時持有 h.mu）：貼上的圖片（data:image/…;base64,…）
func (h *Hub) pasteImage(v *View, c *Conv, dataURL, name string) {
	if c == nil || strings.TrimSpace(dataURL) == "" {
		return
	}
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 || !strings.HasPrefix(strings.ToLower(dataURL), "data:image/") {
		return
	}
	header := strings.ToLower(dataURL[:comma])
	ext := ".png"
	switch {
	case strings.Contains(header, "image/jpeg"):
		ext = ".jpg"
	case strings.Contains(header, "image/gif"):
		ext = ".gif"
	case strings.Contains(header, "image/webp"):
		ext = ".webp"
	}
	body := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, dataURL[comma+1:])
	data, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		h.toastTo(v, "貼上的圖片格式無法讀取", "error")
		return
	}
	fileName := name
	if strings.TrimSpace(fileName) == "" || fileName == "image.png" {
		fileName = "貼上的圖片_" + time.Now().Format("20060102_150405") + ext
	}
	attDir, modelDir := h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID)
	h.importAsync(c, fileName, func() (*attachment, error) { return attImportBytes(data, fileName, attDir, modelDir, true) })
}

// removeAttachment（呼叫時持有 h.mu）：拿掉輸入區的附件，刪掉複本。id 可以是附件 id，也可以是網頁上傳的上傳 id
func (h *Hub) removeAttachment(c *Conv, id string) {
	if c == nil {
		return
	}
	st := c.attState()
	found := false
	for _, a := range st.pending {
		if a.ID == id {
			found = true
		}
	}
	if !found {
		if imported, ok := st.uploadAttachments[id]; ok {
			delete(st.uploadAttachments, id)
			id = imported
		} else if st.uploadInFlight[id] {
			st.uploadRemoved[id] = true
			return
		}
	}
	for i, a := range st.pending {
		if a.ID == id {
			st.pending = append(st.pending[:i:i], st.pending[i+1:]...)
			attRemoveFiles(a)
			c.dirtyComp = true
			return
		}
	}
}

// ---- 選檔、另存的系統對話框與剪貼簿（測試換成假的）----

var (
	pickFilesDialog    = osPickFiles
	pickSaveFileDialog = osPickSaveFile
	clipboardWriteText = osClipboardText
	clipboardWriteFile = osClipboardFile
)

// attachPicked（goroutine，不持有鎖）：開選檔對話框，選好的加進輸入區（取消什麼都不做）
func (h *Hub) attachPicked(v *View, convID string, pick func() []string) {
	paths := pick()
	if len(paths) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	if c := h.convs[convID]; c != nil {
		h.addAttachments(v, c, paths)
	}
}

func osPickFiles() []string {
	var out []byte
	var err error
	switch runtime.GOOS {
	case "darwin":
		out, err = exec.Command("osascript",
			"-e", `set fs to choose file with prompt "選擇要附加的檔案" with multiple selections allowed`,
			"-e", `set out to ""`,
			"-e", `repeat with f in fs`,
			"-e", `set out to out & POSIX path of f & linefeed`,
			"-e", `end repeat`,
			"-e", `return out`).Output()
	default:
		out, err = exec.Command("zenity", "--file-selection", "--multiple", "--separator=\n").Output()
	}
	if err != nil {
		return nil // 取消
	}
	var paths []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			paths = append(paths, l)
		}
	}
	return paths
}

// osPickSaveFile：另存新檔的對話框；取消回空字串
func osPickSaveFile(name string) string {
	var out []byte
	var err error
	switch runtime.GOOS {
	case "darwin":
		out, err = exec.Command("osascript",
			"-e", "on run argv",
			"-e", `POSIX path of (choose file name with prompt "另存新檔" default name (item 1 of argv))`,
			"-e", "end run", name).Output()
	default:
		out, err = exec.Command("zenity", "--file-selection", "--save", "--confirm-overwrite", "--filename="+name).Output()
	}
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(out), "\r\n")
}

// osClipboardText：把文字放進系統剪貼簿（macOS：pbcopy；Linux：wl-copy、xclip、xsel 找得到哪個用哪個）
func osClipboardText(text string) error {
	var cmd *exec.Cmd
	switch {
	case runtime.GOOS == "darwin":
		cmd = exec.Command("pbcopy")
	case hasTool("wl-copy"):
		cmd = exec.Command("wl-copy")
	case hasTool("xclip"):
		cmd = exec.Command("xclip", "-selection", "clipboard")
	case hasTool("xsel"):
		cmd = exec.Command("xsel", "--clipboard", "--input")
	default:
		return fmt.Errorf("找不到剪貼簿工具（需要 wl-copy、xclip 或 xsel）")
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// osClipboardFile：把檔案（不是內容）放進剪貼簿，貼到檔案管理員就是複製這個檔
func osClipboardFile(p string) error {
	switch {
	case runtime.GOOS == "darwin":
		return exec.Command("osascript",
			"-e", "on run argv",
			"-e", "set the clipboard to (POSIX file (item 1 of argv))",
			"-e", "end run", p).Run()
	case hasTool("wl-copy"):
		cmd := exec.Command("wl-copy", "--type", "text/uri-list")
		cmd.Stdin = strings.NewReader("file://" + p + "\n")
		return cmd.Run()
	case hasTool("xclip"):
		cmd := exec.Command("xclip", "-selection", "clipboard", "-t", "text/uri-list")
		cmd.Stdin = strings.NewReader("file://" + p + "\n")
		return cmd.Run()
	}
	return fmt.Errorf("找不到剪貼簿工具（需要 wl-copy 或 xclip）")
}

func hasTool(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
