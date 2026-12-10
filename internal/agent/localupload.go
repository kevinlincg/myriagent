package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// 一般瀏覽器與 WKWebView 的 File 沒有本機路徑：以同源 HTTP 串流暫存，
// 再走既有附件處理。每次上傳另綁目前的 WebSocket 檢視，不能拿 cookie 從其他網站寫入。
const localUploadMaxBody = attMaxBytes + 1<<20

type localUploadSessions struct {
	mu    sync.Mutex
	views map[string]*View
}

func (s *server) registerLocalUpload(v *View) (string, func()) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", func() {}
	}
	token := hex.EncodeToString(raw)
	s.localUploads.mu.Lock()
	if s.localUploads.views == nil {
		s.localUploads.views = map[string]*View{}
	}
	s.localUploads.views[token] = v
	s.localUploads.mu.Unlock()
	return token, func() { s.localUploads.mu.Lock(); delete(s.localUploads.views, token); s.localUploads.mu.Unlock() }
}
func (s *server) localUploadView(r *http.Request) *View {
	s.localUploads.mu.Lock()
	defer s.localUploads.mu.Unlock()
	return s.localUploads.views[r.Header.Get("X-Myriagent-Upload")]
}
func localUploadSameOrigin(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return err == nil && u.Scheme == scheme && u.Host == r.Host && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}
func localUploadError(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": text})
}

type localUploadCommand struct {
	Cmd            string `json:"cmd"`
	ConversationID string `json:"conversationId"`
	FileCount      int    `json:"fileCount"`
}

type localUploadFile struct{ path, name string }

func (s *server) serveLocalUpload(w http.ResponseWriter, r *http.Request) {
	s.headers(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		localUploadError(w, 405, "請使用檔案上傳")
		return
	}
	if !localUploadSameOrigin(r) {
		localUploadError(w, 403, "檔案上傳的來源不符")
		return
	}
	v := s.localUploadView(r)
	if v == nil {
		localUploadError(w, 403, "上傳連線已失效，請重新開啟對話")
		return
	}
	if r.ContentLength > localUploadMaxBody {
		localUploadError(w, 413, "上傳的檔案超過 2 GB，請改用檔案路徑")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, localUploadMaxBody)
	mr, err := r.MultipartReader()
	if err != nil {
		localUploadError(w, 400, "檔案上傳格式不對")
		return
	}
	part, err := mr.NextPart()
	if err != nil || part.FormName() != "command" || part.FileName() != "" {
		localUploadError(w, 400, "缺少上傳對話")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(part, 4097))
	part.Close()
	var cmd localUploadCommand
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &cmd) != nil || cmd.Cmd != "addFiles" || cmd.FileCount < 1 || cmd.FileCount > attMaxPerMessage {
		localUploadError(w, 400, "檔案上傳指令不合格")
		return
	}
	h := s.hub
	h.mu.Lock()
	c := h.convs[cmd.ConversationID]
	_, live := h.views[v]
	if !live || v.closed || c == nil || !v.open[cmd.ConversationID] {
		h.mu.Unlock()
		localUploadError(w, 409, "這個對話已關閉，請重新開啟再附加")
		return
	}
	st := c.attState()
	if len(st.pending)+st.importing+cmd.FileCount > attMaxPerMessage {
		h.mu.Unlock()
		localUploadError(w, 409, "每則訊息最多附 20 個檔案")
		return
	}
	// 收到檔案內容前就佔名額，避免上傳期間按送出漏掉附件，或並行上傳超過名額。
	st.importing += cmd.FileCount
	st.importingText = "正在上傳附件…"
	c.dirtyComp = true
	h.kick()
	h.mu.Unlock()
	reserved := true
	defer func() {
		if reserved {
			h.mu.Lock()
			st.importing -= cmd.FileCount
			c.dirtyComp = true
			h.kick()
			h.mu.Unlock()
		}
	}()
	tmp, err := os.MkdirTemp("", "myriagent-local-upload-")
	if err != nil {
		localUploadError(w, 500, "無法暫存上傳的檔案")
		return
	}
	owned := true
	defer func() {
		if owned {
			_ = os.RemoveAll(tmp)
		}
	}()
	files := []localUploadFile{}
	failRead := func(err error) {
		var capErr *http.MaxBytesError
		if errors.As(err, &capErr) {
			localUploadError(w, 413, "上傳的檔案超過 2 GB，請改用檔案路徑")
		} else {
			localUploadError(w, 400, "上傳中斷或檔案格式不對")
		}
	}
	for {
		part, err = mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			failRead(err)
			return
		}
		if part.FormName() != "files" || part.FileName() == "" || len(files) >= cmd.FileCount {
			part.Close()
			localUploadError(w, 400, "上傳的檔案數或欄位不對")
			return
		}
		name := attMakeStoredFileName(part.FileName(), func(string) bool { return false })
		dir := filepath.Join(tmp, strconv.Itoa(len(files)))
		if err = os.Mkdir(dir, 0700); err != nil {
			part.Close()
			localUploadError(w, 500, "無法暫存上傳的檔案")
			return
		}
		path := filepath.Join(dir, name)
		file, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			part.Close()
			localUploadError(w, 500, "無法暫存上傳的檔案")
			return
		}
		n, e := io.Copy(file, io.LimitReader(part, attMaxBytes+1))
		closeErr := file.Close()
		part.Close()
		if e != nil {
			failRead(e)
			return
		}
		if closeErr != nil {
			localUploadError(w, 500, "無法寫入上傳的檔案")
			return
		}
		if n > attMaxBytes {
			localUploadError(w, 413, "上傳的檔案超過 2 GB，請改用檔案路徑")
			return
		}
		files = append(files, localUploadFile{path: path, name: name})
	}
	if len(files) != cmd.FileCount {
		localUploadError(w, 400, "上傳的檔案沒有收齊")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, live = h.views[v]; !live || v.closed || h.convs[c.Meta.ID] != c || !v.open[c.Meta.ID] {
		localUploadError(w, 409, "這個對話已關閉，請重新開啟再附加")
		return
	}
	st.importing -= cmd.FileCount
	reserved = false
	pending := len(files)
	attDir, modelDir := h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID)
	for _, f := range files {
		f := f
		h.importAsyncDone(c, f.name, func() (*attachment, error) { return attImportFile(f.path, attDir, modelDir) }, func(_ *attachment, _ error) bool {
			pending--
			if pending == 0 {
				_ = os.RemoveAll(tmp)
			}
			return true
		})
	}
	owned = false
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(files)})
}
