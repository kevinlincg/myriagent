package agent

import (
	"os"
	"path/filepath"
	"sort"
)

// restoreAttachments 把被移除的使用者項目的附件還回輸入區（回溯、取消插入；照 C# 的 AgentHub.Rewind／SteerCancel：
// 輸入區已有同一個 id 的就不重複加）。呼叫時持有 h.mu；呼叫端負責標記輸入區要重送（c.dirtyComp）。
// 附件的複本還在對話資料夾裡就還得回去；複本不見了的略過（卡片會指向不存在的檔案，不如不放）
func (c *Conv) restoreAttachments(it *Item) {
	if it == nil || len(it.Attachments) == 0 {
		return
	}
	st := c.attState()
	have := map[string]bool{}
	for _, a := range st.pending {
		have[a.ID] = true
	}
	byID := map[string]*attachment{}
	for _, a := range it.atts {
		byID[a.ID] = a
	}
	for _, w := range it.Attachments {
		if have[w.ID] {
			continue
		}
		a := byID[w.ID]
		if a == nil {
			a = attFromWire(w) // 重啟後記憶體裡的附件沒了：由存檔的卡片資料還原
		}
		if a == nil {
			continue
		}
		if fi, err := os.Stat(a.StoredPath); err != nil || fi.IsDir() {
			continue
		}
		have[a.ID] = true
		st.pending = append(st.pending, a)
	}
	it.atts = nil
	c.dirtyComp = true
}

// attFromWire：由存在項目裡的附件卡片還原附件（大小重新量；給模型看的圖：圖片重新判斷、影片取已擷取的畫面）
func attFromWire(w Attachment) *attachment {
	if w.Path == "" || !isLocalPath(w.Path) {
		return nil
	}
	fi, err := os.Stat(w.Path)
	if err != nil || fi.IsDir() {
		return nil
	}
	a := &attachment{ID: w.ID, FileName: w.Name, StoredPath: w.Path, Kind: w.Kind, SizeBytes: fi.Size(), Waveform: w.Wave}
	if a.FileName == "" {
		a.FileName = filepath.Base(w.Path)
	}
	modelDir := filepath.Join(filepath.Dir(w.Path), ".model")
	switch a.Kind {
	case attKindImage:
		attPrepareImage(a, modelDir)
	case attKindVideo:
		frames, _ := filepath.Glob(filepath.Join(modelDir, a.ID+"_*.jpg"))
		sort.Slice(frames, func(i, j int) bool {
			return len(frames[i]) < len(frames[j]) || (len(frames[i]) == len(frames[j]) && frames[i] < frames[j])
		})
		a.ModelImagePaths = frames
	}
	return a
}
