package agent

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 附件（照 C# 的 AgentHub.Files.cs、AgentAttachmentProcessor、AgentAttachmentRules）：使用者選的檔案或貼上的圖片先複製進對話的
// attachments 資料夾，給模型看的圖另外準備（太大、格式不收、方向不對的另存 JPEG；影片以 ffmpeg 擷取畫面），送出時圖片以 base64
// 的 image 區塊附在訊息裡、每個附件的路徑寫在文字後面（代理可以用工具直接讀）。

const (
	maxAttachmentsPerMessage = 20
	maxAttachmentBytes       = 2 << 30 // 單一附件上限（複製進對話資料夾）
	maxImagesPerMessage      = 20      // 一則訊息最多附幾張圖
	maxImageBytesPerMessage  = 20 << 20
	thumbSize                = 320
)

var imageExts = setOf(".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".tif", ".tiff")
var videoExts = setOf(".mp4", ".mov", ".m4v", ".avi", ".mkv", ".webm", ".wmv", ".flv", ".3gp", ".mpg", ".mpeg")
var playableVideoExts = setOf(".mp4", ".m4v", ".webm", ".mov")

// 可直接顯示的圖片。刻意不含 SVG：SVG 可帶腳本，經媒體端點以本頁來源載入有注入風險
var displayableImageExts = setOf(".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico", ".avif")

func setOf(xs ...string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func extOf(p string) string { return strings.ToLower(filepath.Ext(p)) }

// classifyAttachment：Image | Video | Document（照副檔名）
func classifyAttachment(name string) string {
	switch e := extOf(name); {
	case imageExts[e]:
		return "Image"
	case videoExts[e]:
		return "Video"
	}
	return "Document"
}

// claudeImageMediaType：Claude 的圖片區塊收的格式（照副檔名）；不收回空字串
func claudeImageMediaType(p string) string {
	switch extOf(p) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	return ""
}

func isDisplayableMedia(p string) bool {
	e := extOf(p)
	return displayableImageExts[e] || playableVideoExts[e]
}

func formatSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return trimZero(fmt.Sprintf("%.1f", float64(n)/1024)) + " KB"
	case n < 1<<30:
		return trimZero(fmt.Sprintf("%.1f", float64(n)/1024/1024)) + " MB"
	}
	return trimZero(fmt.Sprintf("%.2f", float64(n)/1024/1024/1024)) + " GB"
}

func trimZero(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// formatSeconds：m:ss 或 h:mm:ss
func formatSeconds(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	t := int(sec)
	if t >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", t/3600, t/60%60, t%60)
	}
	return fmt.Sprintf("%d:%02d", t/60, t%60)
}

// mediaURL／thumbURL：本機介面伺服器的媒體端點（server.go 的 /media、media.go 的 /thumb）
func mediaURL(p string) string { return "/media?path=" + url.QueryEscape(p) }

func thumbURL(p string, size int) string {
	return fmt.Sprintf("/thumb?path=%s&size=%d", url.QueryEscape(p), size)
}

// finishAttachmentView 補上畫面要的欄位（縮圖、媒體網址、影片資訊）
func finishAttachmentView(a *Attachment) {
	a.ThumbURL, a.URL, a.VideoInfo = nil, nil, nil
	switch a.Kind {
	case "Image":
		t := thumbURL(a.Path, thumbSize)
		a.ThumbURL = &t
	case "Video":
		src := a.Path
		if len(a.ModelImages) > 0 {
			src = a.ModelImages[0]
		}
		t := thumbURL(src, thumbSize)
		a.ThumbURL = &t
		info := fmt.Sprintf("%d 張畫面", len(a.ModelImages))
		if a.Duration != nil {
			info = formatSeconds(*a.Duration) + "・" + info
		}
		a.VideoInfo = &info
	}
	if isDisplayableMedia(a.Path) {
		u := mediaURL(a.Path)
		a.URL = &u
	}
}

// storedFileName：存進對話資料夾的檔名：去掉不合法字元、保留副檔名、同名加序號（AgentAttachmentRules.MakeStoredFileName）
func storedFileName(original string, exists func(string) bool) string {
	name := filepath.Base(strings.ReplaceAll(original, "\\", "/"))
	if name == "." || name == "/" {
		name = ""
	}
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == 0 || r < 32 {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimRight(strings.TrimSpace(name), ".")
	if r := []rune(name); len(r) > 120 {
		ext := filepath.Ext(name)
		if len([]rune(ext)) > 20 {
			ext = ""
		}
		name = strings.TrimRight(string(r[:120-len([]rune(ext))]), " .") + ext
	}
	if strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name))) == "" {
		name = "附件" + name
	}
	if !exists(name) {
		return name
	}
	stem, ext := strings.TrimSuffix(name, filepath.Ext(name)), filepath.Ext(name)
	for i := 2; i < 10000; i++ {
		c := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if !exists(c) {
			return c
		}
	}
	return fmt.Sprintf("%s (%s)%s", stem, newID(""), ext)
}

func (h *Hub) attachmentDir(convID string) string {
	return filepath.Join(h.convDir(convID), "attachments")
}

// modelImageDir：給模型看的縮圖與影片畫面（附件資料夾底下的隱藏子資料夾）
func (h *Hub) modelImageDir(convID string) string {
	return filepath.Join(h.attachmentDir(convID), ".model")
}

// createStored 在附件資料夾建立新檔（O_EXCL：絕不覆寫別的附件；同時匯入搶到同名時重新挑名字）
func createStored(dir, name string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 100; attempt++ {
		n := storedFileName(name, func(x string) bool { _, err := os.Lstat(filepath.Join(dir, x)); return err == nil })
		f, err := os.OpenFile(filepath.Join(dir, n), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("沒辦法建立「%s」", name)
}

// importFile 把一個本機檔案複製成附件並準備給模型看的圖（在 goroutine 上跑，不持有鎖）
func importFile(src, dir, modelDir string) (Attachment, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return Attachment{}, fmt.Errorf("找不到檔案：%s", src)
	}
	if fi.IsDir() {
		return Attachment{}, fmt.Errorf("「%s」是資料夾", fi.Name())
	}
	if fi.Size() > maxAttachmentBytes {
		return Attachment{}, fmt.Errorf("「%s」超過 %s，請改把檔案放在工作資料夾，在訊息中告訴代理路徑", fi.Name(), formatSize(maxAttachmentBytes))
	}
	in, err := os.Open(src)
	if err != nil {
		return Attachment{}, err
	}
	defer in.Close()
	out, err := createStored(dir, fi.Name())
	if err != nil {
		return Attachment{}, err
	}
	a := Attachment{ID: newID("x"), Name: fi.Name(), Kind: classifyAttachment(fi.Name()), Path: out.Name()}
	n, err := out.ReadFrom(in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(out.Name())
		return Attachment{}, err
	}
	a.Size = formatSize(n)
	prepareAttachment(&a, n, modelDir)
	finishAttachmentView(&a)
	return a, nil
}

// importBytes 把網頁送來的內容（貼上的圖片、拖放的檔案）存成附件
func importBytes(data []byte, name, kind, dir, modelDir string) (Attachment, error) {
	out, err := createStored(dir, name)
	if err != nil {
		return Attachment{}, err
	}
	if kind == "" {
		kind = classifyAttachment(name)
	}
	a := Attachment{ID: newID("x"), Name: filepath.Base(out.Name()), Kind: kind, Path: out.Name(), Size: formatSize(int64(len(data)))}
	_, err = out.Write(data)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(out.Name())
		return Attachment{}, err
	}
	prepareAttachment(&a, int64(len(data)), modelDir)
	finishAttachmentView(&a)
	return a, nil
}

func prepareAttachment(a *Attachment, size int64, modelDir string) {
	switch a.Kind {
	case "Image":
		a.ModelImages = prepareImage(a.Path, a.ID, size, modelDir)
	case "Video":
		prepareVideo(a, modelDir)
	}
}

// deleteAttachmentFiles 刪掉附件的複本與給模型的圖（移除附件時）
func deleteAttachmentFiles(a Attachment) {
	for _, p := range a.ModelImages {
		if p != a.Path {
			_ = os.Remove(p)
		}
	}
	_ = os.Remove(a.Path)
}

// attachmentNote：附在使用者訊息後面的附件說明（AgentAttachmentRules.BuildAttachmentNote，圖片附在訊息中的版本）
func attachmentNote(atts []Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n---\n使用者附加了以下檔案（已存在這台電腦，可用工具直接讀取）：\n")
	for i, a := range atts {
		n := i + 1
		switch a.Kind {
		case "Image":
			if len(a.ModelImages) > 0 {
				fmt.Fprintf(&b, "%d. 圖片「%s」：%s（圖片已附在這則訊息中）\n", n, a.Name, a.Path)
			} else {
				fmt.Fprintf(&b, "%d. 圖片「%s」：%s（無法直接附上，請用工具讀取）\n", n, a.Name, a.Path)
			}
		case "Video":
			length := ""
			if a.Duration != nil {
				length = "長 " + formatSeconds(*a.Duration) + "，"
			}
			frames := "無法擷取畫面，請自行處理原檔"
			if len(a.ModelImages) > 0 {
				var ts []string
				for _, s := range a.Frames {
					ts = append(ts, formatSeconds(s))
				}
				frames = fmt.Sprintf("已附 %d 張畫面（%s）", len(a.ModelImages), strings.Join(ts, "、"))
			}
			fmt.Fprintf(&b, "%d. 影片「%s」：%s（%s%s）\n", n, a.Name, a.Path, length, frames)
		default:
			fmt.Fprintf(&b, "%d. 檔案「%s」：%s\n", n, a.Name, a.Path)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// attachmentPayload：送給代理的文字（原文＋附件說明）與圖片（[媒體型別, base64]；ClaudeAgentSession.BuildPayload）
func attachmentPayload(text string, atts []Attachment) (string, [][2]string) {
	var images [][2]string
	var total int64
	skipped := 0
	for _, a := range atts {
		for _, p := range a.ModelImages {
			mt := claudeImageMediaType(p)
			if mt == "" {
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			if len(images) >= maxImagesPerMessage || total+int64(len(b)) > maxImageBytesPerMessage {
				skipped++
				continue
			}
			images = append(images, [2]string{mt, base64.StdEncoding.EncodeToString(b)})
			total += int64(len(b))
		}
	}
	full := text + attachmentNote(atts)
	if skipped > 0 {
		full += fmt.Sprintf("\n（另有 %d 張圖片超過單則訊息上限未直接附上，可用 Read 工具讀取上列路徑）", skipped)
	}
	return full, images
}

// ---- 網頁的指令 ----

func init() {
	registerCommand("attach", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			go h.pickAndAttach(v, c.Meta.ID)
		}
	})
	registerCommand("addPathAttachment", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			if p := str(msg, "path"); p != "" {
				h.addAttachments(v, c, []string{p})
			}
		}
	})
	// addFiles：WebView2 以 postMessageWithAdditionalObjects 附 File 物件；這裡的 bridge.js 改成讀出內容、以 files:[{name, dataUrl}] 送來
	registerCommand("addFiles", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		files, _ := msg["files"].([]any)
		var paths []string
		for _, f := range files {
			fm, _ := f.(map[string]any)
			if p := str(fm, "path"); p != "" {
				paths = append(paths, p)
				continue
			}
			name, data := str(fm, "name"), str(fm, "dataUrl")
			if data == "" {
				continue
			}
			if !h.reserveAttachment(v, c) {
				break
			}
			h.importDataURL(v, c, data, name, "")
		}
		if len(paths) > 0 {
			h.addAttachments(v, c, paths)
		}
	})
	registerCommand("pasteImage", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		data := str(msg, "dataUrl")
		if !strings.HasPrefix(strings.ToLower(data), "data:image/") || !strings.Contains(data, ",") {
			return
		}
		header := strings.ToLower(data[:strings.Index(data, ",")])
		ext := ".png"
		switch {
		case strings.Contains(header, "image/jpeg"):
			ext = ".jpg"
		case strings.Contains(header, "image/gif"):
			ext = ".gif"
		case strings.Contains(header, "image/webp"):
			ext = ".webp"
		}
		name := str(msg, "name")
		if strings.TrimSpace(name) == "" || name == "image.png" {
			name = "貼上的圖片_" + time.Now().Format("20060102_150405") + ext
		}
		if !h.reserveAttachment(v, c) {
			return
		}
		h.importDataURL(v, c, data, name, "Image")
	})
	registerCommand("removeAttachment", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		id := str(msg, "id")
		for i, a := range c.x.atts {
			if a.ID == id {
				c.x.atts = append(c.x.atts[:i:i], c.x.atts[i+1:]...)
				go deleteAttachmentFiles(a)
				c.dirtyComp = true
				return
			}
		}
	})
}

// reserveAttachment：還能不能再附一個（每則訊息最多 20 個）；可以就先算進匯入中
func (h *Hub) reserveAttachment(v *View, c *Conv) bool {
	if len(c.x.atts)+c.x.importing >= maxAttachmentsPerMessage {
		h.toast(v, fmt.Sprintf("每則訊息最多附 %d 個檔案", maxAttachmentsPerMessage))
		return false
	}
	c.x.importing++
	c.dirtyComp = true
	return true
}

func (h *Hub) importDataURL(v *View, c *Conv, data, name, kind string) {
	comma := strings.Index(data, ",")
	if comma < 0 {
		c.x.importing--
		return
	}
	c.x.busyText = "正在處理「" + name + "」…"
	convID := c.Meta.ID
	dir, modelDir := h.attachmentDir(convID), h.modelImageDir(convID)
	go func() {
		raw, err := base64.StdEncoding.DecodeString(data[comma+1:])
		var a Attachment
		if err == nil {
			a, err = importBytes(raw, name, kind, dir, modelDir)
		} else {
			err = fmt.Errorf("內容格式無法讀取")
		}
		h.finishImport(v, convID, a, name, err)
	}()
}

// addAttachments：本機路徑的檔案（選檔對話框、addPathAttachment）
func (h *Hub) addAttachments(v *View, c *Conv, paths []string) {
	var files []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) || strings.HasPrefix(p, "//") {
			h.toast(v, "只能附加這台電腦上的檔案（完整路徑）："+p)
			continue
		}
		if fi, err := os.Stat(p); err != nil {
			h.toast(v, "找不到檔案："+p)
			continue
		} else if fi.IsDir() {
			h.toast(v, "資料夾不能直接附加，請把資料夾設為工作資料夾，或選資料夾裡的檔案")
			continue
		}
		files = append(files, p)
	}
	convID := c.Meta.ID
	dir, modelDir := h.attachmentDir(convID), h.modelImageDir(convID)
	for _, f := range files {
		if !h.reserveAttachment(v, c) {
			break
		}
		name := filepath.Base(f)
		c.x.busyText = "正在處理「" + name + "」…"
		go func(f string) {
			a, err := importFile(f, dir, modelDir)
			h.finishImport(v, convID, a, name, err)
		}(f)
	}
}

func (h *Hub) finishImport(v *View, convID string, a Attachment, name string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	c := h.convs[convID]
	if c == nil {
		// 匯入期間對話被刪或草稿被丟棄：不留下孤兒檔
		if err == nil {
			deleteAttachmentFiles(a)
		}
		return
	}
	c.x.importing--
	if c.x.importing <= 0 {
		c.x.importing = 0
		c.x.busyText = ""
	}
	c.dirtyComp = true
	if err != nil {
		h.toast(v, "附加「"+name+"」失敗："+err.Error())
		return
	}
	c.x.atts = append(c.x.atts, a)
}

// pickAndAttach 開系統的選檔對話框（macOS：osascript；Linux：zenity），可以多選；在 goroutine 上跑，不持有鎖
func (h *Hub) pickAndAttach(v *View, convID string) {
	paths := pickFiles()
	if len(paths) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.convs[convID]; c != nil {
		h.addAttachments(v, c, paths)
	}
	h.kick()
}

// pickFilesCommand 可在測試換掉
var pickFilesCommand = func() ([]byte, error) {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("osascript",
			"-e", `set fs to choose file with prompt "選擇要附加的檔案" with multiple selections allowed`,
			"-e", `set out to ""`,
			"-e", `repeat with f in fs`,
			"-e", `set out to out & POSIX path of f & linefeed`,
			"-e", `end repeat`,
			"-e", `return out`).Output()
	default:
		return exec.Command("zenity", "--file-selection", "--multiple", "--separator=\n", "--title=選擇要附加的檔案").Output()
	}
}

func pickFiles() []string {
	out, err := pickFilesCommand()
	if err != nil {
		return nil // 取消
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if p := strings.TrimSpace(line); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}
