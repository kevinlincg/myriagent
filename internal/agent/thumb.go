package agent

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// /thumb?path=…&size=…（照 C# 的 Files/ThumbnailService.cs 與 AgentWebView.ServeThumbnail）：
//   - 只提供登記過的檔案（thumbURL 或 mediaURL 產生網址時登記，mediaallow.go），UNC 一律不認
//   - 邊長夾在 32–1024（沒給或不是數字＝160），縮到邊長以內（不放大），輸出 PNG（保留透明）
//   - 結果放記憶體快取（以路徑＋修改時間＋大小＋邊長為鍵，最多 400 筆，滿了丟最舊的）；回應可快取 5 分鐘
//
// C# 用 Windows 外殼縮圖（圖片與影片都有）。這裡 png、jpeg、gif 用標準函式庫解碼；macOS 上其他格式（webp、bmp、avif…）
// 退而求其次交給 sips。影片與其他格式在沒有解碼器的平台回 404（網頁的縮圖載入失敗會自己處理）。

const (
	thumbDefaultSize = 160
	thumbMinSize     = 32
	thumbMaxSize     = 1024
	thumbCacheMax    = 400
	thumbMaxPixels   = 100_000_000 // 解碼前先看尺寸，太大的圖不解（防吃光記憶體）
	thumbWorkers     = 4
)

// mediaContentType：/media 提供的格式（同 C# 的 AgentAttachmentRules.GetMediaContentType）；不認的回空字串
func mediaContentType(p string) string {
	switch lowerExt(p) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".ico":
		return "image/x-icon"
	case ".avif":
		return "image/avif"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	}
	return ""
}

type thumbService struct {
	mu    sync.Mutex
	cache map[string][]byte
	order []string
	sem   chan struct{}
}

var thumbs = &thumbService{cache: map[string][]byte{}, sem: make(chan struct{}, thumbWorkers)}

func clampThumbSize(s int) int {
	if s < thumbMinSize {
		return thumbMinSize
	}
	if s > thumbMaxSize {
		return thumbMaxSize
	}
	return s
}

// get：取得縮圖（PNG）；不是檔案、取不到回 nil
func (t *thumbService) get(p string, size int) []byte {
	size = clampThumbSize(size)
	p = filepath.Clean(p)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return nil
	}
	key := p + "|" + strconv.FormatInt(fi.ModTime().UnixNano(), 10) + "|" + strconv.FormatInt(fi.Size(), 10) + "|" + strconv.Itoa(size)
	t.mu.Lock()
	b, ok := t.cache[key]
	t.mu.Unlock()
	if ok {
		return b
	}
	t.sem <- struct{}{}
	b = renderThumb(p, size)
	<-t.sem
	if b == nil {
		return nil
	}
	t.mu.Lock()
	if _, dup := t.cache[key]; !dup {
		t.cache[key] = b
		t.order = append(t.order, key)
		for len(t.cache) > thumbCacheMax && len(t.order) > 0 {
			delete(t.cache, t.order[0])
			t.order = t.order[1:]
		}
	}
	t.mu.Unlock()
	return b
}

func renderThumb(p string, size int) []byte {
	if img := decodeImageFile(p); img != nil {
		return encodeThumb(img, size)
	}
	if runtime.GOOS == "darwin" && mediaContentType(p) != "" && lowerExt(p) != ".mp4" {
		return sipsThumb(p, size)
	}
	return nil
}

func decodeImageFile(p string) image.Image {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > thumbMaxPixels {
		return nil
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil
	}
	img, _, err := image.Decode(f)
	if err != nil {
		return nil
	}
	return img
}

func encodeThumb(src image.Image, size int) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, fitWithin(src, size)); err != nil {
		return nil
	}
	return buf.Bytes()
}

// fitWithin：縮到長邊 size 以內（不放大）；縮小用區塊平均（每個目的像素取對應來源區塊的平均，含透明度）
func fitWithin(src image.Image, size int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	long := sw
	if sh > long {
		long = sh
	}
	if long <= size {
		out := image.NewNRGBA(image.Rect(0, 0, sw, sh))
		draw.Draw(out, out.Bounds(), src, b.Min, draw.Src)
		return out
	}
	dw, dh := sw*size/long, sh*size/long
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	out := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := y*sh/dh, (y+1)*sh/dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < dw; x++ {
			x0, x1 := x*sw/dw, (x+1)*sw/dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, a, n uint64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					c := color.RGBA64Model.Convert(src.At(b.Min.X+xx, b.Min.Y+yy)).(color.RGBA64)
					r += uint64(c.R)
					g += uint64(c.G)
					bl += uint64(c.B)
					a += uint64(c.A)
					n++
				}
			}
			out.Set(x, y, color.RGBA64{R: uint16(r / n), G: uint16(g / n), B: uint16(bl / n), A: uint16(a / n)})
		}
	}
	return out
}

// sipsThumb：macOS 內建的 sips 轉成縮圖 PNG（解得開 webp、bmp、avif 等標準函式庫解不了的格式）；逾時 20 秒
func sipsThumb(p string, size int) []byte {
	dir, err := os.MkdirTemp("", "myriagent-thumb-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "t.png")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "sips", "-s", "format", "png", "-Z", strconv.Itoa(size), p, "--out", out).Run(); err != nil {
		return nil
	}
	b, err := os.ReadFile(out)
	if err != nil || len(b) == 0 {
		return nil
	}
	return b
}

// serveThumb：/thumb?path=…&size=…（背景產生，不卡其他請求）
func (h *Hub) serveThumb(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" || !isLocalPath(p) || !isThumbAllowed(p) {
		http.NotFound(w, r)
		return
	}
	size := thumbDefaultSize
	if n, err := strconv.Atoi(r.URL.Query().Get("size")); err == nil {
		size = n
	}
	b := thumbs.get(p, size)
	if b == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	_, _ = w.Write(b)
}
