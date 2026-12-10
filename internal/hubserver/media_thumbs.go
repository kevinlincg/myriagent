package hubserver

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func init() {
	registerSchema(`CREATE TABLE IF NOT EXISTS media_thumbs(device_id TEXT NOT NULL, ref TEXT NOT NULL, data BLOB NOT NULL, used_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(device_id,ref))`)
	registerRoute("PUT /api/v1/device/thumbs/{ref}", func(s *Server) http.HandlerFunc { return s.handleThumbPut })
	registerRoute("GET /api/v1/device/thumbs/missing", func(s *Server) http.HandlerFunc { return s.handleThumbMissing })
}

var maxListThumbCacheBytes int64 = 2 << 30

func (s *Server) cachedThumb(row mediaRefRow) []byte {
	var data []byte
	_ = s.st.db.QueryRow(`SELECT data FROM media_thumbs WHERE device_id=? AND ref=?`, row.dev, row.ref).Scan(&data)
	if len(data) > 0 {
		_, _ = s.st.db.Exec(`UPDATE media_thumbs SET used_at=? WHERE device_id=? AND ref=?`, time.Now().UnixNano(), row.dev, row.ref)
	}
	return data
}
func (s *Server) saveThumb(row mediaRefRow, data []byte) {
	// 項目縮圖保存於資料庫；抽屜快取用相同表，以插入時間 LRU 限為 2 GB。
	if free := diskFree(s.cfg.DataDir); free >= 0 && free < minFreeBytes {
		return
	}
	_, _ = s.st.db.Exec(`INSERT OR REPLACE INTO media_thumbs(device_id,ref,data,used_at) VALUES(?,?,?,?)`, row.dev, row.ref, data, time.Now().UnixNano())
	_, _ = s.st.db.Exec(`DELETE FROM media_thumbs WHERE (device_id,ref) NOT IN (SELECT device_id,ref FROM media_refs)`)
	for {
		var total int64
		_ = s.st.db.QueryRow(`SELECT COALESCE(SUM(length(t.data)),0) FROM media_thumbs t JOIN media_refs r ON r.device_id=t.device_id AND r.ref=t.ref WHERE r.purpose='list'`).Scan(&total)
		if total <= maxListThumbCacheBytes {
			break
		}
		res, err := s.st.db.Exec(`DELETE FROM media_thumbs WHERE (device_id,ref) IN (SELECT t.device_id,t.ref FROM media_thumbs t JOIN media_refs r ON r.device_id=t.device_id AND r.ref=t.ref WHERE r.purpose='list' ORDER BY t.used_at,t.ref LIMIT 1)`)
		if err != nil {
			break
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			break
		}
	}

}
func (s *Server) handleThumbPut(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.deviceAuth(w, r)
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	row, ok := s.lookupMedia(syncproto.MediaKey(dev, ref), "thumb")
	if !ok || !strings.HasPrefix(row.purpose, "item:") || r.Header.Get(syncproto.HdrConversation) != row.cid {
		apiError(w, 404, "not_found")
		return
	}
	if r.ContentLength < 0 {
		apiError(w, 411, "length_required")
		return
	}
	if r.ContentLength > 512<<10 {
		apiError(w, 413, "too_large")
		return
	}
	if free := diskFree(s.cfg.DataDir); free >= 0 && free < minFreeBytes {
		apiError(w, 507, "insufficient_storage")
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, (512<<10)+1))
	if err != nil || int64(len(data)) != r.ContentLength {
		apiError(w, 400, "invalid")
		return
	}
	if len(data) > 512<<10 {
		apiError(w, 413, "too_large")
		return
	}
	if !validThumb(data) {
		apiError(w, 415, "unsupported_type")
		return
	}
	s.saveThumb(row, data)
	writeJSON(w, 200, map[string]any{"sha256": shaHexBytes(data), "length": len(data)})
}
func (s *Server) handleThumbMissing(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.deviceAuth(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := 200
	var at int64 = 1<<63 - 1
	ref := "ZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	var err error
	if len(q["limit"]) > 1 || len(q["before"]) > 1 {
		apiError(w, 400, "invalid")
		return
	}
	limit = mediaMissingLimit(q.Get("limit"))
	if v := q.Get("before"); v != "" {
		parts := strings.SplitN(v, "_", 2)
		if len(parts) != 2 || len(parts[0]) > 19 || !syncproto.IsMediaRef(parts[1]) {
			apiError(w, 400, "invalid")
			return
		}
		at, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil || at < 0 {
			apiError(w, 400, "invalid")
			return
		}
		ref = parts[1]
	}
	rows, err := s.st.db.Query(`SELECT r.ref,r.conv_id,r.item_id,r.created_at FROM media_refs r JOIN conversations c ON c.id=r.conv_id LEFT JOIN media_thumbs t ON r.device_id=t.device_id AND r.ref=t.ref WHERE r.device_id=? AND r.purpose LIKE 'item:%' AND t.ref IS NULL AND (r.created_at,r.ref)<(?,?) ORDER BY r.created_at DESC,r.ref DESC LIMIT ?`, dev, at, ref, limit)
	if err != nil {
		apiError(w, 503, "unavailable")
		return
	}
	defer rows.Close()
	out := []any{}
	var next any
	for rows.Next() {
		var value, cid, item string
		var created int64
		if rows.Scan(&value, &cid, &item, &created) != nil {
			continue
		}
		out = append(out, map[string]any{"ref": value, "conversationId": cid, "itemId": item})
		next = strconv.FormatInt(created, 10) + "_" + value
	}
	if len(out) < limit {
		next = nil
	}
	writeJSON(w, 200, map[string]any{"refs": out, "next": next})
}

func shaHexBytes(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// MissingLimit 同 C#：不是無符號十進位數字用預設，合法數字夾到1～200。
func mediaMissingLimit(v string) int {
	if v == "" || strings.IndexFunc(v, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return 200
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 200
	}
	return min(200, max(1, n))
}
