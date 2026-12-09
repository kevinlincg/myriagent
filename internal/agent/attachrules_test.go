package agent

import (
	"strings"
	"testing"
)

func TestAttMakeStoredFileName(t *testing.T) {
	none := func(string) bool { return false }
	cases := []struct{ in, want string }{
		{"報告.pdf", "報告.pdf"},
		{`C:\temp\a:b?.txt`, "a_b_.txt"}, // 路徑只留檔名、不合法字元換底線
		{"sub/dir/x.png", "x.png"},
		{"名稱...", "名稱"},
		{".bashrc", "附件.bashrc"}, // 只有副檔名：補「附件」
		{"   ", "附件"},
	}
	for _, c := range cases {
		if got := attMakeStoredFileName(c.in, none); got != c.want {
			t.Errorf("%q → %q，要 %q", c.in, got, c.want)
		}
	}
	// 同名加序號
	taken := map[string]bool{"a.txt": true, "a (2).txt": true}
	if got := attMakeStoredFileName("a.txt", func(n string) bool { return taken[n] }); got != "a (3).txt" {
		t.Errorf("同名序號：%q", got)
	}
	// 長檔名截到 120 字、保留副檔名
	long := strings.Repeat("長", 150) + ".png"
	got := attMakeStoredFileName(long, none)
	if r := []rune(got); len(r) != 120 || !strings.HasSuffix(got, ".png") {
		t.Errorf("長檔名：%d 字 %q", len(r), got)
	}
	// 沒有副檔名、中段有點號的長檔名：「副檔名」超過 20 字不當副檔名，截斷處的點號與空白去掉
	noExt := strings.Repeat("a", 100) + ". " + strings.Repeat("b", 60)
	got = attMakeStoredFileName(noExt, none)
	if len([]rune(got)) > 120 || strings.HasSuffix(got, ".") || strings.HasSuffix(got, " ") {
		t.Errorf("無副檔名的長檔名：%q", got)
	}
	trunc := strings.Repeat("a", 118) + ". " + strings.Repeat("b", 30) // 第 120 字落在點號與空白之後
	got = attMakeStoredFileName(trunc, none)
	if strings.HasSuffix(got, ".") || strings.HasSuffix(got, " ") {
		t.Errorf("截斷處的點號與空白要去掉：%q", got)
	}
}

func TestAttFitWithinRoundsHalfToEven(t *testing.T) {
	if w, h := attFitWithin(1000, 500, 1568); w != 1000 || h != 500 {
		t.Errorf("不放大：%d×%d", w, h)
	}
	// 3136×1 → 縮成 1568×0.5：C# Math.Round 偶數優先 → 0 → 最小 1；寬 3136 → 1568
	if w, h := attFitWithin(3136, 1, 1568); w != 1568 || h != 1 {
		t.Errorf("極端比例：%d×%d", w, h)
	}
	// 1 1/2 的情況：3×1 縮到 2 → scale 2/3，寬 2、高 0.666→1
	if w, h := attFitWithin(5, 3, 2); w != 2 || h != 1 {
		t.Errorf("5×3→2：%d×%d", w, h)
	}
	// 2.5 → 2（偶數優先）：邊長 5、上限 2.5 不可能；用 width=5,height=1,max=... 直接驗 scale 後的 .5
	if w, h := attFitWithin(10, 5, 4); w != 4 || h != 2 { // 5*0.4=2.0
		t.Errorf("10×5→4：%d×%d", w, h)
	}
	if w, h := attFitWithin(8, 5, 5); w != 5 || h != 3 { // 5*0.625=3.125
		t.Errorf("8×5→5：%d×%d", w, h)
	}
	if w, h := attFitWithin(10, 5, 5); w != 5 || h != 2 { // 5*0.5=2.5 → 偶數優先 2（四捨五入會是 3）
		t.Errorf("10×5→5：%d×%d", w, h)
	}
	if w, h := attFitWithin(5, 10, 5); w != 2 || h != 5 { // 寬 5*0.5=2.5 → 2
		t.Errorf("5×10→5：%d×%d", w, h)
	}
	if w, h := attFitWithin(10, 3, 5); w != 5 || h != 2 { // 3*0.5=1.5 → 2
		t.Errorf("10×3→5：%d×%d", w, h)
	}
	if w, h := attFitWithin(10, 5, 3); w != 3 || h != 2 { // 5*0.3=1.5 → 2
		t.Errorf("10×5→3：%d×%d", w, h)
	}
	if w, h := attFitWithin(10, 1, 5); w != 5 || h != 1 { // 0.5 → 0 → 最小 1
		t.Errorf("10×1→5：%d×%d", w, h)
	}
}

func TestAttFrameSecondsAndFormats(t *testing.T) {
	if got := attFrameSeconds(0, 6); len(got) != 1 || got[0] != 0 {
		t.Errorf("長度不明：%v", got)
	}
	if got := attFrameSeconds(1, 6); len(got) != 1 {
		t.Errorf("不到 1 秒：%v", got)
	}
	got := attFrameSeconds(12, 6) // 每段 2 秒、取中點
	want := []float64{1, 3, 5, 7, 9, 11}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("均勻擷取：%v", got)
		}
	}
	if s := attFormatSeconds(35); s != "0:35" {
		t.Errorf("0:35 → %q", s)
	}
	if s := attFormatSeconds(3725); s != "1:02:05" {
		t.Errorf("1:02:05 → %q", s)
	}
	if s := attFormatSeconds(-3); s != "0:00" {
		t.Errorf("負數 → %q", s)
	}
	for in, want := range map[int64]string{500: "500 B", 1536: "1.5 KB", 182 * 1024: "182 KB", 5 << 20: "5 MB", 3 << 30: "3 GB"} {
		if got := attFormatSize(in); got != want {
			t.Errorf("%d → %q，要 %q", in, got, want)
		}
	}
}

func TestAttDetectImageMediaType(t *testing.T) {
	png := append([]byte{}, attPngSignature...)
	pngTail := append([]byte("xxxx"), attPngEnd...)
	if got := attDetectImageMediaType(png, pngTail, 100); got != "image/png" {
		t.Errorf("PNG：%q", got)
	}
	if got := attDetectImageMediaType(png, []byte("截斷的檔案不完整"), 100); got != "" {
		t.Errorf("截斷的 PNG 要不收：%q", got)
	}
	if got := attDetectImageMediaType([]byte{0xFF, 0xD8, 0xFF, 0xE0}, []byte{1, 2, 0xFF, 0xD9}, 10); got != "image/jpeg" {
		t.Errorf("JPEG：%q", got)
	}
	if got := attDetectImageMediaType([]byte("GIF89a"), []byte{0x3B}, 10); got != "image/gif" {
		t.Errorf("GIF：%q", got)
	}
	// WebP：RIFF 長度 + 8 要等於或小於實際長度
	webp := []byte{'R', 'I', 'F', 'F', 100, 0, 0, 0, 'W', 'E', 'B', 'P'}
	if got := attDetectImageMediaType(webp, nil, 108); got != "image/webp" {
		t.Errorf("WebP：%q", got)
	}
	if got := attDetectImageMediaType(webp, nil, 107); got != "" {
		t.Errorf("截斷的 WebP：%q", got)
	}
	if got := attDetectImageMediaType([]byte("not an image"), nil, 12); got != "" {
		t.Errorf("不是圖片：%q", got)
	}
}

func TestAttNeedsModelCopy(t *testing.T) {
	if attNeedsModelCopy("/a/x.png", "image/png", 1000, 100, 100) {
		t.Error("小圖、格式相符不用另存")
	}
	if !attNeedsModelCopy("/a/x.jpg", "image/png", 1000, 100, 100) {
		t.Error("內容是 PNG 但副檔名是 .jpg 要另存（送出時依副檔名宣告 media_type）")
	}
	if !attNeedsModelCopy("/a/x.png", "image/png", attModelImageBytes+1, 100, 100) {
		t.Error("太大要另存")
	}
	if !attNeedsModelCopy("/a/x.png", "image/png", 1000, 1569, 10) {
		t.Error("太寬要另存")
	}
	if !attNeedsModelCopy("/a/x.png", "", 1000, 10, 10) {
		t.Error("不認得或不完整要另存")
	}
}

func TestAttBuildNote(t *testing.T) {
	list := []*attachment{
		{FileName: "a.png", StoredPath: "/c/a.png", Kind: attKindImage, ModelImagePaths: []string{"/c/a.png"}},
		{FileName: "b.png", StoredPath: "/c/b.png", Kind: attKindImage},
		{FileName: "v.mp4", StoredPath: "/c/v.mp4", Kind: attKindVideo, DurationSeconds: 12, ModelImagePaths: []string{"/m/1.jpg", "/m/2.jpg"}, FrameSeconds: []float64{3, 9}},
		{FileName: "n.pdf", StoredPath: "/c/n.pdf", Kind: attKindDocument},
	}
	got := attBuildNote(list, true)
	for _, want := range []string{
		"\n\n---\n使用者附加了以下檔案（已存在這台電腦，可用工具直接讀取）：",
		"1. 圖片「a.png」：/c/a.png（圖片已附在這則訊息中）",
		"2. 圖片「b.png」：/c/b.png（無法直接附上，請用工具讀取）",
		"3. 影片「v.mp4」：/c/v.mp4（長 0:12，已附 2 張畫面（0:03、0:09））",
		"4. 檔案「n.pdf」：/c/n.pdf",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q\n%s", want, got)
		}
	}
	if strings.HasSuffix(got, "\n") {
		t.Error("結尾的換行要去掉")
	}
	list[0].ModelImagePaths = []string{"/m/a.jpg"}
	path := attBuildNote(list, false)
	for _, want := range []string{
		"請用工具讀取；圖片請用能看圖的工具開啟",
		"1. 圖片「a.png」：/c/a.png（縮小的複本：/m/a.jpg）",
		"2. 圖片「b.png」：/c/b.png\n",
		"3. 影片「v.mp4」：/c/v.mp4（長 0:12）",
		"   - 0:03 的畫面：/m/1.jpg",
		"   - 0:09 的畫面：/m/2.jpg",
	} {
		if !strings.Contains(path, want) {
			t.Errorf("路徑版缺少 %q\n%s", want, path)
		}
	}
	if attBuildNote(nil, true) != "" || attBuildNote(nil, false) != "" {
		t.Error("沒有附件不要附說明")
	}
}
