package agent

import "errors"

// codexAttachmentRejection：Codex 的 /review、/compact 是專用 RPC，不接受附件（照 C# 的 CodexAgentSession：
// 「審查與壓縮不接受附件，請先移除附件再執行」）。送出前檢查（附件說明會接在文字後面，不擋的話整段會被當成審查的自訂指示）；
// 指令本身不合格（commit 雜湊、分支名稱）照 codexSpecialTurn 的錯誤。不是 Codex 或不是這類指令回 nil
func codexAttachmentRejection(c *Conv, text string, atts []*attachment) error {
	if c.Meta.Provider != "Codex" {
		return nil
	}
	_, _, special, err := codexSpecialTurn(text, "")
	if err != nil {
		return err
	}
	if special && len(atts) > 0 {
		return errors.New("審查與壓縮不接受附件，請先移除附件再執行")
	}
	return nil
}
