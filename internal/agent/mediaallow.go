package agent

import (
	"net/url"
	"path/filepath"
	"strconv"

	"github.com/kevinlincg/myriagent/internal/render"
)

// 本機媒體的白名單（照 C# 的 Hub/LocalMediaUrls.cs）：/media、/thumb 只提供畫面上真的出現過的本機檔案，
// 不讓網頁（或誤點的連結）用任意路徑讀走整台電腦的檔案。
//   - allowedMedia：附件、影片畫面、代理產出的媒體、回覆中引用的本機圖片與影片、檔案瀏覽器列出的媒體（產生 /media 網址時登記）
//   - allowedThumbs：產生 /thumb 網址時登記；/thumb 也收 allowedMedia 的檔案
//   - savable（clipsave.go）：回覆中的本機檔案連結；另存、複製收 savable 與 allowedMedia
//
// 三份各最多保留 20000 筆（最久沒用到的先丟）。

var (
	allowedMedia  = &savablePaths{last: map[string]int64{}}
	allowedThumbs = &savablePaths{last: map[string]int64{}}
)

func (s *savablePaths) add(p string) {
	n := normalSavePath(p)
	if n == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.last[n] = s.seq
	if len(s.last) > maxSavablePaths {
		cutoff := s.seq - int64(maxSavablePaths)*9/10
		for k, v := range s.last {
			if v <= cutoff {
				delete(s.last, k)
			}
		}
	}
}

func (s *savablePaths) has(p string) bool {
	n := normalSavePath(p)
	if n == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.last[n]
	return ok
}

func (s *savablePaths) remove(p string) {
	if n := normalSavePath(p); n != "" {
		s.mu.Lock()
		delete(s.last, n)
		s.mu.Unlock()
	}
}

// allowMediaPath：登記 /media 可以提供的檔案
func allowMediaPath(p string) { allowedMedia.add(p) }

// isMediaAllowed：/media 只提供登記過的檔案
func isMediaAllowed(p string) bool { return allowedMedia.has(p) }

// isThumbAllowed：/thumb 提供登記過縮圖與登記過媒體的檔案
func isThumbAllowed(p string) bool { return allowedThumbs.has(p) || allowedMedia.has(p) }

// thumbURL：縮圖網址（登記 /thumb 白名單）。version＝檔案版本（會被覆寫的檔案才需要，網址跟著變，瀏覽器不會沿用舊縮圖）
func thumbURL(p string, size int, version string) string {
	allowedThumbs.add(p)
	u := "/thumb?path=" + url.QueryEscape(p) + "&size=" + strconv.Itoa(size)
	if version != "" {
		u += "&v=" + url.QueryEscape(version)
	}
	return u
}

// allowMarkdownLink：回覆中的本機檔案連結登記「另存新檔」；連到可直接顯示的圖片與影片時另外放行 /media
// （網頁點這種連結是在燈箱、播放器裡以 /media 顯示）
func allowMarkdownLink(p string) {
	if normalSavePath(p) == "" {
		return
	}
	allowSavePath(p)
	if isDisplayableMedia(p) {
		allowMediaPath(p)
	}
}

// markdownLinkURL：回覆中的本機檔案連結的網址（/open?path=…），並登記白名單
func markdownLinkURL(p string) string {
	if normalSavePath(p) == "" {
		return "" // UNC、不是完整路徑的不處理
	}
	allowMarkdownLink(p)
	return "/open?path=" + url.QueryEscape(filepath.Clean(p))
}

// markdownImageURL：回覆中的本機圖片的網址（/media?path=…）；只有可直接顯示的圖片與影片才登記 /media
func markdownImageURL(p string) string {
	if normalSavePath(p) == "" {
		return ""
	}
	if isDisplayableMedia(p) {
		allowMediaPath(p)
	}
	return "/media?path=" + url.QueryEscape(filepath.Clean(p))
}

// mdHTML：把代理回覆的 Markdown 轉成 HTML，本機檔案連結與圖片登記白名單；base＝相對路徑的基準（對話的工作資料夾）
func mdHTML(src, base string) string {
	return render.MarkdownWith(src, render.Options{BaseDir: base, LinkURL: markdownLinkURL, ImageURL: markdownImageURL})
}

func init() {
	render.Default = render.Options{LinkURL: markdownLinkURL, ImageURL: markdownImageURL}
}
