package agent

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePNG(t *testing.T, p string, w, h int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func getMedia(h *Hub, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.serveMedia(rec, httptest.NewRequest("GET", "/media?path="+url.QueryEscape(path), nil))
	return rec
}

func getThumb(h *Hub, path, size string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.serveThumb(rec, httptest.NewRequest("GET", "/thumb?path="+url.QueryEscape(path)+"&size="+size, nil))
	return rec
}

func TestServeMediaOnlyRegisteredFiles(t *testing.T) {
	h := &Hub{}
	dir := t.TempDir()
	pic := filepath.Join(dir, "a.png")
	writePNG(t, pic, 8, 8)
	secret := filepath.Join(dir, "secret.txt")
	os.WriteFile(secret, []byte("機密"), 0o644)

	if getMedia(h, pic).Code != 404 {
		t.Fatal("沒登記過的檔案不能讀")
	}
	_ = mediaURL(pic)
	rec := getMedia(h, pic)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("登記過的圖片要提供：%d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	// 登記了也不是白名單格式：不給（任意檔案都不能經 /media 讀走）
	_ = mediaURL(secret)
	if getMedia(h, secret).Code != 404 {
		t.Fatal("非媒體格式不能經 /media 提供")
	}
	// 路徑正規化：.. 寫法視為同一個檔案，沒登記的另一個檔案仍然不行
	other := filepath.Join(dir, "b.png")
	writePNG(t, other, 4, 4)
	if getMedia(h, filepath.Join(dir, "x", "..", "b.png")).Code != 404 {
		t.Fatal("沒登記的檔案不能靠 .. 繞過")
	}
	if getMedia(h, "relative.png").Code != 404 || getMedia(h, "").Code != 404 {
		t.Fatal("相對路徑與空路徑不提供")
	}
	// Range
	req := httptest.NewRequest("GET", "/media?path="+url.QueryEscape(pic), nil)
	req.Header.Set("Range", "bytes=0-9")
	rr := httptest.NewRecorder()
	h.serveMedia(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.Len() != 10 {
		t.Fatalf("Range 要回 206：%d %d", rr.Code, rr.Body.Len())
	}
	// 撤銷（附件移除）後不再提供
	revokeSavePath(pic)
	if getMedia(h, pic).Code != 404 {
		t.Fatal("撤銷後不提供")
	}
}

func TestServeMediaDirectoryAndMissing(t *testing.T) {
	h := &Hub{}
	dir := t.TempDir()
	d := filepath.Join(dir, "d.png")
	os.Mkdir(d, 0o755)
	_ = mediaURL(d)
	if getMedia(h, d).Code != 404 {
		t.Fatal("資料夾不提供")
	}
	gone := filepath.Join(dir, "gone.png")
	_ = mediaURL(gone)
	if getMedia(h, gone).Code != 404 {
		t.Fatal("不存在 404")
	}
}

func TestMarkdownLinksRegisterForSaveAndMedia(t *testing.T) {
	dir := t.TempDir()
	doc := filepath.Join(dir, "報表.xlsx")
	pic := filepath.Join(dir, "圖.png")
	inCode := filepath.Join(dir, "sub", "c.txt")
	for _, p := range []string{doc, pic, inCode} {
		if isSavePathAllowed(p) {
			t.Fatal("前提")
		}
	}
	html := mdHTML("[報表]("+doc+") 與 [圖]("+pic+") 與 `"+inCode+"`", dir)
	if !isSavePathAllowed(doc) || !isSavePathAllowed(pic) || !isSavePathAllowed(inCode) {
		t.Fatalf("回覆裡的本機檔案連結要能另存：%s", html)
	}
	if isMediaAllowed(doc) || isMediaAllowed(inCode) {
		t.Fatal("非圖片影片的連結不放行 /media")
	}
	if !isMediaAllowed(pic) {
		t.Fatal("連到圖片的連結另外放行 /media（燈箱要用）")
	}
	if !strings.Contains(html, "/open?path=") {
		t.Fatalf("連結要換成 /open：%s", html)
	}
	// 相對路徑以工作資料夾解析
	_ = mdHTML("[x](notes/n.md)", dir)
	if !isSavePathAllowed(filepath.Join(dir, "notes", "n.md")) {
		t.Fatal("相對路徑以工作資料夾解析後登記")
	}
	// 回覆中的圖片
	img2 := filepath.Join(dir, "p2.png")
	_ = mdHTML("![x]("+img2+")", dir)
	if !isMediaAllowed(img2) {
		t.Fatal("回覆中的本機圖片登記 /media")
	}
	if isSavePathAllowed("/nonexistent-zzz/other.txt") {
		t.Fatal("沒出現過的不放行")
	}
}

func TestReplyLocalLinkRegisteredEndToEnd(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	p := filepath.Join(t.TempDir(), "out.txt")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "結果在 [out](" + p + ")"})
	tv.wait("回覆連結", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["kind"] == "Assistant" && it["status"] == "Done" && strings.Contains(it["html"].(string), "/open?path=")
	})
	if !isSavePathAllowed(p) {
		t.Fatal("回覆渲染要登記連結（saveFile 才收）")
	}
}

func TestThumbEndpoint(t *testing.T) {
	h := &Hub{}
	dir := t.TempDir()
	pic := filepath.Join(dir, "big.png")
	writePNG(t, pic, 400, 200)
	if getThumb(h, pic, "100").Code != 404 {
		t.Fatal("沒登記過不能要縮圖")
	}
	u := thumbURL(pic, 100, "v1")
	if !strings.HasPrefix(u, "/thumb?path=") || !strings.Contains(u, "&size=100") || !strings.HasSuffix(u, "&v=v1") {
		t.Fatalf("縮圖網址格式：%s", u)
	}
	rec := getThumb(h, pic, "100")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("Cache-Control") != "max-age=300" {
		t.Fatalf("縮圖回應：%d %v", rec.Code, rec.Header())
	}
	img, err := png.Decode(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 100 || b.Dy() != 50 {
		t.Fatalf("長邊縮到 100、保持比例：%v", b)
	}
	// 不放大
	small := filepath.Join(dir, "small.png")
	writePNG(t, small, 40, 20)
	_ = thumbURL(small, 160, "")
	img, _ = png.Decode(getThumb(h, small, "160").Body)
	if b := img.Bounds(); b.Dx() != 40 || b.Dy() != 20 {
		t.Fatalf("小圖不放大：%v", b)
	}
	// 邊長夾在 32–1024；沒給或不是數字＝160
	img, _ = png.Decode(getThumb(h, pic, "1").Body)
	if b := img.Bounds(); b.Dx() != 32 {
		t.Fatalf("最小 32：%v", b)
	}
	img, _ = png.Decode(getThumb(h, pic, "abc").Body)
	if b := img.Bounds(); b.Dx() != 160 {
		t.Fatalf("預設 160：%v", b)
	}
	// 只登記 /media 的檔案也能要縮圖（C# 的 IsThumbAllowed）
	viaMedia := filepath.Join(dir, "m.png")
	writePNG(t, viaMedia, 64, 64)
	_ = mediaURL(viaMedia)
	if getThumb(h, viaMedia, "32").Code != 200 {
		t.Fatal("/media 登記過的檔案也能要縮圖")
	}
	// 不是圖片、解不開
	txt := filepath.Join(dir, "x.png")
	os.WriteFile(txt, []byte("not an image"), 0o644)
	_ = thumbURL(txt, 32, "")
	if getThumb(h, txt, "32").Code != 404 {
		t.Fatal("解不開回 404")
	}
}

func TestThumbCacheKeyChangesWithFile(t *testing.T) {
	dir := t.TempDir()
	pic := filepath.Join(dir, "c.png")
	writePNG(t, pic, 200, 200)
	a := thumbs.get(pic, 64)
	if a == nil || thumbs.get(pic, 64) == nil {
		t.Fatal("取得縮圖")
	}
	writePNG(t, pic, 300, 100) // 檔案變了（大小不同）：不能回舊縮圖
	b := thumbs.get(pic, 64)
	img, _ := png.Decode(bytes.NewReader(b))
	if bb := img.Bounds(); bb.Dx() != 64 || bb.Dy() != 21 {
		t.Fatalf("檔案改了要重產縮圖：%v", bb)
	}
}

func TestAttWireUsesThumbEndpoint(t *testing.T) {
	dir := t.TempDir()
	pic := filepath.Join(dir, "貼圖.png")
	writePNG(t, pic, 10, 10)
	w := attWire(&attachment{ID: "1", FileName: "貼圖.png", Kind: attKindImage, StoredPath: pic})
	if w.ThumbURL == nil || !strings.HasPrefix(*w.ThumbURL, "/thumb?path=") || !strings.Contains(*w.ThumbURL, "size=320") {
		t.Fatalf("圖片附件的縮圖用 /thumb：%v", w.ThumbURL)
	}
	if w.URL == nil || !isMediaAllowed(pic) || !isThumbAllowed(pic) {
		t.Fatal("附件的 /media 與 /thumb 都要登記")
	}
}
