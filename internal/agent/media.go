package agent

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// /thumb?path=…&size=…：附件與檔案的縮圖（C# 是 Windows 外殼縮圖；這裡以純 Go 解碼縮小，macOS 另可用 sips）。
// 只給圖片（影片的縮圖用擷取的畫面）；結果記在記憶體裡（同一個檔案、大小、修改時間只做一次）。

type thumbKey struct {
	path string
	size int
	mod  int64
	len  int64
}

type thumbEntry struct {
	data []byte
	ct   string
}

var thumbCache = struct {
	sync.Mutex
	m     map[thumbKey]thumbEntry
	order []thumbKey
}{m: map[thumbKey]thumbEntry{}}

const maxThumbCache = 500

func thumbable(p string) bool {
	e := extOf(p)
	return imageExts[e] || displayableImageExts[e] || e == ".heic"
}

func (h *Hub) serveThumb(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if size <= 0 || size > 2048 {
		size = thumbSize
	}
	if p == "" || !filepath.IsAbs(p) || !thumbable(p) {
		http.NotFound(w, r)
		return
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	key := thumbKey{p, size, fi.ModTime().UnixNano(), fi.Size()}
	thumbCache.Lock()
	e, ok := thumbCache.m[key]
	thumbCache.Unlock()
	if !ok {
		data, ct, err := makeThumbnail(p, size)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		e = thumbEntry{data, ct}
		thumbCache.Lock()
		if _, dup := thumbCache.m[key]; !dup {
			thumbCache.order = append(thumbCache.order, key)
		}
		thumbCache.m[key] = e
		for len(thumbCache.order) > maxThumbCache {
			delete(thumbCache.m, thumbCache.order[0])
			thumbCache.order = thumbCache.order[1:]
		}
		thumbCache.Unlock()
	}
	w.Header().Set("Content-Type", e.ct)
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(e.data)
}
