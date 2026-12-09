package render

import (
	"net/url"
	"strings"
	"testing"
)

func testOpts(links, images *[]string, base string) Options {
	return Options{
		BaseDir: base,
		LinkURL: func(p string) string { *links = append(*links, p); return "/open?path=" + url.QueryEscape(p) },
		ImageURL: func(p string) string {
			*images = append(*images, p)
			return "/media?path=" + url.QueryEscape(p)
		},
	}
}

func TestMarkdownWithLocalLinks(t *testing.T) {
	var links, images []string
	html := MarkdownWith("看 [報表](/tmp/out/報表.xlsx) 與 [行號](/tmp/a.go#L42)、[相對](src/x.go)、[網址](https://example.com/a)、[錨點](#top)、[檔案網址](file:///tmp/f%20g.txt)",
		testOpts(&links, &images, "/work"))
	want := []string{"/tmp/out/報表.xlsx", "/tmp/a.go", "/work/src/x.go", "/tmp/f g.txt"}
	if strings.Join(links, "|") != strings.Join(want, "|") {
		t.Fatalf("登記的連結 %v，要 %v", links, want)
	}
	if !strings.Contains(html, `href="/open?path=%2Ftmp%2Fout%2F%E5%A0%B1%E8%A1%A8.xlsx"`) {
		t.Fatalf("本機連結要換成 /open：%s", html)
	}
	if !strings.Contains(html, `href="https://example.com/a"`) || !strings.Contains(html, `href="#top"`) {
		t.Fatalf("網址與錨點不動：%s", html)
	}
}

func TestMarkdownWithoutBaseDirIgnoresRelative(t *testing.T) {
	var links, images []string
	_ = MarkdownWith("[x](src/x.go)", testOpts(&links, &images, ""))
	if len(links) != 0 {
		t.Fatalf("沒有基準資料夾時相對路徑不是本機檔案：%v", links)
	}
}

func TestMarkdownWithLocalImages(t *testing.T) {
	var links, images []string
	html := MarkdownWith("![圖](/tmp/a.png) ![網](https://x.com/a.png) ![相](pics/b.png)", testOpts(&links, &images, "/w"))
	if strings.Join(images, "|") != "/tmp/a.png|/w/pics/b.png" {
		t.Fatalf("圖片登記：%v", images)
	}
	if !strings.Contains(html, `src="/media?path=%2Ftmp%2Fa.png"`) {
		t.Fatalf("本機圖片換成 /media：%s", html)
	}
	if len(links) != 0 {
		t.Fatalf("圖片不算檔案連結：%v", links)
	}
}

func TestMarkdownWithCodePathLinks(t *testing.T) {
	var links, images []string
	html := MarkdownWith("改了 `/tmp/proj/main.go:42:7`，跑 `/compact`、`/tmp/a b/c.txt`、`/usr/bin/x --help`、`/etc`", testOpts(&links, &images, ""))
	if strings.Join(links, "|") != "/tmp/proj/main.go|/tmp/a b/c.txt" {
		t.Fatalf("行內程式碼的路徑：%v\n%s", links, html)
	}
	if !strings.Contains(html, "<code>/compact</code>") || strings.Contains(html, "open?path=%2Fcompact") {
		t.Fatalf("斜線指令不是檔案：%s", html)
	}
}

func TestMarkdownWithRejectsUNCAndAutolink(t *testing.T) {
	var links, images []string
	_ = MarkdownWith("[a](//server/share/x) <https://example.com> [b](~/x)", testOpts(&links, &images, "/w"))
	if len(links) != 0 {
		t.Fatalf("UNC、網址、~ 不算：%v", links)
	}
}

func TestMarkdownDefaultHook(t *testing.T) {
	old := Default
	defer func() { Default = old }()
	var links, images []string
	Default = testOpts(&links, &images, "")
	_ = Markdown("[x](/tmp/a.txt)")
	if len(links) != 1 {
		t.Fatalf("Markdown 要套 Default：%v", links)
	}
}
