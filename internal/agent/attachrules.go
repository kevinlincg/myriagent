package agent

import (
	"encoding/binary"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
)

// 附件的純函式規則（C# 的 Myriagent.Protocol/Agents/AgentAttachmentRules.cs）：檔案分類、給 Claude 的圖片格式、何時另存縮圖、
// 影片擷取畫面的時間點、附在訊息後的說明文字、存檔檔名。
// Claude 的圖片區塊只收 PNG／JPEG／GIF／WebP 且單張有大小上限，其他格式或太大的圖另存 JPEG 縮圖給模型；
// 影片兩種代理都看不了，改附均勻擷取的畫面並寫明原檔路徑。

const (
	attMaxPerMessage    = 20
	attMaxBytes         = int64(2) << 30 // 單一附件上限（複製進對話資料夾）
	attModelImageBytes  = 1_000_000      // 給模型看的圖超過這個大小就另存縮圖（圖片留在脈絡裡每輪重送）
	attModelImageEdge   = 1568           // 1568 px 是 Claude 不再自行縮圖的最大尺寸
	attVideoFrameCount  = 6
	attVideoFrameEdge   = 1280 // 影片畫面的長邊上限（依旋轉中繼資料轉正之後）
	attMaxExtensionLen  = 20   // 存檔檔名截斷時，比這個長的「副檔名」不當副檔名
	attMaxStoredNameLen = 120
)

const (
	attKindImage    = "Image"
	attKindVideo    = "Video"
	attKindDocument = "Document"
)

// attachment 是輸入區裡一個待送的附件（C# 的 AgentAttachment）：原檔複製到對話資料夾；圖片／影片另備給模型看的圖
type attachment struct {
	ID              string
	FileName        string
	StoredPath      string // 複製後在對話資料夾內的完整路徑（代理以此路徑讀檔）
	Kind            string
	SizeBytes       int64
	ModelImagePaths []string  // 直接附給模型看的圖片路徑：圖片本身或其縮圖、影片擷取的畫面；文件為空
	FrameSeconds    []float64 // 影片：每張畫面對應的秒數（與 ModelImagePaths 同順序）
	DurationSeconds float64   // 0＝不明
	Waveform        string    // 語音訊息的錄音波形（0～9 的數字）；只有桌面這台錄的才有
}

// attClassify：附件的種類（依副檔名）
func attClassify(name string) string {
	ext := lowerExt(name)
	switch {
	case imageExts[ext]:
		return attKindImage
	case videoExts[ext]:
		return attKindVideo
	}
	return attKindDocument
}

// attClaudeImageMediaType：依副檔名宣告給 Claude 的 media_type；不收的格式為空
func attClaudeImageMediaType(name string) string {
	switch lowerExt(name) {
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

var (
	attPngSignature  = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	attPngEnd        = []byte{0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82} // IEND 與它固定的 CRC
	attJpegSignature = []byte{0xFF, 0xD8, 0xFF}
	attJpegEnd       = []byte{0xFF, 0xD9}
	attGifEnd        = []byte{0x3B}
)

func hasPrefixBytes(b, p []byte) bool { return len(b) >= len(p) && string(b[:len(p)]) == string(p) }
func hasSuffixBytes(b, s []byte) bool {
	return len(b) >= len(s) && string(b[len(b)-len(s):]) == string(s)
}

// attDetectImageMediaType：依檔案內容判斷 Claude 收的圖片格式（PNG、JPEG、GIF、WebP），不認得或檔案不完整回空字串。
// 副檔名可能與內容不符（網站的 WebP 存成 .jpg、截圖工具把 JPEG 存成 .png），宣告錯的 media_type 會讓 API 拒絕整輪；
// 截斷的檔案照樣解得開，所以還要看結尾有沒有該格式的結束標記（PNG 的 IEND、JPEG 的 EOI、GIF 的 0x3B、WebP 的 RIFF 長度）。
// head 是檔案開頭（12 位元組才認得出 WebP），tail 是檔案結尾（至少 8 位元組）
func attDetectImageMediaType(head, tail []byte, length int64) string {
	switch {
	case hasPrefixBytes(head, attPngSignature):
		if hasSuffixBytes(tail, attPngEnd) {
			return "image/png"
		}
	case hasPrefixBytes(head, attJpegSignature):
		if hasSuffixBytes(tail, attJpegEnd) {
			return "image/jpeg"
		}
	case hasPrefixBytes(head, []byte("GIF87a")), hasPrefixBytes(head, []byte("GIF89a")):
		if hasSuffixBytes(tail, attGifEnd) {
			return "image/gif"
		}
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		if length >= 8+int64(binary.LittleEndian.Uint32(head[4:8])) {
			return "image/webp"
		}
	}
	return ""
}

// attNeedsModelCopy：原圖不能直接給模型、要另存縮圖：內容格式（不認得或不完整為空）與路徑的副檔名不同
// （送出時依副檔名宣告 media_type）、檔案太大或太寬
func attNeedsModelCopy(p, contentType string, size int64, width, height int) bool {
	return contentType == "" || contentType != attClaudeImageMediaType(p) ||
		size > attModelImageBytes || max(width, height) > attModelImageEdge
}

// attCanSendUndecoded：讀不了的圖能不能照原樣給模型：只有完整的 WebP（Claude 收、標準庫不支援）而且大小允許；
// PNG／JPEG／GIF 讀不了代表檔案損毀，只給路徑
func attCanSendUndecoded(contentType string, size int64) bool {
	return contentType == "image/webp" && size <= attModelImageBytes
}

// attFitWithin：長邊縮到 maxEdge 以內（不放大）；四捨五入照 .NET 的預設（偶數優先）
func attFitWithin(width, height, maxEdge int) (int, int) {
	if width <= 0 || height <= 0 {
		return max(1, width), max(1, height)
	}
	longest := max(width, height)
	if longest <= maxEdge {
		return width, height
	}
	scale := float64(maxEdge) / float64(longest)
	return max(1, int(math.RoundToEven(float64(width)*scale))), max(1, int(math.RoundToEven(float64(height)*scale)))
}

// attFrameSeconds：影片擷取畫面的秒數：均勻分成 count 段、取每段中點；長度不明或不到 1 秒只取第 0 秒
func attFrameSeconds(duration float64, count int) []float64 {
	if !(duration > 1) || count <= 1 {
		return []float64{0}
	}
	out := make([]float64, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, math.RoundToEven(duration*(float64(i)+0.5)/float64(count)*100)/100)
	}
	return out
}

// attFormatSeconds：1 小時以上 h:mm:ss，否則 m:ss
func attFormatSeconds(seconds float64) string {
	total := int(math.Max(0, seconds))
	h, m, s := total/3600, total/60%60, total%60
	if h >= 1 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// attFormatSize：「182 KB」這種大小（最多一位小數，GB 兩位）
func attFormatSize(b int64) string {
	trim := func(v float64, digits int) string {
		p := math.Pow(10, float64(digits))
		return strconv.FormatFloat(math.Round(v*p)/p, 'f', -1, 64)
	}
	switch {
	case b < 1024:
		return strconv.FormatInt(b, 10) + " B"
	case b < 1024*1024:
		return trim(float64(b)/1024, 1) + " KB"
	case b < 1024*1024*1024:
		return trim(float64(b)/1024/1024, 1) + " MB"
	}
	return trim(float64(b)/1024/1024/1024, 2) + " GB"
}

func attFrameLabels(a *attachment) string {
	parts := make([]string, 0, len(a.FrameSeconds))
	for _, s := range a.FrameSeconds {
		parts = append(parts, attFormatSeconds(s))
	}
	return strings.Join(parts, "、")
}

// attBuildNote：附在使用者訊息後面的附件說明：每個附件的種類、檔名、本機路徑、影片的長度與擷取畫面時間點。
// imagesInline=false（Antigravity：stream-json 只收文字）時圖片與影片畫面不附在訊息裡，改列出路徑請代理用工具讀取
func attBuildNote(list []*attachment, imagesInline bool) string {
	if len(list) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n---\n")
	if imagesInline {
		sb.WriteString("使用者附加了以下檔案（已存在這台電腦，可用工具直接讀取）：\n")
	} else {
		sb.WriteString("使用者附加了以下檔案（已存在這台電腦，請用工具讀取；圖片請用能看圖的工具開啟）：\n")
	}
	for i, a := range list {
		n := i + 1
		switch {
		case a.Kind == attKindImage && imagesInline:
			if len(a.ModelImagePaths) > 0 {
				fmt.Fprintf(&sb, "%d. 圖片「%s」：%s（圖片已附在這則訊息中）\n", n, a.FileName, a.StoredPath)
			} else {
				fmt.Fprintf(&sb, "%d. 圖片「%s」：%s（無法直接附上，請用工具讀取）\n", n, a.FileName, a.StoredPath)
			}
		case a.Kind == attKindImage:
			copyPath := ""
			for _, p := range a.ModelImagePaths {
				if p != a.StoredPath {
					copyPath = p
					break
				}
			}
			if copyPath != "" {
				fmt.Fprintf(&sb, "%d. 圖片「%s」：%s（縮小的複本：%s）\n", n, a.FileName, a.StoredPath, copyPath)
			} else {
				fmt.Fprintf(&sb, "%d. 圖片「%s」：%s\n", n, a.FileName, a.StoredPath)
			}
		case a.Kind == attKindVideo && imagesInline:
			length := ""
			if a.DurationSeconds > 0 {
				length = "長 " + attFormatSeconds(a.DurationSeconds) + "，"
			}
			frames := "無法擷取畫面，請自行處理原檔"
			if len(a.ModelImagePaths) > 0 {
				frames = fmt.Sprintf("已附 %d 張畫面（%s）", len(a.ModelImagePaths), attFrameLabels(a))
			}
			fmt.Fprintf(&sb, "%d. 影片「%s」：%s（%s%s）\n", n, a.FileName, a.StoredPath, length, frames)
		case a.Kind == attKindVideo:
			if a.DurationSeconds > 0 {
				fmt.Fprintf(&sb, "%d. 影片「%s」：%s（長 %s）\n", n, a.FileName, a.StoredPath, attFormatSeconds(a.DurationSeconds))
			} else {
				fmt.Fprintf(&sb, "%d. 影片「%s」：%s\n", n, a.FileName, a.StoredPath)
			}
			for j, p := range a.ModelImagePaths {
				at := fmt.Sprintf("第 %d 張畫面", j+1)
				if j < len(a.FrameSeconds) {
					at = attFormatSeconds(a.FrameSeconds[j]) + " 的畫面"
				}
				fmt.Fprintf(&sb, "   - %s：%s\n", at, p)
			}
		default:
			fmt.Fprintf(&sb, "%d. 檔案「%s」：%s\n", n, a.FileName, a.StoredPath)
		}
	}
	return strings.TrimRight(sb.String(), " \t\r\n")
}

// attInvalidNameChar：C# Path.GetInvalidFileNameChars（Windows 的集合；各平台用同一套，存下來的名稱在哪裡都一樣）
func attInvalidNameChar(r rune) bool {
	return r < 32 || strings.ContainsRune(`"<>|:*?\/`, r)
}

// attMakeStoredFileName：存進對話資料夾的檔名：去掉不合法字元、保留副檔名、同名加序號
func attMakeStoredFileName(original string, exists func(string) bool) string {
	name := original
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if attInvalidNameChar(r) {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimRightFunc(strings.TrimSpace(name), func(r rune) bool { return r == '.' })
	if r := []rune(name); len(r) > attMaxStoredNameLen {
		// 沒有副檔名、但中段有「v1.0」「2026.10.10」的長檔名，「副檔名」可能比上限還長：不當副檔名，整串截斷。
		// 截斷處的點號與空白要去掉（有些檔案系統會吃掉檔名結尾的點號與空白，路徑就對不上）
		ext := attExt(name)
		if len([]rune(ext)) > attMaxExtensionLen {
			ext = ""
		}
		keep := string(r[:attMaxStoredNameLen-len([]rune(ext))])
		name = strings.TrimRight(keep, " .") + ext
	}
	if strings.TrimSpace(attStem(name)) == "" {
		name = "附件" + name
	}
	if !exists(name) {
		return name
	}
	stem, ext := attStem(name), attExt(name)
	for i := 2; i < 10000; i++ {
		c := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if !exists(c) {
			return c
		}
	}
	return fmt.Sprintf("%s (%s)%s", stem, strings.ReplaceAll(newUUID(), "-", ""), ext)
}

// attExt：同 .NET 的 Path.GetExtension（最後一個「.」起到結尾；「.」在最後一個字元時為空）
func attExt(name string) string {
	e := path.Ext(name)
	if e == "." {
		return ""
	}
	return e
}

func attStem(name string) string { return strings.TrimSuffix(name, attExt(name)) }
