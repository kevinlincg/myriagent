package agent

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func assertGrokHandoffPrompt(t *testing.T, log string, archive *conversationHandoff, request string) {
	t.Helper()
	line := waitLog(t, log, "session/prompt", archive.JSONPath, archive.MarkdownPath, request)
	_, payload, ok := strings.Cut(line, " session/prompt ")
	var params map[string]any
	if !ok || json.Unmarshal([]byte(payload), &params) != nil {
		t.Fatalf("無法解析實際Grok prompt：%s", line)
	}
	var text strings.Builder
	parts, _ := params["prompt"].([]any)
	for _, part := range parts {
		block, _ := part.(map[string]any)
		value, _ := block["text"].(string)
		text.WriteString(value)
	}
	if !strings.Contains(text.String(), archive.Prompt) || !strings.Contains(text.String(), request) {
		t.Fatalf("一般prompt未交付完整索引與新要求：%s", text.String())
	}
}

func TestContextHandoffGrokFirstCompactCommand(t *testing.T) {
	for _, sourceProvider := range []string{"Grok", "Claude"} {
		t.Run(sourceProvider+"到Grok", func(t *testing.T) {
			h, tv, _, log := newACPTestHub(t, "grok", "Grok")
			h.mu.Lock()
			c, source, target := nativeTestConv(t, h, "Grok")
			source.Provider, c.Meta.Provider = sourceProvider, sourceProvider
			c.addItem("User").Text = "保留尚未完成的原始工作"
			c.addItem("Tool").Output = strings.Repeat("完整工具結果", 3000) + "結果尾端"
			id := c.Meta.ID
			tv.v.open[id], tv.v.ready = true, true
			h.mu.Unlock()
			tv.send(map[string]any{"cmd": "setAccount", "conversationId": id, "accountId": target.ID})
			waitCond(t, h, "Grok指令前交接完成", func() bool { return c.Meta.AccountID == target.ID && !contextHandoffActive(c) })
			h.mu.Lock()
			pending, err := readContextHandoffPending(h, c)
			if err != nil || pending == nil || pending.NativeAttempt {
				h.mu.Unlock()
				t.Fatalf("跨profile應使用完整交接：%+v %v", pending, err)
			}
			archive, err := h.loadConversationHandoff(c)
			h.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/compact"})
			tv.waitIdle(id)
			compactCount := 0
			for _, line := range fakeLog(log) {
				if strings.Contains(line, " session/prompt ") {
					t.Fatalf("壓縮被交接前綴轉為普通prompt：%s", line)
				}
				if strings.Contains(line, " _x.ai/compact_conversation ") {
					compactCount++
				}
			}
			if compactCount != 1 {
				t.Fatalf("預期一次專用壓縮RPC，實際%d：%v", compactCount, fakeLog(log))
			}
			if _, err := os.Stat(contextHandoffPath(h, c)); err != nil {
				t.Fatalf("壓縮尚未交付歷史，必須保留pending：%v", err)
			}
			tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接續原本工作"})
			tv.waitIdle(id)
			assertGrokHandoffPrompt(t, log, archive, "接續原本工作")
			if _, err := os.Stat(contextHandoffPath(h, c)); !os.IsNotExist(err) {
				t.Fatalf("一般prompt成功交付完整索引後應清除pending：%v", err)
			}
		})
	}
}

func TestContextHandoffGrokLostResumeCompactRetainsHistory(t *testing.T) {
	h, tv, account, log := newACPTestHub(t, "grok", "Grok")
	id := tv.draftFor(account, "lost-compact")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "記住壓縮前尚未完成的工作"})
	tv.waitIdle(id)
	h.mu.Lock()
	c := h.convs[id]
	if pending, err := readContextHandoffPending(h, c); err != nil || pending != nil {
		h.mu.Unlock()
		t.Fatalf("測試來源不應已有交接：%+v %v", pending, err)
	}
	h.closeSession(c)
	c.Meta.SessionID = "gone-compact"
	h.mu.Unlock()
	before := len(fakeLog(log))
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/compact"})
	tv.waitIdle(id)
	compactCount := 0
	for _, line := range fakeLog(log)[before:] {
		if strings.Contains(line, " session/prompt ") {
			t.Fatalf("續接遺失後仍應走專用壓縮RPC：%s", line)
		}
		if strings.Contains(line, " _x.ai/compact_conversation ") {
			compactCount++
		}
	}
	if compactCount != 1 {
		t.Fatalf("預期一次壓縮RPC，實際%d", compactCount)
	}
	h.mu.Lock()
	pending, err := readContextHandoffPending(h, c)
	if err != nil || pending == nil {
		h.mu.Unlock()
		t.Fatalf("遺失原生歷史後壓縮必須留下交接：%+v %v", pending, err)
	}
	archive, err := h.loadConversationHandoff(c)
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archive.JSONPath)
	if err != nil || !strings.Contains(string(data), "記住壓縮前尚未完成的工作") {
		t.Fatalf("交接未保存原始工作：%v", err)
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接續壓縮前的工作"})
	tv.waitIdle(id)
	assertGrokHandoffPrompt(t, log, archive, "接續壓縮前的工作")
	if _, err := os.Stat(contextHandoffPath(h, c)); !os.IsNotExist(err) {
		t.Fatalf("一般prompt成功交付索引後應清除pending：%v", err)
	}
}
