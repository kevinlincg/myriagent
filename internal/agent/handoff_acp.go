package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// prepareACPSameProviderResume 只允許同一份原生儲存區續接，不搬未知格式的資料庫、WAL 或帳戶設定。
// 呼叫者必須先等待舊程序真正結束；Close 將 c.proc 清空，不代表背景的程序已經退出。
// true 只表示可嘗試續接，仍須以 CLI 的 session/resume 或 session/load 成功回覆為準。
func prepareACPSameProviderResume(c *Conv, from, to *Account) (bool, error) {
	if c == nil || from == nil || to == nil || from.Provider != to.Provider ||
		(from.Provider != "Antigravity" && from.Provider != "Grok") || c.Meta.Provider != from.Provider {
		return false, nil
	}
	if !c.Meta.SessionStarted || c.Meta.SessionID == "" {
		return false, nil
	}
	if c.Meta.AccountID != from.ID {
		return false, fmt.Errorf("原帳戶與目前對話不一致，不能續接原生紀錄")
	}
	if !acpHandoffSessionID(c.Meta.SessionID) {
		return false, fmt.Errorf("原生對話識別不合格，改用完整交接紀錄")
	}
	if c.running || c.proc != nil {
		return false, fmt.Errorf("舊的 ACP 對話程序尚未關閉，不能續接同一份原生紀錄")
	}
	source, err := acpHandoffProfile(from)
	if err != nil {
		return false, fmt.Errorf("無法確認原帳戶的對話儲存區：%w", err)
	}
	target, err := acpHandoffProfile(to)
	if err != nil {
		return false, fmt.Errorf("無法確認接手帳戶的對話儲存區：%w", err)
	}
	return source == target, nil
}

// closeSession 前先取出結束通知；呼叫者關閉後不得持有 h.mu 等待，以免卡住 ACP 的退出回報。
func acpHandoffDone(c *Conv) <-chan struct{} {
	if c != nil {
		if p := c.acp(); p != nil && p.conn != nil {
			return p.conn.Done()
		}
	}
	return nil
}

func acpHandoffProfile(a *Account) (string, error) {
	dir := a.resolveConfigDir()
	// launch 的 agyEnv 以隔離 HOME 定位資料，不能把匯出的 brain 逐字稿當成 native session。
	if a.Provider == "Antigravity" && agyShadowed(a) {
		dir = agyConfigDir(a.ConfigDir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("設定資料夾不是目錄")
	}
	return resolved, nil
}

func acpHandoffSessionID(id string) bool {
	if len(id) > 256 || strings.TrimSpace(id) != id || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return false
		}
	}
	return id != ""
}

// 依 ACP v1 協商恢復方法；沒有能力時不得猜測方法。
// https://agentclientprotocol.com/protocol/v1/session-setup
func acpRestoreMethod(caps map[string]any) string {
	sessions, _ := caps["sessionCapabilities"].(map[string]any)
	if resume, ok := sessions["resume"].(map[string]any); ok && resume != nil {
		return "session/resume"
	}
	if caps["loadSession"] == true {
		return "session/load"
	}
	return ""
}

// session/load 會重播歷史；UI 已保留原卡片，僅略過歷史內容更新，不擋登入或核准請求。
func acpIsReplayedContent(kind string) bool {
	switch kind {
	case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update", "plan":
		return true
	}
	return false
}
