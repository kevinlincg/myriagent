package hubserver

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 瀏覽器上傳（14.3 的 E4；C# 的 Media/UploadEndpoints.cs、UploadRegistry.cs、UploadRules.cs）與電腦下載上傳的檔（E6）：
//   - PUT /api/v1/uploads/{uploadId}：擁有者 cookie＋本站 Origin＋X-Myriagent-Csrf: 1。一次 PUT、邊收邊算 SHA-256、≤1 GB；
//     新的 201、同一個 id 同一份內容 200（讀完本文比對雜湊、不再存一份）、不同內容或同 id 正在上傳 409，都回 {uploadId, sha256, size}。
//     上傳的檔只成為附件、永不執行，不做文字 DLP。磁碟可用空間低於 40 GB 時 507。
//   - 完成後 24 小時內可以被 addUploaded／voiceMessage／conversationCreate 引用：伺服器簽信封之前以 tryVerify 確認
//     每一筆 {uploadId, size, sha256} 都是這台伺服器上完成、沒過期的上傳，不符就立即拒絕（不簽、不送）。
//   - GET /api/v1/device/blobs/{sha256}（cha_）：電腦下載上傳的檔（只給還沒過期的上傳；單一區間 Range）。
//   - 登記存在 media_uploads（重啟後載回沒過期的），檔案在 <資料夾>/media/blobs/{sha256}；過期的列與沒人引用的檔每 10 分鐘清一次。

var (
	maxUploadBytes int64 = 1 << 30  // Hub:Media:MaxUploadBytes（測試調小）
	minFreeBytes   int64 = 40 << 30 // Hub:Media:MinFreeBytes（測試調成 0）
)

const uploadLifetime = 24 * time.Hour

func init() {
	registerSchema(`CREATE TABLE IF NOT EXISTS media_uploads(upload_id TEXT PRIMARY KEY, sha256 TEXT NOT NULL, size INTEGER NOT NULL, at INTEGER NOT NULL)`)
	registerRoute("PUT /api/v1/uploads/{uploadId}", func(s *Server) http.HandlerFunc { return s.handleUploadPut })
	registerRoute("GET /api/v1/device/blobs/{sha256}", func(s *Server) http.HandlerFunc { return s.handleDeviceBlob })
	registerGatewayTick(func(g *gateway, now time.Time) {
		m := mediaOf(g.s)
		if now.Sub(m.lastPrune) < 10*time.Minute {
			return
		}
		m.lastPrune = now
		go m.uploads.prune(now)
		for id := range m.draftUploads {
			if g.drafts[id] == nil {
				delete(m.draftUploads, id)
			}
		}
	})
}

// ---- 每台伺服器的媒體狀態 ----

type mediaState struct {
	s       *Server
	access  *accessTokens
	uploads *uploadRegistry

	// 以下受 g.mu 保護
	draftUploads map[string][]syncproto.UploadClaim // 伺服器草稿上附加的上傳（第一次送出的 conversationCreate 帶上）
	lastPrune    time.Time
}

var mediaStates sync.Map // *Server → *mediaState

func mediaOf(s *Server) *mediaState {
	if v, ok := mediaStates.Load(s); ok {
		return v.(*mediaState)
	}
	m := &mediaState{s: s, access: newAccessTokens(), draftUploads: map[string][]syncproto.UploadClaim{}, lastPrune: time.Now()}
	m.uploads = newUploadRegistry(s)
	v, _ := mediaStates.LoadOrStore(s, m)
	return v.(*mediaState)
}

// ---- 上傳的登記 ----

type uploadEntry struct {
	completed bool
	sha256    string
	size      int64
	at        time.Time
}

type uploadRegistry struct {
	s       *Server
	dir     string
	now     func() time.Time // 測試換成假時鐘
	mu      sync.Mutex
	entries map[string]uploadEntry
}

func newUploadRegistry(s *Server) *uploadRegistry {
	u := &uploadRegistry{s: s, dir: filepath.Join(s.cfg.DataDir, "media", "blobs"), now: time.Now, entries: map[string]uploadEntry{}}
	rows, err := s.st.db.Query(`SELECT upload_id, sha256, size, at FROM media_uploads`)
	if err != nil {
		return u
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var id, sha string
		var size, at int64
		if rows.Scan(&id, &sha, &size, &at) != nil || !syncproto.IsUploadID(id) || !syncproto.IsBlobID(sha) {
			continue
		}
		if t := time.UnixMilli(at); now.Sub(t) < uploadLifetime {
			u.entries[id] = uploadEntry{completed: true, sha256: sha, size: size, at: t}
		}
	}
	return u
}

func (u *uploadRegistry) expired(e uploadEntry, now time.Time) bool {
	return e.completed && now.Sub(e.at) >= uploadLifetime
}

type uploadDecision int

const (
	uploadNew uploadDecision = iota
	uploadExisting
	uploadConflict
	uploadTooLarge
)

// begin（UploadRules.Decide）：讀本文之前的判斷；New 時這個 id 改成「正在上傳」，之後一定要 complete 或 abort
func (u *uploadRegistry) begin(id string, declared int64) (uploadDecision, uploadEntry) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if declared > maxUploadBytes {
		return uploadTooLarge, uploadEntry{}
	}
	now := u.now()
	e, ok := u.entries[id]
	if ok && !e.completed {
		return uploadConflict, e
	}
	if ok && !u.expired(e, now) {
		if declared >= 0 && declared != e.size {
			return uploadConflict, e
		}
		return uploadExisting, e
	}
	u.entries[id] = uploadEntry{at: now}
	return uploadNew, uploadEntry{}
}

func (u *uploadRegistry) abort(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if e, ok := u.entries[id]; ok && !e.completed {
		delete(u.entries, id)
	}
}

func (u *uploadRegistry) complete(id, sha string, size int64) error {
	now := u.now()
	if _, err := u.s.st.db.Exec(`INSERT OR REPLACE INTO media_uploads(upload_id, sha256, size, at) VALUES(?,?,?,?)`, id, sha, size, now.UnixMilli()); err != nil {
		return err
	}
	u.mu.Lock()
	u.entries[id] = uploadEntry{completed: true, sha256: sha, size: size, at: now}
	u.mu.Unlock()
	return nil
}

// tryVerify（IUploadRegistry.TryVerify）：每一筆都已上傳完成、沒過期、雜湊與大小都相符才回 true
func (u *uploadRegistry) tryVerify(claims []syncproto.UploadClaim) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	for _, c := range claims {
		e, ok := u.entries[c.UploadID]
		if !ok || !e.completed || u.expired(e, now) || e.size != c.Size || e.sha256 != c.Sha256 {
			return false
		}
	}
	return true
}

// blobAvailable：這個 SHA-256 是某個還沒過期的上傳（E6 只給這些）
func (u *uploadRegistry) blobAvailable(sha string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	for _, e := range u.entries {
		if e.completed && e.sha256 == sha && !u.expired(e, now) {
			return true
		}
	}
	return false
}

// prune：過期的列刪掉，沒有任何登記引用的檔刪掉（背景）
func (u *uploadRegistry) prune(now time.Time) {
	u.mu.Lock()
	keep := map[string]bool{}
	var gone []string
	for id, e := range u.entries {
		if u.expired(e, now) {
			gone = append(gone, id)
			delete(u.entries, id)
		} else if e.completed {
			keep[e.sha256] = true
		}
	}
	u.mu.Unlock()
	for _, id := range gone {
		_, _ = u.s.st.db.Exec(`DELETE FROM media_uploads WHERE upload_id=?`, id)
	}
	_, _ = u.s.st.db.Exec(`DELETE FROM media_uploads WHERE at < ?`, now.Add(-uploadLifetime).UnixMilli())
	list, _ := os.ReadDir(u.dir)
	for _, f := range list {
		if syncproto.IsBlobID(f.Name()) && !keep[f.Name()] {
			if fi, err := f.Info(); err == nil && now.Sub(fi.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(u.dir, f.Name()))
			}
		}
	}
}

// ---- E4 ----

func (s *Server) handleUploadPut(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		apiError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	if s.sessionFrom(r) == nil {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	id := r.PathValue("uploadId")
	if !syncproto.IsUploadID(id) {
		apiError(w, http.StatusBadRequest, "invalid")
		return
	}
	declared := r.ContentLength
	if declared > maxUploadBytes {
		apiError(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	u := mediaOf(s).uploads
	kind, existing := u.begin(id, declared)
	switch kind {
	case uploadTooLarge:
		apiError(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	case uploadConflict:
		apiError(w, http.StatusConflict, "conflict")
		return
	case uploadExisting:
		sha, n, err := hashBody(r.Body, existing.size)
		if err != nil {
			apiError(w, http.StatusBadRequest, "invalid")
			return
		}
		if n != existing.size || sha != existing.sha256 {
			apiError(w, http.StatusConflict, "conflict")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"uploadId": id, "sha256": existing.sha256, "size": existing.size})
		return
	}
	done := false
	defer func() {
		if !done {
			u.abort(id)
		}
	}()
	if free := diskFree(s.cfg.DataDir); free >= 0 && free < minFreeBytes {
		apiError(w, http.StatusInsufficientStorage, "insufficient_storage")
		return
	}
	sha, n, status, code := u.store(r.Body)
	if status != 0 {
		apiError(w, status, code)
		return
	}
	if err := u.complete(id, sha, n); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	done = true
	s.st.audit("owner", clientIP(r), "upload.put", id, "ok", map[string]any{"size": n})
	writeJSON(w, http.StatusCreated, map[string]any{"uploadId": id, "sha256": sha, "size": n})
}

// store：本文寫進暫存檔、邊收邊算 SHA-256（超過上限 413），完成後改名成 blobs/{sha256}
func (u *uploadRegistry) store(body io.Reader) (sha string, n int64, status int, code string) {
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return "", 0, http.StatusServiceUnavailable, "unavailable"
	}
	f, err := os.CreateTemp(u.dir, "up-*.tmp")
	if err != nil {
		return "", 0, http.StatusServiceUnavailable, "unavailable"
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	n, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(body, maxUploadBytes+1))
	cerr := f.Close()
	if err != nil {
		return "", 0, http.StatusBadRequest, "invalid"
	}
	if n > maxUploadBytes {
		return "", 0, http.StatusRequestEntityTooLarge, "too_large"
	}
	if cerr != nil {
		return "", 0, http.StatusServiceUnavailable, "unavailable"
	}
	sha = hex.EncodeToString(h.Sum(nil))
	dst := filepath.Join(u.dir, sha)
	if _, err := os.Stat(dst); err == nil {
		now := time.Now()
		_ = os.Chtimes(dst, now, now)
		return sha, n, 0, ""
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", 0, http.StatusServiceUnavailable, "unavailable"
	}
	return sha, n, 0, ""
}

// hashBody：算本文的 SHA-256，最多讀 limit+1 個位元組
func hashBody(body io.Reader, limit int64) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(body, limit+1))
	if err != nil && !errors.Is(err, io.EOF) {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ---- E6：電腦下載上傳的檔 ----

func (s *Server) handleDeviceBlob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.deviceAuth(w, r); !ok {
		return
	}
	sha := r.PathValue("sha256")
	u := mediaOf(s).uploads
	if !syncproto.IsBlobID(sha) || !u.blobAvailable(sha) {
		apiError(w, http.StatusNotFound, "not_found")
		return
	}
	f, err := os.Open(filepath.Join(u.dir, sha))
	if err != nil {
		apiError(w, http.StatusNotFound, "not_found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		apiError(w, http.StatusNotFound, "not_found")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	r.Header.Del("If-Modified-Since")
	r.Header.Del("If-None-Match")
	r.Header.Del("If-Range")
	_ = fi
	http.ServeContent(w, r, "", time.Time{}, f)
}

// SetMediaLimitsForTest：測試用（其他套件的端到端測試）：調整上傳上限與磁碟可用空間下限（CI 的磁碟常常不到 40 GB），回還原函式。
// 在啟動伺服器之前呼叫
func SetMediaLimitsForTest(maxUpload, minFree int64) (restore func()) {
	oldMax, oldFree := maxUploadBytes, minFreeBytes
	maxUploadBytes, minFreeBytes = maxUpload, minFree
	return func() { maxUploadBytes, minFreeBytes = oldMax, oldFree }
}
