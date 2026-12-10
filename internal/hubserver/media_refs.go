package hubserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 參照索引跟著 Go 的 ConvSync 交易成功後更新；不依賴 C# 的 outbox。
func init() {
	registerSchema(`CREATE TABLE IF NOT EXISTS media_refs(device_id TEXT NOT NULL, ref TEXT NOT NULL, conv_id TEXT NOT NULL, item_id TEXT NOT NULL, purpose TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(device_id,ref))`)
	convItemHooks = append(convItemHooks, indexMediaItems)
	for _, route := range []struct{ path, purpose string }{{"GET /m/{key}", "media"}, {"GET /t/{key}", "thumb"}, {"GET /f/{key}", "file"}} {
		purpose := route.purpose
		registerRoute(route.path, func(s *Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if s.sessionFrom(r) == nil {
					apiError(w, 401, "unauthenticated")
					return
				}
				s.serveRemoteMedia(w, r, purpose, false)
			}
		})
	}
	registerRoute("GET /api/v1/device/media/{key}", func(s *Server) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, ok := s.deviceAuth(w, r); !ok {
				return
			}
			p := r.URL.Query().Get("purpose")
			if p != "media" && p != "thumb" && p != "file" {
				apiError(w, 400, "invalid")
				return
			}
			s.serveRemoteMedia(w, r, p, true)
		}
	})
}

func indexMediaItems(g *gateway, dev, cid string, m *syncproto.ConvSync) {
	tx, err := g.s.st.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	if m.Reset {
		if _, err := tx.Exec(`DELETE FROM media_refs WHERE conv_id=? AND purpose LIKE 'item:%'`, cid); err != nil {
			return
		}
	}
	for _, id := range m.Removed {
		if _, err := tx.Exec(`DELETE FROM media_refs WHERE conv_id=? AND item_id=?`, cid, id); err != nil {
			return
		}
	}
	for _, raw := range m.Items {
		var item map[string]any
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		id, _ := item["id"].(string)
		if id == "" {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM media_refs WHERE conv_id=? AND item_id=?`, cid, id); err != nil {
			return
		}
		refs, _ := item["mediaRefs"].([]any)
		for _, x := range refs {
			ref, _ := x.(string)
			if !syncproto.IsMediaRef(ref) {
				continue
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO media_refs(device_id,ref,conv_id,item_id,purpose,created_at) VALUES(?,?,?,?,?,?)`, dev, ref, cid, id, "item:"+id, time.Now().UnixMilli()); err != nil {
				return
			}
		}
	}
	_ = tx.Commit()
}

type mediaRefRow struct {
	dev, ref, cid, item, purpose string
	created                      int64
}

func (s *Server) lookupMedia(key, purpose string) (mediaRefRow, bool) {
	dev, ref, ok := syncproto.ParseMediaKey(key)
	if !ok {
		return mediaRefRow{}, false
	}
	row := mediaRefRow{dev: dev, ref: ref}
	if s.st.db.QueryRow(`SELECT conv_id,item_id,purpose,created_at FROM media_refs WHERE device_id=? AND ref=?`, dev, ref).Scan(&row.cid, &row.item, &row.purpose, &row.created) != nil {
		return row, false
	}
	if !mediaRefAllowed(row.purpose, purpose, row.created, time.Now().UnixMilli()) {
		return row, false
	}
	g := s.gw
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.convs[row.cid]
	if c == nil || c.deviceID != dev {
		return row, false
	}
	// metadata 的項目清空時索引一併清掉；每次再檢查項目仍在，刪除立刻收回。
	if strings.HasPrefix(row.purpose, "item:") {
		var n int
		if s.st.db.QueryRow(`SELECT count(*) FROM items WHERE conv_id=? AND item_id=?`, row.cid, row.item).Scan(&n) != nil || n == 0 {
			return row, false
		}
	}
	return row, true
}
func mediaRefAllowed(refPurpose, purpose string, created, now int64) bool {
	switch refPurpose {
	case "list":
		return purpose != "file" && now-created < (30*24*time.Hour).Milliseconds()
	case "file":
		return purpose == "file" && now-created < (15*time.Minute).Milliseconds()
	default:
		return strings.HasPrefix(refPurpose, "item:") && len(refPurpose) > 5 && purpose != "file"
	}
}
