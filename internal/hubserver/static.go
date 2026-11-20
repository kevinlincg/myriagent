package hubserver

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"

	myriagent "github.com/kevinlincg/myriagent"
)

// 網頁：
//   /                 登入、改密碼、工作階段、配對核准（wwwroot/auth.html；/#pair=碼 是核准頁）
//   /app/             網頁版（web/，與桌面共用同一份），伺服器在 app.js 之前插入 /transport-hub.js（傳統腳本）
//   /transport-hub.js 瀏覽器版的傳輸層：WebSocket 連 /ws/v1/browser
// 一律嚴格 CSP（script-src 'self'，沒有 inline script），所有伺服器與使用者提供的字串由網頁以 textContent 顯示。

//go:embed wwwroot
var wwwroot embed.FS

func (s *Server) securityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Strict-Transport-Security", "max-age=31536000")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; "+
		"media-src 'self' blob:; connect-src 'self' wss://"+r.Host+"; font-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.securityHeaders(w, r)
	ct := mime.TypeByExtension(path.Ext(name))
	switch path.Ext(name) {
	case ".js", ".mjs":
		ct = "text/javascript; charset=utf-8"
	case ".html":
		ct = "text/html; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	www, _ := fs.Sub(wwwroot, "wwwroot")
	switch r.URL.Path {
	case "/", "/index.html":
		s.serveFile(w, r, www, "auth.html")
	case "/auth.js", "/auth.css", "/authrules.js", "/releases.js", "/releaserules.js", "/transport-hub.js":
		s.serveFile(w, r, www, strings.TrimPrefix(r.URL.Path, "/"))
	case "/favicon.ico":
		web, _ := fs.Sub(myriagent.Web, "web")
		s.serveFile(w, r, web, "favicon.ico")
	default:
		http.NotFound(w, r)
	}
}

// handleApp：/app/ 的網頁版。網頁匿名可以下載（hub 連線才要登入），index.html 插入傳輸層的腳本
func (s *Server) handleApp(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/app" {
		target := "/app/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	web, _ := fs.Sub(myriagent.Web, "web")
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/app")
	name = strings.TrimPrefix(name, "/")
	if name == "" || name == "index.html" {
		s.serveAppIndex(w, r, web)
		return
	}
	if strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	s.serveFile(w, r, web, name)
}

func (s *Server) serveAppIndex(w http.ResponseWriter, r *http.Request, web fs.FS) {
	b, err := fs.ReadFile(web, "index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	b = bytes.Replace(b, []byte(`<script type="module" src="app.js"></script>`), []byte(`<script src="/transport-hub.js"></script>
  <script type="module" src="app.js"></script>`), 1)
	theme := "dark"
	if ss := s.sessionFrom(r); ss != nil {
		s.gw.mu.Lock()
		if t, _ := s.gw.settingsView()["theme"].(string); t == "light" {
			theme = "light"
		}
		s.gw.mu.Unlock()
	}
	b = bytes.Replace(b, []byte(`data-theme="dark"`), []byte(`data-theme="`+theme+`"`), 1)
	s.securityHeaders(w, r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}
