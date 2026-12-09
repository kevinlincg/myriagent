package agent

import "os"

// discardDraft（呼叫時持有 h.mu）：沒送出的草稿被丟棄（最後一個顯示它的視窗關了它）：
// 從清單移除、撤銷附件的 /media 與 /thumb 登記、在背景刪掉對話資料夾（含 attachments/ 與給模型看的圖）
// （照 C# 的 AgentHub.DiscardDraft）。匯入中的附件在匯入完成時另外清（importAsyncDone：對話已不在 h.convs 就刪資料夾）
func (h *Hub) discardDraft(c *Conv) {
	delete(h.convs, c.Meta.ID)
	if c.att != nil {
		for _, a := range c.att.pending {
			for _, p := range a.ModelImagePaths {
				revokeSavePath(p)
			}
			revokeSavePath(a.StoredPath)
		}
		c.att.pending = nil
	}
	dir := h.convDir(c.Meta.ID)
	go func() { _ = os.RemoveAll(dir) }()
}
