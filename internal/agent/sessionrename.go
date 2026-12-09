package agent

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// 對話改名時，代理端的工作階段名稱跟著改（C# AgentHub.RenameAgentSession；ClaudeStreamRules.BuildRenameSessionRequest、
// AntigravityStreamRules.WriteConversationTitle／UpsertTitleInPbtxt）：
//   - Claude：程序開著時送 control_request rename_session（claude.ai／Claude App 的 Remote Control 工作階段名稱跟著改）；沒有程序時不必送
//   - Antigravity：寫進 <agy 資料夾>/annotations/<對話 id>.pbtxt 的 title（agy 自己的對話清單用它）
//   - Codex、Grok：沒有改名的協定
//
// 與 C# 的差異：CLI 回報的名稱（在 claude.ai 改名）反過來改對話標題的同步（session_title_changed）、沒有程序時記下名稱到下個程序啟動才送，
// 這一版沒有（Remote Control 還沒移植）；Antigravity 還沒有對話 id 時的待寫標題也沒有。

const maxSessionTitle = 200

// sessionTitleName：送給 CLI 的名稱：去頭尾空白、超過上限截斷（不切開字元）；空白回 ""
func sessionTitleName(title string) string {
	t := strings.TrimSpace(title)
	if utf8.RuneCountInString(t) <= maxSessionTitle {
		return t
	}
	return strings.TrimRight(string([]rune(t)[:maxSessionTitle]), " \t\r\n")
}

// syncAgentSessionTitle：持有 h.mu 時呼叫；草稿不處理
func (h *Hub) syncAgentSessionTitle(c *Conv) {
	if c == nil || c.Meta.IsDraft {
		return
	}
	name := sessionTitleName(c.Meta.Title)
	if name == "" {
		return
	}
	switch c.Meta.Provider {
	case "Claude":
		if c.sess != nil && c.sess.Alive() {
			_ = c.sess.ControlAsync(map[string]any{"subtype": "rename_session", "title": name, "source": "host"})
		}
	case "Antigravity":
		if a := h.account(c.Meta.AccountID); a != nil && c.Meta.SessionID != "" {
			writeAgyConversationTitle(a.resolveConfigDir(), c.Meta.SessionID, c.Meta.Title)
		}
	}
}

// writeAgyConversationTitle：更新 annotations/<id>.pbtxt 的 title，保留其他欄位（pinned、starred、archived、tags）；失敗靜默
func writeAgyConversationTitle(agyHome, convID, title string) bool {
	id := strings.TrimSpace(convID)
	if agyHome == "" || strings.TrimSpace(title) == "" || id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\:`) {
		return false
	}
	dir := filepath.Join(agyHome, "annotations")
	target := filepath.Join(dir, id+".pbtxt")
	if os.MkdirAll(dir, 0o755) != nil {
		return false
	}
	existing, _ := os.ReadFile(target)
	tmp := filepath.Join(dir, "."+id+"."+newID("")+".tmp")
	if os.WriteFile(tmp, []byte(upsertPbtxtTitle(string(existing), title)), 0o644) != nil {
		return false
	}
	if os.Rename(tmp, target) != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

func escapePbtxt(v string) string {
	var sb strings.Builder
	for _, r := range v {
		switch {
		case r == '\\':
			sb.WriteString(`\\`)
		case r == '"':
			sb.WriteString(`\"`)
		case r == '\t':
			sb.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// upsertPbtxtTitle：更新或插入 title:"..." 欄位（原本有就原地換掉並只留一行，沒有就放在最前面），其他欄位照舊
func upsertPbtxtTitle(existing, title string) string {
	clean := strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(title))
	titleLine := `title:"` + escapePbtxt(clean) + `"`
	if strings.TrimSpace(existing) == "" {
		return titleLine + "\n"
	}
	var kept []string
	replaced := false
	for _, line := range strings.Split(strings.ReplaceAll(existing, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "title:") {
			if !replaced {
				kept = append(kept, titleLine)
				replaced = true
			}
			continue
		}
		if line != "" {
			kept = append(kept, line)
		}
	}
	if !replaced {
		kept = append([]string{titleLine}, kept...)
	}
	return strings.Join(kept, "\n") + "\n"
}
