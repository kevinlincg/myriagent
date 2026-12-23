package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

func TestQuickHistoryPrunesOnlyUnpinnedAndRejectsNormal(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	normal := tv.newDraft()
	h.mu.Lock()
	for i := 0; i < 13; i++ {
		c := &Conv{Meta: ConvMeta{ID: fmt.Sprintf("history-%02d", i), UpdatedAt: int64(i)}}
		c.Meta.Ephemeral = true
		c.init()
		h.convs[c.Meta.ID] = c
		c.save(h)
	}
	h.convs["history-00"].running = true
	h.convs["history-01"].addItem("Question").Status = "Waiting"
	tv.v.open["history-02"] = true
	h.pruneQuickChats()
	if len(h.quickChatHistory()) != 13 {
		t.Fatal("不能刪掉執行中、等回答或開著的歷史")
	}
	h.convs["history-00"].running = false
	h.convs["history-01"].Items = nil
	delete(tv.v.open, "history-02")
	h.pruneQuickChats()
	if len(h.quickChatHistory()) != 10 || h.convs["history-02"] != nil {
		t.Fatal("只留最近十則")
	}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "quickChat", "conversationId": normal, "paneId": "qc"})
	tv.wait("不把一般對話開進面板", func(m map[string]any) bool { return m["type"] == "conversationClosed" && m["conversationId"] == normal })
	tv.send(map[string]any{"cmd": "quickChatDelete", "all": true})
	tv.wait("清空歷史", func(m map[string]any) bool { return m["type"] == "quickChatHistory" })
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.quickChatHistory()) != 0 || h.convs[normal] == nil {
		t.Fatal("清空歷史不得影響一般對話")
	}
}

func TestCodexSummaryAndRuntimeDoNotStartDraft(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	id := tv.newCodexDraft()
	r := tv.control(id, "runtime", nil)
	if r["error"] != nil || r["result"].(map[string]any)["state"] != nil {
		t.Fatalf("%v", r)
	}
	r = tv.control(id, "summary", map[string]any{"summary": "invalid"})
	if r["error"] == nil {
		t.Fatal("不能接受不支援的摘要設定")
	}
	r = tv.control(id, "summary", map[string]any{"summary": "concise"})
	if r["error"] != nil {
		t.Fatal(r)
	}
	h.mu.Lock()
	p := codexOf(h.convs[id])
	h.mu.Unlock()
	if p != nil {
		t.Fatal("查看狀態及改下輪摘要不能啟動程序")
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)
	if call := lastCall(t, log, "turn/start"); call["summary"] != "concise" {
		t.Fatalf("下輪沒帶摘要：%v", call)
	}
	h.mu.Lock()
	h.convs[id].save(h)
	h.mu.Unlock()
	var meta ConvMeta
	if data, err := os.ReadFile(h.convDir(id) + "/meta.json"); err != nil || json.Unmarshal(data, &meta) != nil {
		t.Fatal("讀不到存檔")
	}
	if meta.CodexSummary != "concise" {
		t.Fatal("摘要設定沒有存下來")
	}
}

func TestCodexRuntimeUsesOnlyConfirmedMainThread(t *testing.T) {
	h := &Hub{}
	c := &Conv{}
	p := &codexProc{threadID: "main", turnID: "turn", runtime: codexRuntimeSettings(map[string]any{"model": "confirmed", "secret": "不可公開", "sandbox": map[string]any{"type": "readOnly"}}, nil)}
	if p.runtime["secret"] != nil || p.runtime["sandbox"] != "readOnly" {
		t.Fatal(p.runtime)
	}
	old := p.runtime
	h.observeCodexRuntime(c, p, "thread/settings/updated", map[string]any{"threadId": "child", "threadSettings": map[string]any{"model": "wrong"}})
	if p.runtime["model"] != "confirmed" {
		t.Fatal("不能把子代理設定當主對話")
	}
	h.observeCodexRuntime(c, p, "thread/settings/updated", map[string]any{"threadId": "main", "threadSettings": map[string]any{"model": "next"}})
	if p.runtime["model"] != "next" || old["model"] != "confirmed" || p.runtimeVersion == "" {
		t.Fatal(p.runtime)
	}
	h.observeCodexRuntime(c, p, "model/rerouted", map[string]any{"threadId": "main", "turnId": "wrong", "toModel": "other"})
	if p.runtime["reroute"] != nil {
		t.Fatal("不能套用舊輪次的重新導向")
	}
	h.observeCodexRuntime(c, p, "model/rerouted", map[string]any{"threadId": "main", "turnId": "turn", "toModel": "other"})
	if p.runtime["reroute"] == nil {
		t.Fatal("漏掉模型重新導向")
	}
	h.observeCodexRuntime(c, p, "turn/started", map[string]any{"threadId": "main"})
	if p.runtime["reroute"] != nil {
		t.Fatal("新一輪不能沿用上一輪重新導向")
	}
}
