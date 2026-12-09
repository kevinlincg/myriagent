package agent

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// 對話上方「最近的指令」那一行的歷史指令（web-protocol 的 promptHistory；C# AgentHub.PromptHistory.cs、AgentHubRules.RecentPrompts）：
// 網頁只載入最後一頁、標頭的 lastPrompt 會截斷，所以按了才由這裡給完整的文字，只回給問的那個視窗。來源是對話的 items，app 重開後照樣在

const (
	promptHistoryLimit    = 50      // 最多幾則
	promptHistoryMaxChars = 100_000 // 更長的（貼上整份記錄檔之類）不列
)

// 畫面上的語音訊息文字（「語音訊息」或「語音訊息（0:12）」）：帶回輸入框沒有意義
var voiceDisplayText = regexp.MustCompile(`^語音訊息(（\d+(:\d{2}){1,2}）)?$`)

func init() {
	registerCommand("promptHistory", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		prompts := []map[string]any{}
		for _, it := range recentPrompts(c.Items, promptHistoryLimit) {
			prompts = append(prompts, map[string]any{"id": it.ID, "seq": it.Seq, "time": it.Time, "text": it.Text, "attachments": len(it.Attachments)})
		}
		h.sendTo(v, map[string]any{"type": "promptHistory", "conversationId": c.Meta.ID, "requestId": str(msg, "requestId"), "prompts": prompts})
	})
}

// recentPrompts：由新到舊的使用者訊息（含從其他電腦送來的；/clear 之前的也列——這是送過的指令，不是代理還看得到的前文）。
// 文字空白（只有附件）、太長、語音訊息與內容和較新的一則相同的略過，最多 limit 則
func recentPrompts(items []*Item, limit int) []*Item {
	var list []*Item
	seen := map[string]bool{}
	for i := len(items) - 1; i >= 0 && len(list) < limit; i-- {
		it := items[i]
		if it.Kind != "User" || strings.TrimSpace(it.Text) == "" || utf8.RuneCountInString(it.Text) > promptHistoryMaxChars {
			continue
		}
		if len(it.Attachments) > 0 && voiceDisplayText.MatchString(it.Text) {
			continue
		}
		if !seen[it.Text] {
			seen[it.Text] = true
			list = append(list, it)
		}
	}
	return list
}
