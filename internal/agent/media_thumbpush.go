package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 連線後補缺圖，之後每十秒補新定稿的項目。一次最多 500 筆，沒有一般同步待送時才做。
// 伺服器保存正本；本機記錄原圖已刪除七天，避免重連反覆重試。
func init() {
	registerSyncOnline(func(ctx context.Context, s *syncer, c *syncConn) error { go s.thumbPublishLoop(ctx, c); return nil })
}
func (s *syncer) thumbPublishLoop(ctx context.Context, c *syncConn) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.peer.Done():
			return
		case <-tick.C:
		}
		if s.pub.pendingCount() != 0 {
			continue
		}
		s.pushMissingThumbs(ctx, c)
	}
}
func (s *syncer) pushMissingThumbs(ctx context.Context, conn *syncConn) {
	// 分頁時若時間戳相同，最後一頁未滿仍會由下一輪補齊；最多處理 500 張。
	before := ""
	processed := 0
	for processed < 500 {
		resp, err := s.deviceDo(ctx, func(origin string) (*http.Request, error) {
			return http.NewRequest("GET", origin+"/api/v1/device/thumbs/missing?limit=200"+before, nil)
		})
		if err != nil {
			return
		}
		var page struct {
			Refs []struct{ Ref, ConversationID string }
			Next *string
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&page)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			return
		}
		for _, item := range page.Refs {
			if processed >= 500 {
				return
			}
			processed++
			if s.pub.pendingCount() != 0 {
				return
			}
			s.pushOneThumb(ctx, conn, item.Ref, item.ConversationID)
		}
		if page.Next == nil {
			return
		}
		before = "&before=" + url.QueryEscape(*page.Next)
	}
}
func (s *syncer) pushOneThumb(ctx context.Context, conn *syncConn, ref, cid string) {
	h := s.h
	h.mu.Lock()
	idx := h.loadMediaRefs()
	row, ok := idx.refs[ref]
	c := h.convs[row.Conv]
	if !ok || c == nil || strings.HasPrefix(row.Item, "@") || syncproto.ServerConversationID(conn.deviceID, row.Conv) != cid || row.GoneUntil > time.Now().UnixMilli() {
		h.mu.Unlock()
		return
	}
	path := row.Path
	send, meta := syncPublishPolicy(h, c)
	roots := []string{h.attachmentDir(c.Meta.ID), c.workDir(h)}
	blocked := h.mediaBlockedRoots()
	exportDir := ""
	for _, it := range c.Items {
		if it.ID == row.Item && row.Attachment == "" && declaredMediaPath(it, path) {
			exportDir = h.attachmentDir(c.Meta.ID)
			break
		}
	}
	h.mu.Unlock()
	if !send || meta {
		return
	}
	if exportDir != "" {
		if exported, err := exportBrainImage(path, exportDir); err == nil {
			path = exported
		}
	}
	f, err := openScopedMedia(roots, path, blocked...)
	if err != nil {
		if _, e := os.Stat(path); os.IsNotExist(e) {
			h.mu.Lock()
			row.GoneUntil = time.Now().Add(7 * 24 * time.Hour).UnixMilli()
			idx.refs[ref] = row
			h.saveMediaRefs()
			h.mu.Unlock()
		}
		return
	}
	fi, err := f.Stat()
	if err != nil || fi.Size() > 64<<20 {
		f.Close()
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, (64<<20)+1))
	f.Close()
	if err != nil {
		return
	}
	img := decodeMediaImage(data)
	if img == nil {
		return
	}
	thumb := encodeThumb(img, 320)
	if len(thumb) > 512<<10 {
		return
	}
	resp, err := s.deviceDo(ctx, func(origin string) (*http.Request, error) {
		r, e := http.NewRequest("PUT", origin+"/api/v1/device/thumbs/"+ref, bytes.NewReader(thumb))
		if e == nil {
			r.Header.Set(syncproto.HdrConversation, cid)
			r.Header.Set("Content-Type", "image/png")
		}
		return r, e
	})
	if err == nil {
		resp.Body.Close()
	}
}
