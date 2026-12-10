package agent

import (
	"fmt"
	"strings"
)

// queueWire：給網頁看的佇列（照 C# 的 RenderComposer）：顯示文字（語音訊息是「語音訊息（0:12）」）；
// 帶附件的在後面加「（附 N 個檔案）」
func queueWire(queue []QueuedMessage) []QueuedMessage {
	out := make([]QueuedMessage, 0, len(queue))
	for _, q := range queue {
		text := q.shown()
		if len(q.atts) > 0 {
			text = strings.TrimSpace(fmt.Sprintf("%s（附 %d 個檔案）", text, len(q.atts)))
		}
		raw := q.Text
		out = append(out, QueuedMessage{ID: q.ID, Text: text, EditText: &raw, AttachmentCount: len(q.atts)})
	}
	return out
}

// sendBlockedByImport：附件還在匯入、語音還在辨識：這時不能送出（C# 的 ImportingCount > 0）
func (c *Conv) sendBlockedByImport() bool {
	return (c.att != nil && c.att.importing > 0) || voiceBusy[c] > 0
}

// rejectSend（呼叫時持有 h.mu）：這則沒有送出：網頁把原文還回輸入框、對話欄那則「送出中」標成沒有送出並寫原因，另跳錯誤提示
// （docs/web-protocol.md 的 sendRejected）
func (h *Hub) rejectSend(v *View, c *Conv, text, reason string) {
	h.sendTo(v, map[string]any{"type": "sendRejected", "conversationId": c.Meta.ID, "text": text, "reason": reason})
	h.toastLevel(v, reason, "error")
}
