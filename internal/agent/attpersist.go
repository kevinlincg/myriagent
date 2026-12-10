package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

func init() {
	// 只標記存檔，不在每次 composer 推送時做磁碟 I/O。
	registerFlushHook(func(h *Hub, c *Conv, items []*Item, header, composer bool) {
		if composer && !c.Meta.IsDraft {
			c.needSave = true
		}
	})
}

// 未送出的附件獨立側存；新草稿仍沿用不保存、關閉即丟棄的既有規則。
func (c *Conv) savePendingAttachments(h *Hub) {
	var pending []*attachment
	if c.att != nil {
		pending = c.att.pending
	}
	path := filepath.Join(h.convDir(c.Meta.ID), "pending-attachments.json")
	if len(pending) == 0 {
		_ = os.Remove(path)
		return
	}
	writeJSON(path, pending)
}

func (c *Conv) loadPendingAttachments(h *Hub) {
	b, err := os.ReadFile(filepath.Join(h.convDir(c.Meta.ID), "pending-attachments.json"))
	if err != nil || len(b) > 1024*1024 {
		return
	}
	var pending []*attachment
	if json.Unmarshal(b, &pending) != nil {
		return
	}
	dir := h.attachmentDir(c.Meta.ID)
	seen := map[string]bool{}
	for _, a := range pending {
		if a == nil || a.ID == "" || seen[a.ID] || !pendingAttachmentFile(dir, a.StoredPath) {
			continue
		}
		if len(c.attState().pending) >= attMaxPerMessage {
			break
		}
		info, err := os.Stat(a.StoredPath)
		if err != nil {
			continue
		}
		a.SizeBytes = info.Size()
		// 只沿用本對話內仍存在的模型圖片，不在啟動時重製縮圖或寫入附件。
		images := []string{}
		seconds := []float64{}
		for i, p := range a.ModelImagePaths {
			if pendingAttachmentFile(dir, p) {
				images = append(images, p)
				if i < len(a.FrameSeconds) {
					seconds = append(seconds, a.FrameSeconds[i])
				}
			}
		}
		a.ModelImagePaths, a.FrameSeconds = images, seconds
		c.att.pending = append(c.att.pending, a)
		seen[a.ID] = true
	}
}

func pendingAttachmentFile(dir, path string) bool {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	f, err := os.Open(resolved)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}
