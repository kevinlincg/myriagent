package agent

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// 圖片的解碼、EXIF 轉正、縮小與另存 JPEG（C# 的 AgentAttachmentProcessor.Win.cs／Mac.cs）。只用 Go 標準函式庫：
// PNG、JPEG、GIF 自己解；其他格式（WebP、HEIC、TIFF、BMP）在 macOS 交給系統的 sips 轉，Linux 上只給路徑（完整的 WebP 照原樣給模型）。

const (
	modelImageMaxBytes = 1_000_000 // 給模型看的圖超過這個大小就另存縮圖（圖片留在脈絡裡每輪重送）
	modelImageMaxEdge  = 1568      // Claude 不再自行縮圖的最大尺寸
	videoFrameCount    = 6
	videoFrameMaxEdge  = 1280
	jpegQuality        = 85
)

// detectImageMediaType：依檔案內容判斷 Claude 收的圖片格式；不認得或檔案不完整（沒有結束標記）回空字串
// （AgentAttachmentRules.DetectImageMediaType：副檔名可能與內容不符，宣告錯的 media_type 會讓 API 拒絕整輪）
func detectImageMediaType(head, tail []byte, length int64) string {
	switch {
	case bytes.HasPrefix(head, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		if bytes.HasSuffix(tail, []byte{'I', 'E', 'N', 'D', 0xAE, 0x42, 0x60, 0x82}) {
			return "image/png"
		}
	case bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF}):
		if bytes.HasSuffix(tail, []byte{0xFF, 0xD9}) {
			return "image/jpeg"
		}
	case bytes.HasPrefix(head, []byte("GIF87a")) || bytes.HasPrefix(head, []byte("GIF89a")):
		if bytes.HasSuffix(tail, []byte{0x3B}) {
			return "image/gif"
		}
	case len(head) >= 12 && bytes.HasPrefix(head, []byte("RIFF")) && string(head[8:12]) == "WEBP":
		if length >= 8+int64(binary.LittleEndian.Uint32(head[4:8])) {
			return "image/webp"
		}
	}
	return ""
}

func detectFileImageType(p string) (string, int64) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0
	}
	head := make([]byte, 12)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	tail := make([]byte, 12)
	off := fi.Size() - 12
	if off < 0 {
		off = 0
	}
	m, _ := f.ReadAt(tail, off)
	return detectImageMediaType(head, tail[:m], fi.Size()), fi.Size()
}

// needsModelCopy：原圖不能直接給模型、要另存縮圖（內容與副檔名不符、太大或太寬）
func needsModelCopy(p, contentType string, size int64, w, h int) bool {
	return contentType == "" || contentType != claudeImageMediaType(p) || size > modelImageMaxBytes || max(w, h) > modelImageMaxEdge
}

func fitWithin(w, h, maxEdge int) (int, int) {
	if w <= 0 || h <= 0 {
		return max(1, w), max(1, h)
	}
	longest := max(w, h)
	if longest <= maxEdge {
		return w, h
	}
	scale := float64(maxEdge) / float64(longest)
	return max(1, int(float64(w)*scale+0.5)), max(1, int(float64(h)*scale+0.5))
}

// prepareImage 回給模型看的圖的路徑（圖片本身或 .model 底下的 JPEG）；讀不了的回 nil（只給路徑）
func prepareImage(p, id string, size int64, modelDir string) []string {
	contentType, _ := detectFileImageType(p)
	img, orientation, err := decodeImageFile(p)
	if err == nil {
		b := img.Bounds()
		if orientation <= 1 && !needsModelCopy(p, contentType, size, b.Dx(), b.Dy()) {
			return []string{p}
		}
		target := filepath.Join(modelDir, id+".jpg")
		if err := saveModelJPEG(applyOrientation(img, orientation), target, modelImageMaxEdge); err == nil {
			return []string{target}
		}
		return nil
	}
	// 標準函式庫讀不了：完整的 WebP 照原樣給（Claude 收）；其他在 macOS 交給 sips 轉成 JPEG
	if contentType == "image/webp" && size <= modelImageMaxBytes {
		if claudeImageMediaType(p) == "image/webp" {
			return []string{p}
		}
		target := filepath.Join(modelDir, id+".webp")
		if copyFile(p, target) == nil {
			return []string{target}
		}
		return nil
	}
	if target := filepath.Join(modelDir, id+".jpg"); sipsToJPEG(p, target, modelImageMaxEdge) == nil {
		return []string{target}
	}
	return nil
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

// sipsToJPEG：macOS 內建的 sips 轉檔（含 HEIC、TIFF、BMP、WebP），長邊縮到 maxEdge
func sipsToJPEG(src, dst string, maxEdge int) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("沒有轉檔工具")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	cmd := exec.Command("/usr/bin/sips", "-s", "format", "jpeg", "-s", "formatOptions", strconv.Itoa(jpegQuality), "-Z", strconv.Itoa(maxEdge), src, "--out", dst)
	if err := runWithTimeout(cmd, 30*time.Second); err != nil {
		_ = os.Remove(dst)
		return err
	}
	if fi, err := os.Stat(dst); err != nil || fi.Size() == 0 {
		return fmt.Errorf("sips 沒有產生檔案")
	}
	return nil
}

func runWithTimeout(cmd *exec.Cmd, d time.Duration) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		_ = cmd.Process.Kill()
		<-done
		return fmt.Errorf("逾時")
	}
}

// decodeImageFile 解 PNG／JPEG／GIF；JPEG 另讀 EXIF 的方向
func decodeImageFile(p string) (image.Image, int, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, 0, err
	}
	img, format, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, 0, err
	}
	orientation := 1
	if format == "jpeg" {
		orientation = jpegOrientation(b)
	}
	return img, orientation, nil
}

// 確保三種解碼器都登記了（image.Decode 依登記的格式）
var _ = png.Decode
var _ = gif.Decode
var _ = jpeg.Decode

// jpegOrientation 讀 JPEG 的 EXIF 方向（0x0112）；沒有或讀不了回 1
func jpegOrientation(b []byte) int {
	i := 2
	for i+4 <= len(b) {
		if b[i] != 0xFF {
			return 1
		}
		marker := b[i+1]
		if marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) {
			i += 2
			continue
		}
		if marker == 0xDA || marker == 0xD9 {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(b[i+2 : i+4]))
		if segLen < 2 || i+2+segLen > len(b) {
			return 1
		}
		seg := b[i+4 : i+2+segLen]
		if marker == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return exifOrientation(seg[6:])
		}
		i += 2 + segLen
	}
	return 1
}

func exifOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	off := int(bo.Uint32(t[4:8]))
	if off+2 > len(t) {
		return 1
	}
	n := int(bo.Uint16(t[off : off+2]))
	for k := 0; k < n; k++ {
		e := off + 2 + k*12
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:e+2]) == 0x0112 {
			v := int(bo.Uint16(t[e+8 : e+10]))
			if v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// applyOrientation 依 EXIF 方向轉正（2～8）
func applyOrientation(src image.Image, o int) image.Image {
	if o <= 1 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	swap := o >= 5
	dw, dh := w, h
	if swap {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			dst.Set(dx, dy, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

// scaleImage 以區域平均縮小（放大時取最近點），結果鋪在白底上（透明背景存 JPEG 會變黑）
func scaleImage(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	// 先轉成 RGBA 讀取比較快
	rgba, ok := src.(*image.RGBA)
	if !ok || rgba.Bounds().Min != (image.Point{}) {
		rgba = image.NewRGBA(image.Rect(0, 0, sw, sh))
		draw.Draw(rgba, rgba.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
		draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Over)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		y0 := y * sh / h
		y1 := max(y0+1, (y+1)*sh/h)
		for x := 0; x < w; x++ {
			x0 := x * sw / w
			x1 := max(x0+1, (x+1)*sw/w)
			var r, g, bl, a, n uint64
			for yy := y0; yy < y1 && yy < sh; yy++ {
				row := rgba.Pix[yy*rgba.Stride:]
				for xx := x0; xx < x1 && xx < sw; xx++ {
					p := row[xx*4:]
					r += uint64(p[0])
					g += uint64(p[1])
					bl += uint64(p[2])
					a += uint64(p[3])
					n++
				}
			}
			if n == 0 {
				continue
			}
			i := y*dst.Stride + x*4
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(r/n), uint8(g/n), uint8(bl/n), uint8(a/n)
		}
	}
	return dst
}

// flattenWhite：不透明化（JPEG 沒有透明）
func flattenWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

func saveModelJPEG(img image.Image, target string, maxEdge int) error {
	b := img.Bounds()
	w, h := fitWithin(b.Dx(), b.Dy(), maxEdge)
	var out image.Image
	if w != b.Dx() || h != b.Dy() {
		out = flattenWhite(scaleImage(img, w, h))
	} else {
		out = flattenWhite(img)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return err
	}
	return os.WriteFile(target, buf.Bytes(), 0o644)
}

// ---- 影片：以 ffmpeg 均勻擷取畫面（找不到 ffmpeg 就只給路徑） ----

// frameSeconds：均勻分成 count 段、取每段中點；長度不明或不到 1 秒只取第 0 秒
func frameSeconds(duration float64, count int) []float64 {
	if duration <= 1 || count <= 1 {
		return []float64{0}
	}
	var out []float64
	for i := 0; i < count; i++ {
		v := duration * (float64(i) + 0.5) / float64(count)
		out = append(out, float64(int(v*100+0.5))/100)
	}
	return out
}

func prepareVideo(a *Attachment, modelDir string) {
	ffmpeg := findExecutable("ffmpeg")
	if ffmpeg == "" {
		return
	}
	if ffprobe := findExecutable("ffprobe"); ffprobe != "" {
		cmd := exec.Command(ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "default=nw=1:nk=1", a.Path)
		var out bytes.Buffer
		cmd.Stdout = &out
		if runWithTimeout(cmd, 30*time.Second) == nil {
			if d, err := strconv.ParseFloat(strings.TrimSpace(out.String()), 64); err == nil && d > 0 {
				a.Duration = &d
			}
		}
	}
	dur := 0.0
	if a.Duration != nil {
		dur = *a.Duration
	}
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		return
	}
	for i, s := range frameSeconds(dur, videoFrameCount) {
		target := filepath.Join(modelDir, fmt.Sprintf("%s_%d.jpg", a.ID, i+1))
		scale := fmt.Sprintf("scale='if(gt(iw,ih),min(%d,iw),-2)':'if(gt(iw,ih),-2,min(%d,ih))'", videoFrameMaxEdge, videoFrameMaxEdge)
		cmd := exec.Command(ffmpeg, "-v", "error", "-y", "-ss", strconv.FormatFloat(s, 'f', 2, 64), "-i", a.Path, "-frames:v", "1", "-vf", scale, "-q:v", "3", target)
		if runWithTimeout(cmd, 30*time.Second) == nil {
			if fi, err := os.Stat(target); err == nil && fi.Size() > 0 {
				a.ModelImages = append(a.ModelImages, target)
				a.Frames = append(a.Frames, s)
			}
		}
	}
}

// ---- 縮圖（/thumb） ----

// makeThumbnail 產生長邊不超過 size 的 JPEG 縮圖（PNG 有透明時保留 PNG）
func makeThumbnail(p string, size int) ([]byte, string, error) {
	img, orientation, err := decodeImageFile(p)
	if err != nil {
		if runtime.GOOS == "darwin" {
			tmp, terr := os.CreateTemp("", "myriagent-thumb-*.jpg")
			if terr != nil {
				return nil, "", terr
			}
			tmp.Close()
			defer os.Remove(tmp.Name())
			if serr := sipsToJPEG(p, tmp.Name(), size); serr != nil {
				return nil, "", err
			}
			b, rerr := os.ReadFile(tmp.Name())
			return b, "image/jpeg", rerr
		}
		return nil, "", err
	}
	img = applyOrientation(img, orientation)
	b := img.Bounds()
	w, h := fitWithin(b.Dx(), b.Dy(), size)
	var out image.Image = img
	if w != b.Dx() || h != b.Dy() {
		out = scaleImage(img, w, h)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, flattenWhite(out), &jpeg.Options{Quality: 80}); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/jpeg", nil
}
