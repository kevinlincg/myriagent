package agent

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // 註冊解碼器
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
)

// 給模型看的圖（C# 的 AgentAttachmentProcessor.PrepareImage）：圖片太大、格式不收、內容與副檔名不符或不完整就另存 JPEG 縮圖
// （含 EXIF 轉正、透明背景鋪白）。只用標準庫：解得開 PNG／JPEG／GIF；WebP 等標準庫讀不了的，完整的 WebP 照原樣給，其他只給路徑。

const attJpegQuality = 85

// attDetectContentType：讀檔頭與檔尾判斷內容的格式（見 attDetectImageMediaType）
func attDetectContentType(f *os.File, size int64) string {
	head := make([]byte, 12)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	tail := make([]byte, 12)
	off := size - int64(len(tail))
	if off < 0 {
		off = 0
		tail = tail[:size]
	}
	m, _ := f.ReadAt(tail, off)
	return attDetectImageMediaType(head, tail[:m], size)
}

// attPrepareImage：決定給模型的圖片路徑，寫進 a.ModelImagePaths
func attPrepareImage(a *attachment, modelDir string) {
	a.ModelImagePaths = nil
	contentType := ""
	if err := attPrepareImageTry(a, modelDir, &contentType); err != nil {
		// 讀不了（WebP、損毀檔）或縮圖失敗：完整的 WebP 照原樣給，其他只給路徑
		if attCanSendUndecoded(contentType, a.SizeBytes) {
			a.ModelImagePaths = attUseUndecodedImage(a, modelDir)
		} else {
			a.ModelImagePaths = []string{}
		}
	}
}

func attPrepareImageTry(a *attachment, modelDir string, contentType *string) error {
	f, err := os.Open(a.StoredPath)
	if err != nil {
		return err
	}
	defer f.Close()
	*contentType = attDetectContentType(f, a.SizeBytes)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return err
	}
	orientation := attExifOrientation(data)
	// 上面只讀了標頭：原圖直接給模型前先完整解碼一次，資料損毀的圖送出去 API 會拒絕整輪
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if orientation <= 1 && !attNeedsModelCopy(a.StoredPath, *contentType, a.SizeBytes, cfg.Width, cfg.Height) {
		a.ModelImagePaths = []string{a.StoredPath}
		return nil
	}
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		return err
	}
	oriented := attApplyOrientation(img, orientation)
	b := oriented.Bounds()
	w, h := attFitWithin(b.Dx(), b.Dy(), attModelImageEdge)
	out := attResizeOnWhite(oriented, w, h)
	target := filepath.Join(modelDir, a.ID+".jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: attJpegQuality}); err != nil {
		return err
	}
	if err := os.WriteFile(target, buf.Bytes(), 0o644); err != nil {
		return err
	}
	a.ModelImagePaths = []string{target}
	return nil
}

// attUseUndecodedImage：讀不了的 WebP 照原樣給模型；副檔名不是 .webp（例如網站的 WebP 存成 .jpg）就另存一份 .webp，送出時才會宣告對的 media_type
func attUseUndecodedImage(a *attachment, modelDir string) []string {
	if attClaudeImageMediaType(a.StoredPath) == "image/webp" {
		return []string{a.StoredPath}
	}
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		return []string{}
	}
	data, err := os.ReadFile(a.StoredPath)
	if err != nil {
		return []string{}
	}
	cp := filepath.Join(modelDir, a.ID+".webp")
	if err := os.WriteFile(cp, data, 0o644); err != nil {
		return []string{}
	}
	return []string{cp}
}

// attExifOrientation：JPEG 的 EXIF 方向（1～8）；不是 JPEG 或沒有標記回 1
func attExifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		marker := data[pos+1]
		if marker == 0xFF { // 填充
			pos++
			continue
		}
		if marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			pos += 2
			continue
		}
		if marker == 0xDA || marker == 0xD9 { // 影像資料開始：後面不會有 EXIF
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(data) {
			return 1
		}
		seg := data[pos+4 : pos+2+segLen]
		if marker == 0xE1 && len(seg) >= 14 && string(seg[:6]) == "Exif\x00\x00" {
			return attTiffOrientation(seg[6:])
		}
		pos += 2 + segLen
	}
	return 1
}

func attTiffOrientation(t []byte) int {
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
	ifd := int(bo.Uint32(t[4:8]))
	if ifd < 8 || ifd+2 > len(t) {
		return 1
	}
	n := int(bo.Uint16(t[ifd : ifd+2]))
	for i := 0; i < n; i++ {
		e := ifd + 2 + i*12
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:e+2]) == 0x0112 {
			if v := int(bo.Uint16(t[e+8 : e+10])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// attApplyOrientation：依 EXIF 方向轉正
func attApplyOrientation(src image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return src
	}
	b := src.Bounds()
	W, H := b.Dx(), b.Dy()
	dw, dh := W, H
	if o >= 5 {
		dw, dh = H, W
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = W-1-x, y
			case 3:
				sx, sy = W-1-x, H-1-y
			case 4:
				sx, sy = x, H-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, H-1-x
			case 7:
				sx, sy = W-1-y, H-1-x
			case 8:
				sx, sy = W-1-y, x
			}
			dst.Set(x, y, src.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst
}

// attResizeOnWhite：鋪白底（透明背景存 JPEG 會變黑）再以區域平均縮到 w×h
func attResizeOnWhite(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	flat := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(flat, flat.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(flat, flat.Bounds(), src, b.Min, draw.Over)
	sw, sh := b.Dx(), b.Dy()
	if sw == w && sh == h {
		return flat
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		y0, y1 := y*sh/h, (y+1)*sh/h
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < w; x++ {
			x0, x1 := x*sw/w, (x+1)*sw/w
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, n uint32
			for yy := y0; yy < y1 && yy < sh; yy++ {
				row := flat.Pix[yy*flat.Stride:]
				for xx := x0; xx < x1 && xx < sw; xx++ {
					r += uint32(row[xx*4])
					g += uint32(row[xx*4+1])
					bl += uint32(row[xx*4+2])
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			o := y*dst.Stride + x*4
			dst.Pix[o], dst.Pix[o+1], dst.Pix[o+2], dst.Pix[o+3] = uint8(r/n), uint8(g/n), uint8(bl/n), 255
		}
	}
	return dst
}
