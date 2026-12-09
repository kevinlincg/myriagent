package agent

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pngBytes(t *testing.T, w, h int, fill color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// jpegWithOrientation：左半紅、右半藍的 JPEG，插入 EXIF 方向標記
func jpegWithOrientation(t *testing.T, w, h, orientation int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x < w/2 {
				img.Set(x, y, color.RGBA{255, 0, 0, 255})
			} else {
				img.Set(x, y, color.RGBA{0, 0, 255, 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if orientation == 0 {
		return raw
	}
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08")
	tiff = binary.BigEndian.AppendUint16(tiff, 1) // 一個欄位
	tiff = binary.BigEndian.AppendUint16(tiff, 0x0112)
	tiff = binary.BigEndian.AppendUint16(tiff, 3) // SHORT
	tiff = binary.BigEndian.AppendUint32(tiff, 1)
	tiff = binary.BigEndian.AppendUint16(tiff, uint16(orientation))
	tiff = append(tiff, 0, 0)
	tiff = append(tiff, 0, 0, 0, 0) // 下一個 IFD
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := []byte{0xFF, 0xE1}
	seg = binary.BigEndian.AppendUint16(seg, uint16(len(payload)+2))
	seg = append(seg, payload...)
	return append(append(append([]byte{}, raw[:2]...), seg...), raw[2:]...)
}

func decodeFile(t *testing.T, p string) image.Image {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func mostly(c color.Color, r, g, b uint8) bool {
	cr, cg, cb, _ := c.RGBA()
	d := func(x uint32, y uint8) bool {
		v := int(x >> 8)
		return v-int(y) < 40 && int(y)-v < 40
	}
	return d(cr, r) && d(cg, g) && d(cb, b)
}

func TestAttImportSmallPNGGoesToModelAsIs(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "截圖.png")
	os.WriteFile(src, pngBytes(t, 40, 30, color.NRGBA{10, 20, 30, 255}), 0o644)
	attDir, modelDir := filepath.Join(dir, "att"), filepath.Join(dir, "att", ".model")
	a, err := attImportFile(src, attDir, modelDir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != attKindImage || a.FileName != "截圖.png" || a.StoredPath != filepath.Join(attDir, "截圖.png") {
		t.Fatalf("附件：%+v", a)
	}
	if len(a.ModelImagePaths) != 1 || a.ModelImagePaths[0] != a.StoredPath {
		t.Fatalf("小圖直接給模型：%v", a.ModelImagePaths)
	}
	// 再匯入同一個檔：同名加序號、不覆寫
	b, err := attImportFile(src, attDir, modelDir)
	if err != nil || filepath.Base(b.StoredPath) != "截圖 (2).png" {
		t.Fatalf("同名：%v %v", b, err)
	}
	if _, err := os.Stat(a.StoredPath); err != nil {
		t.Fatal("原本的附件不能被覆寫")
	}
}

func TestAttImportWideImageMakesJPEGThumb(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "wide.png")
	// 半透明紅：透明背景存 JPEG 要鋪白而不是變黑
	os.WriteFile(src, pngBytes(t, 3200, 100, color.NRGBA{0, 0, 0, 0}), 0o644)
	attDir, modelDir := filepath.Join(dir, "att"), filepath.Join(dir, "att", ".model")
	a, err := attImportFile(src, attDir, modelDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.ModelImagePaths) != 1 || a.ModelImagePaths[0] != filepath.Join(modelDir, a.ID+".jpg") {
		t.Fatalf("要另存縮圖：%v", a.ModelImagePaths)
	}
	img := decodeFile(t, a.ModelImagePaths[0])
	if b := img.Bounds(); b.Dx() != 1568 || b.Dy() != 49 { // 100×1568/3200=49
		t.Fatalf("縮圖大小：%v", b)
	}
	if !mostly(img.At(10, 10), 255, 255, 255) {
		t.Fatalf("透明背景要鋪白：%v", img.At(10, 10))
	}
	if fi, _ := os.Stat(a.StoredPath); fi.Size() != a.SizeBytes {
		t.Fatal("原檔要原樣保留")
	}
}

func TestAttImportAppliesExifOrientation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	// 40×20，左紅右藍，方向 6（順時針轉 90 度）→ 20×40，上紅下藍
	os.WriteFile(src, jpegWithOrientation(t, 40, 20, 6), 0o644)
	attDir, modelDir := filepath.Join(dir, "att"), filepath.Join(dir, "att", ".model")
	a, err := attImportFile(src, attDir, modelDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.ModelImagePaths) != 1 || a.ModelImagePaths[0] == a.StoredPath {
		t.Fatalf("有方向標記的圖要另存轉正的複本：%v", a.ModelImagePaths)
	}
	img := decodeFile(t, a.ModelImagePaths[0])
	if b := img.Bounds(); b.Dx() != 20 || b.Dy() != 40 {
		t.Fatalf("轉正後的大小：%v", b)
	}
	if !mostly(img.At(10, 5), 255, 0, 0) || !mostly(img.At(10, 35), 0, 0, 255) {
		t.Fatalf("轉正後上紅下藍：%v %v", img.At(10, 5), img.At(10, 35))
	}
	// 沒有方向標記的同一張圖：直接給原檔
	src2 := filepath.Join(dir, "plain.jpg")
	os.WriteFile(src2, jpegWithOrientation(t, 40, 20, 0), 0o644)
	b, err := attImportFile(src2, attDir, modelDir)
	if err != nil || len(b.ModelImagePaths) != 1 || b.ModelImagePaths[0] != b.StoredPath {
		t.Fatalf("無方向標記：%v %v", b, err)
	}
}

func TestAttExifOrientationParsing(t *testing.T) {
	for o := 1; o <= 8; o++ {
		if got := attExifOrientation(jpegWithOrientation(t, 8, 8, o)); got != o {
			t.Errorf("方向 %d 讀成 %d", o, got)
		}
	}
	if attExifOrientation(jpegWithOrientation(t, 8, 8, 0)) != 1 || attExifOrientation([]byte("junk")) != 1 || attExifOrientation(nil) != 1 {
		t.Error("沒有標記或不是 JPEG 都是 1")
	}
	// 壞掉的 EXIF 區段長度不能 panic
	bad := []byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x'}
	if attExifOrientation(bad) != 1 {
		t.Error("壞的區段長度")
	}
}

func TestAttApplyOrientationAllDirections(t *testing.T) {
	// 2×3 的圖，每格不同顏色，驗八種方向的角落
	src := image.NewNRGBA(image.Rect(0, 0, 2, 3))
	for y := 0; y < 3; y++ {
		for x := 0; x < 2; x++ {
			src.Set(x, y, color.NRGBA{uint8(x*100 + 10), uint8(y*100 + 10), 0, 255})
		}
	}
	// 目的左上角應該是來源的哪一格 (x,y)
	topLeft := map[int][2]int{1: {0, 0}, 2: {1, 0}, 3: {1, 2}, 4: {0, 2}, 5: {0, 0}, 6: {0, 2}, 7: {1, 2}, 8: {1, 0}}
	for o, want := range topLeft {
		got := attApplyOrientation(src, o)
		r, g, _, _ := got.At(0, 0).RGBA()
		if int(r>>8) != want[0]*100+10 || int(g>>8) != want[1]*100+10 {
			t.Errorf("方向 %d 的左上角是來源 (%d,%d)，實際 (%d,%d)", o, want[0], want[1], (int(r>>8)-10)/100, (int(g>>8)-10)/100)
		}
		b := got.Bounds()
		wantW, wantH := 2, 3
		if o >= 5 {
			wantW, wantH = 3, 2
		}
		if b.Dx() != wantW || b.Dy() != wantH {
			t.Errorf("方向 %d 的大小 %v", o, b)
		}
	}
}

func TestAttImportBrokenAndUnreadableImages(t *testing.T) {
	dir := t.TempDir()
	attDir, modelDir := filepath.Join(dir, "att"), filepath.Join(dir, "att", ".model")
	// 截斷的 PNG：只給路徑（沒有給模型的圖）
	full := pngBytes(t, 50, 50, color.NRGBA{1, 2, 3, 255})
	cut := filepath.Join(dir, "cut.png")
	os.WriteFile(cut, full[:len(full)/2], 0o644)
	a, err := attImportFile(cut, attDir, modelDir)
	if err != nil || len(a.ModelImagePaths) != 0 {
		t.Fatalf("截斷的 PNG：%v %v", a, err)
	}
	// 副檔名 .jpg 的完整 WebP（標準庫讀不了）：另存成 .webp 給模型
	webp := append([]byte{'R', 'I', 'F', 'F', 8, 0, 0, 0, 'W', 'E', 'B', 'P'}, []byte("VP8 ....")...)
	wp := filepath.Join(dir, "site.jpg")
	os.WriteFile(wp, webp, 0o644)
	b, err := attImportFile(wp, attDir, modelDir)
	if err != nil || len(b.ModelImagePaths) != 1 || b.ModelImagePaths[0] != filepath.Join(modelDir, b.ID+".webp") {
		t.Fatalf("WebP 存成 .jpg：%v %v", b, err)
	}
	// 副檔名就是 .webp：原檔直接給
	wp2 := filepath.Join(dir, "ok.webp")
	os.WriteFile(wp2, webp, 0o644)
	c, err := attImportFile(wp2, attDir, modelDir)
	if err != nil || len(c.ModelImagePaths) != 1 || c.ModelImagePaths[0] != c.StoredPath {
		t.Fatalf("WebP：%v %v", c, err)
	}
}

func TestAttImportErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := attImportFile(filepath.Join(dir, "沒有"), filepath.Join(dir, "a"), filepath.Join(dir, "m")); err == nil || !strings.Contains(err.Error(), "找不到檔案") {
		t.Fatalf("找不到檔案：%v", err)
	}
	if _, err := attImportFile(dir, filepath.Join(dir, "a"), filepath.Join(dir, "m")); err == nil {
		t.Fatal("資料夾不能匯入")
	}
}

func TestAttImportBytesPastedImage(t *testing.T) {
	dir := t.TempDir()
	attDir, modelDir := filepath.Join(dir, "att"), filepath.Join(dir, "att", ".model")
	a, err := attImportBytes(pngBytes(t, 20, 20, color.NRGBA{9, 9, 9, 255}), "x.bin", attDir, modelDir, true)
	if err != nil || a.Kind != attKindImage {
		t.Fatalf("貼上的圖片種類固定是圖片：%v %v", a, err)
	}
	v, err := attImportBytes([]byte("RIFF"), "錄音.weba", attDir, modelDir, false)
	if err != nil || v.Kind != attKindDocument || v.FileName != "錄音.weba" {
		t.Fatalf("語音錄音：%v %v", v, err)
	}
}

// 影片：以假的 ffprobe／ffmpeg 腳本驗證抽畫面的流程與參數
func TestAttImportVideoFrames(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	argsLog := filepath.Join(dir, "ffmpeg-args.txt")
	os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\necho '{\"format\":{\"duration\":\"12.0\"}}'\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\necho \"$@\" >> '"+argsLog+"'\nfor a; do last=$a; done\necho jpg > \"$last\"\n"), 0o755)
	old := attTool
	attTool = func(name string) string { return filepath.Join(bin, name) }
	t.Cleanup(func() { attTool = old })

	src := filepath.Join(dir, "clip.mp4")
	os.WriteFile(src, []byte("not really a video"), 0o644)
	attDir, modelDir := filepath.Join(dir, "att"), filepath.Join(dir, "att", ".model")
	a, err := attImportFile(src, attDir, modelDir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != attKindVideo || a.DurationSeconds != 12 || len(a.ModelImagePaths) != 6 || len(a.FrameSeconds) != 6 {
		t.Fatalf("影片：%+v", a)
	}
	if a.FrameSeconds[0] != 1 || a.FrameSeconds[5] != 11 {
		t.Fatalf("畫面時間點：%v", a.FrameSeconds)
	}
	if a.ModelImagePaths[2] != filepath.Join(modelDir, a.ID+"_3.jpg") {
		t.Fatalf("畫面檔名：%v", a.ModelImagePaths)
	}
	logged, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(logged), "-ss 1 -i "+a.StoredPath) || !strings.Contains(string(logged), "min(1280,iw)") || !strings.Contains(string(logged), "-update 1") {
		t.Fatalf("ffmpeg 參數：%s", logged)
	}
}

func TestAttImportVideoWithoutFfmpeg(t *testing.T) {
	dir := t.TempDir()
	old := attTool
	attTool = func(string) string { return "" }
	t.Cleanup(func() { attTool = old })
	src := filepath.Join(dir, "clip.mov")
	os.WriteFile(src, []byte("x"), 0o644)
	a, err := attImportFile(src, filepath.Join(dir, "att"), filepath.Join(dir, "m"))
	if err != nil || a.Kind != attKindVideo || len(a.ModelImagePaths) != 0 {
		t.Fatalf("沒有 ffmpeg 也要能附加：%v %v", a, err)
	}
	if note := attBuildNote([]*attachment{a}, true); !strings.Contains(note, "無法擷取畫面，請自行處理原檔") {
		t.Fatal(note)
	}
}
