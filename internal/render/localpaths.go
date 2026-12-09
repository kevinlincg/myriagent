package render

import (
	"bytes"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// 回覆裡的本機檔案連結（照 C# 的 AgentMarkdownRenderer.ToHtml）：
//   - [文字](/絕對路徑)、[文字](file:///路徑)、[文字](相對路徑)（相對路徑以 BaseDir 解析）→ 檔案連結（LinkURL 給網址並登記白名單）
//   - ![說明](本機路徑) → 本機圖片（ImageURL 給網址並登記白名單）
//   - 整段都是本機完整路徑的行內程式碼（`/a/b/報表.xlsx`）→ 包進檔案連結
//
// 網址的格式與白名單都由呼叫端決定（Options），渲染本身不碰檔案系統。
// 自動連結（<…>）、一般網址與錨點照 goldmark 的原樣處理。

// Options：本機路徑的處理方式
type Options struct {
	// BaseDir：相對路徑的基準（對話的工作資料夾）；空＝相對路徑不當本機檔案
	BaseDir string
	// LinkURL：本機檔案連結的網址（同時登記「另存新檔」白名單）；nil 或回空字串＝不處理這個連結
	LinkURL func(path string) string
	// ImageURL：本機圖片的網址（同時登記 /media 白名單）；nil 或回空字串＝不處理這張圖
	ImageURL func(path string) string
}

// Default：Markdown(src) 使用的選項（沒有基準資料夾）；由 agent 在 init 設定
var Default Options

var (
	lineAnchorRe = regexp.MustCompile(`#L[0-9]+(?:C[0-9]+)?(?:-L?[0-9]+(?:C[0-9]+)?)?$`)
	lineSuffixRe = regexp.MustCompile(`(?::[0-9]+){1,2}$`)
	cmdArgRe     = regexp.MustCompile(`\s[-/]`)
)

// isLocalAbs：這台的完整路徑（「/」開頭，「//」開頭的不算）
func isLocalAbs(p string) bool {
	return p != "" && p[0] == '/' && (len(p) == 1 || p[1] != '/') && !strings.ContainsAny(p, "\x00\r\n")
}

// tryLocalPath：連結目的地是完整路徑或 file:///網址 → 本機路徑；其他回空
func tryLocalPath(dest string) string {
	v := strings.Trim(strings.TrimSpace(dest), "<>")
	if v == "" {
		return ""
	}
	if len(v) >= 5 && strings.EqualFold(v[:5], "file:") {
		u, err := url.Parse(v)
		if err != nil || (u.Host != "" && u.Host != "localhost") {
			return ""
		}
		v = u.Path
	} else if un, err := url.PathUnescape(v); err == nil {
		v = un
	} else {
		return ""
	}
	if !isLocalAbs(v) {
		return ""
	}
	return path.Clean(v)
}

// tryRelative：相對路徑 → 以工作資料夾解析；錨點、根目錄開頭、~、含「:」（網址、磁碟代號）的不認
func tryRelative(dest, base string) string {
	if strings.TrimSpace(dest) == "" || !isLocalAbs(base) {
		return ""
	}
	v, err := url.PathUnescape(strings.Trim(strings.TrimSpace(dest), "<>"))
	if err != nil || v == "" || v[0] == '/' || v[0] == '\\' || v[0] == '#' || v[0] == '~' || strings.Contains(v, ":") || strings.ContainsAny(v, "\x00\r\n") {
		return ""
	}
	return path.Join(base, v)
}

// resolveLocal：連結目的地 → 本機檔案（先去掉 #L42、#L3-L5 這類行號錨點）
func resolveLocal(dest, base string) string {
	d := lineAnchorRe.ReplaceAllString(strings.TrimSpace(dest), "")
	if p := tryLocalPath(d); p != "" {
		return p
	}
	return tryRelative(d, base)
}

// codePathTarget：整段都是本機完整路徑的行內程式碼 → 路徑（去掉行號）；帶參數的指令、含路徑不能有的字元的不算。
// 這台的完整路徑沒有磁碟代號可辨認，所以另外要求至少兩層（/tmp/a.txt）：`/compact`、`/review` 這類斜線指令不是檔案
func codePathTarget(content string) string {
	v := strings.TrimSpace(content)
	if v == "" || strings.ContainsAny(v, "<>|\"?*") || cmdArgRe.MatchString(v) {
		return ""
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	if !isLocalAbs(v) {
		return ""
	}
	v = lineAnchorRe.ReplaceAllString(lineSuffixRe.ReplaceAllString(v, ""), "")
	if len(v) <= 1 || strings.Count(strings.TrimRight(v, "/"), "/") < 2 {
		return ""
	}
	return path.Clean(v)
}

// MarkdownWith：同 Markdown，另外處理本機檔案連結與圖片（見檔頭）
func MarkdownWith(src string, o Options) string {
	if o.LinkURL == nil && o.ImageURL == nil {
		return Markdown(src)
	}
	b := []byte(src)
	doc := md.Parser().Parse(text.NewReader(b))
	rewriteLocal(doc, b, o)
	var buf bytes.Buffer
	if err := md.Renderer().Render(&buf, b, doc); err != nil {
		return Text(src)
	}
	return buf.String()
}

func rewriteLocal(doc ast.Node, src []byte, o Options) {
	var codes []*ast.CodeSpan
	var links []ast.Node
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeSpan:
			codes = append(codes, n)
		case *ast.Link, *ast.Image:
			links = append(links, n)
		}
		return ast.WalkContinue, nil
	})
	// 行內程式碼的路徑：包進連結（已在連結裡的不動）
	if o.LinkURL != nil {
		for _, cs := range codes {
			inLink := false
			for p := cs.Parent(); p != nil; p = p.Parent() {
				if _, ok := p.(*ast.Link); ok {
					inLink = true
					break
				}
			}
			if inLink {
				continue
			}
			var sb strings.Builder
			for c := cs.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					sb.Write(t.Segment.Value(src))
				}
			}
			p := codePathTarget(sb.String())
			if p == "" {
				continue
			}
			href := o.LinkURL(p)
			if href == "" {
				continue
			}
			link := ast.NewLink()
			link.Destination = []byte(href)
			cs.Parent().ReplaceChild(cs.Parent(), cs, link)
			link.AppendChild(link, cs)
		}
	}
	for _, n := range links {
		switch l := n.(type) {
		case *ast.Link:
			if o.LinkURL == nil {
				continue
			}
			if p := resolveLocal(string(l.Destination), o.BaseDir); p != "" {
				if href := o.LinkURL(p); href != "" {
					l.Destination = []byte(href)
				}
			}
		case *ast.Image:
			if o.ImageURL == nil {
				continue
			}
			if p := resolveLocal(string(l.Destination), o.BaseDir); p != "" {
				if href := o.ImageURL(p); href != "" {
					l.Destination = []byte(href)
				}
			}
		}
	}
}
