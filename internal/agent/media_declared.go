package agent

import (
	"html"
	"net/url"
	"path/filepath"
	"regexp"
)

var declaredOutputURL = regexp.MustCompile(`(?:^|[="'\s(])(/(?:media|thumb|open)\?[^\s"'<>]+)`)

// 只允許對話已明確顯示的單一檔案，不因此開放同目錄的其他檔案。
func declaredOutputFile(items []*Item, path string, blocked []string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || forbiddenMediaName(path) || forbiddenMediaName(real) || mediaInScope(blocked, real) {
		return false
	}
	for _, root := range blocked {
		if resolved, e := filepath.EvalSymlinks(root); e == nil && mediaInScope([]string{resolved}, real) {
			return false
		}
	}
	for _, it := range items {
		for _, text := range []string{it.HTML, it.DetailHTML} {
			for _, match := range declaredOutputURL.FindAllStringSubmatch(text, -1) {
				u, err := url.Parse(html.UnescapeString(match[1]))
				if err == nil && filepath.Clean(u.Query().Get("path")) == filepath.Clean(path) {
					return true
				}
			}
		}
	}
	return false
}
