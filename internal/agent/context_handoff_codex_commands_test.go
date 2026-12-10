package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 換帳戶後的第一個特殊命令仍須走專用RPC；完整交接由thread指示交付。
func TestContextHandoffCodexFirstSpecialCommand(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, command := range []string{"/compact", "/review commit abcdef1"} {
			name := "完整交接"
			if native {
				name = "原生續接"
			}
			t.Run(name+command, func(t *testing.T) {
				h, tv, log := newCodexTestHub(t)
				h.mu.Lock()
				c, source, target := nativeTestConv(t, h, "Codex")
				if native {
					nativeTestWrite(t, filepath.Join(source.ConfigDir, "sessions", "rollout-"+nativeTestSID+".jsonl"), "{\"type\":\"session_meta\",\"payload\":{\"id\":\""+nativeTestSID+"\"}}\n")
				} else {
					source.Provider = "Claude"
					c.Meta.Provider = "Claude"
				}
				item := c.addItem("Tool")
				item.ToolName = "Bash"
				item.Output = strings.Repeat("完整工具結果不能截斷。", 2000) + "工具結果尾端"
				tv.v.open[c.Meta.ID] = true
				tv.v.ready = true
				id := c.Meta.ID
				h.mu.Unlock()
				tv.send(map[string]any{"cmd": "setAccount", "conversationId": id, "accountId": target.ID})
				waitCond(t, h, "特殊指令前完成換帳戶", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
				h.mu.Lock()
				pending, err := readContextHandoffPending(h, c)
				if err != nil || pending == nil || pending.NativeAttempt != native {
					h.mu.Unlock()
					t.Fatalf("交接模式錯誤：%+v %v", pending, err)
				}
				archive, err := h.loadConversationHandoff(c)
				h.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": command})
				tv.waitIdle(id)
				if calls := codexCalls(t, log, "turn/start"); len(calls) != 0 {
					t.Fatalf("特殊命令被交接前綴變成普通turn/start：%v", calls)
				}
				method := "thread/compact/start"
				if strings.HasPrefix(command, "/review") {
					method = "review/start"
				}
				calls := codexCalls(t, log, method)
				if len(calls) != 1 {
					t.Fatalf("未保留專用RPC %s：%v", method, codexLog(t, log))
				}
				if method == "review/start" {
					target, _ := calls[0]["target"].(map[string]any)
					if target["type"] != "commit" || target["sha"] != "abcdef1" {
						t.Fatalf("review target遺失：%v", target)
					}
				}
				openMethod := "thread/start"
				if native {
					openMethod = "thread/resume"
				}
				opened := codexCalls(t, log, openMethod)
				if len(opened) != 1 {
					t.Fatalf("thread開啟方式不符：%s %v", openMethod, opened)
				}
				instructions, _ := opened[0]["developerInstructions"].(string)
				if !strings.Contains(instructions, archive.Prompt) {
					t.Fatalf("thread指示沒有完整交接索引：%q", instructions)
				}
				if _, err := os.Stat(contextHandoffPath(h, c)); err != nil {
					t.Fatalf("特殊指令完成後仍須保留交接，避免compact後重啟遺失前情：%v", err)
				}
				tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接續處理原本的工作"})
				tv.waitIdle(id)
				turns := codexCalls(t, log, "turn/start")
				if len(turns) != 1 {
					t.Fatalf("後續一般要求才應啟動唯一普通turn：%v", turns)
				}
				delivered := false
				inputs, _ := turns[0]["input"].([]any)
				for _, input := range inputs {
					part, _ := input.(map[string]any)
					text, _ := part["text"].(string)
					if strings.Contains(text, archive.Prompt) && strings.Contains(text, "接續處理原本的工作") {
						delivered = true
					}
				}
				if !delivered {
					t.Fatalf("一般後續要求必須實際附帶完整交接索引：%v", turns)
				}
				if _, err := os.Stat(contextHandoffPath(h, c)); !os.IsNotExist(err) {
					t.Fatalf("一般要求成功交付索引後才應清除pending：%v", err)
				}
			})
		}
	}
}

// CLI拒絕已有寫入者的resume時，不可另開thread或把未交付的交接標記清掉。
func TestContextHandoffCodexSpecialCommandBusyResumeRetainsPending(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	h.mu.Lock()
	c, source, target := nativeTestConv(t, h, "Codex")
	source.Provider = "Claude"
	c.Meta.Provider = "Claude"
	c.addItem("Assistant").Text = "尚未完成的原始工作"
	tv.v.open[c.Meta.ID] = true
	tv.v.ready = true
	id := c.Meta.ID
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "setAccount", "conversationId": id, "accountId": target.ID})
	waitCond(t, h, "拒絕續接測試完成換帳戶", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
	h.mu.Lock()
	// fake CLI以busy前綴注入active writer錯誤；此處只測CLI拒絕後的交付交易。
	c.Meta.SessionID = "busy-thread"
	c.Meta.SessionStarted = true
	if err := saveContextHandoffPending(h, c, target, true); err != nil {
		h.mu.Unlock()
		t.Fatal(err)
	}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/compact"})
	tv.waitIdle(id)
	if len(codexCalls(t, log, "thread/resume")) != 1 || len(codexCalls(t, log, "thread/start")) != 0 || len(codexCalls(t, log, "turn/start")) != 0 || len(codexCalls(t, log, "thread/compact/start")) != 0 {
		t.Fatalf("active writer拒絕後不可分岔或送指令：%v", codexLog(t, log))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	pending, err := readContextHandoffPending(h, c)
	if err != nil || pending == nil {
		t.Fatalf("尚未交付的交接必須保留：%+v %v", pending, err)
	}
}
