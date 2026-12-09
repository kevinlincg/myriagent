package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const importSID = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"

func importTranscript(cwd string) string {
	l := []string{
		`{"type":"custom-title","customTitle":"我命名的標題"}`,
		`{"type":"user","sessionId":"` + importSID + `","cwd":"` + cwd + `","timestamp":"2026-12-01T10:00:00.000Z","message":{"role":"user","content":"請幫我整理報表"}}`,
		`{"type":"user","isMeta":true,"message":{"role":"user","content":"meta 不收"}}`,
		`{"type":"user","timestamp":"2026-12-01T10:00:01.000Z","message":{"role":"user","content":"<system-reminder>x</system-reminder>"}}`,
		`{"type":"assistant","timestamp":"2026-12-01T10:00:05.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"想一下"},{"type":"text","text":"好的，我先看檔案"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"ls -la"}}]}}`,
		`{"type":"user","timestamp":"2026-12-01T10:00:06.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":[{"type":"text","text":"a.txt"}],"is_error":true}]}}`,
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"子代理不收"}}`,
		`{"type":"user","timestamp":"2026-12-01T10:01:00.000Z","message":{"role":"user","content":"<command-name>/review</command-name><command-args>main</command-args>"}}`,
		`{"type":"user","message":{"role":"user","content":"<command-name>/clear</command-name>"}}`,
		`壞掉的一行`,
	}
	return strings.Join(l, "\n") + "\n"
}

func TestParseClaudeJSONL(t *testing.T) {
	d := parseClaudeJSONL("fallback", strings.Split(importTranscript("/tmp"), "\n"), 1)
	if d == nil || d.Title != "我命名的標題" || d.WorkingDirectory != "/tmp" || d.SessionID != "fallback" {
		t.Fatalf("%+v", d)
	}
	var kinds []string
	for _, it := range d.Items {
		kinds = append(kinds, it.Kind)
	}
	if strings.Join(kinds, ",") != "User,Thinking,Assistant,Tool,User" {
		t.Fatalf("項目：%v", kinds)
	}
	tool := d.Items[3]
	if tool.Status != "Failed" || tool.Output != "a.txt" || tool.ToolName != "執行指令" || tool.Title != "ls -la" {
		t.Fatalf("工具：%+v", tool)
	}
	if d.Items[4].Text != "/review main" {
		t.Fatalf("斜線指令：%q", d.Items[4].Text)
	}
	if d.CreatedAt != 1796119200000 || d.UpdatedAt < d.CreatedAt {
		t.Fatalf("時間：%d %d", d.CreatedAt, d.UpdatedAt)
	}
	// 沒有標題：用第一則使用者訊息；沒有訊息：nil
	d = parseClaudeJSONL("s", []string{`{"type":"user","message":{"content":"第一行\n第二行"}}`}, 5)
	if d == nil || d.Title != "第一行" || d.CreatedAt != 5 {
		t.Fatalf("%+v", d)
	}
	if parseClaudeJSONL("s", []string{`{"type":"user","message":{"content":"<local-command-stdout>x</local-command-stdout>"}}`}, 5) != nil {
		t.Fatal("沒有訊息要回 nil")
	}
}

func TestReadLinesSharedHeadAndTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.jsonl")
	var sb strings.Builder
	for i := 0; i < 200; i++ {
		sb.WriteString(`{"n":` + itoa(i) + `,"pad":"xxxxxxxxxxxxxxxxxxxx"}` + "\n")
	}
	os.WriteFile(p, []byte(sb.String()), 0o644)
	if all := readLinesShared(p, 100000, 100000); len(all) != 200 {
		t.Fatalf("小檔全讀：%d", len(all))
	}
	lines := readLinesShared(p, 300, 300)
	if len(lines) == 0 || len(lines) >= 200 {
		t.Fatalf("大檔只讀頭尾：%d", len(lines))
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, "{") || !strings.HasSuffix(l, "}") {
			t.Fatalf("半行要丟掉：%q", l)
		}
	}
}

func TestListAndImportExternalConversation(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	work := t.TempDir()
	h.mu.Lock()
	a := h.accounts[0]
	dir := a.claudeConfigDir()
	h.mu.Unlock()
	proj := filepath.Join(dir, "projects", "-some-proj")
	os.MkdirAll(proj, 0o755)
	os.WriteFile(filepath.Join(proj, importSID+".jsonl"), []byte(importTranscript(work)), 0o644)
	os.WriteFile(filepath.Join(proj, "agent-sub.jsonl"), []byte(importTranscript(work)), 0o644) // 子代理的不列

	tv.send(map[string]any{"cmd": "listExternalConversations", "requestId": "imp-1"})
	m := tv.wait("清單", func(m map[string]any) bool { return m["type"] == "externalConversations" && m["requestId"] == "imp-1" })
	items := m["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("清單：%v", items)
	}
	it := items[0].(map[string]any)
	if it["sessionId"] != importSID || it["title"] != "我命名的標題" || it["provider"] != "Claude" || it["workingDirectory"] != work || it["messageCount"] != float64(3) || it["accountId"] != a.ID {
		t.Fatalf("項目：%v", it)
	}

	// 沒有在快取裡的鍵
	tv.send(map[string]any{"cmd": "importExternalConversation", "sourceKey": "nope"})
	tv.wait("找不到", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "找不到這筆外部對話")
	})

	tv.send(map[string]any{"cmd": "importExternalConversation", "sourceKey": it["sourceKey"], "paneId": "pp"})
	conv := tv.wait("匯入", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "pp" })
	id := conv["conversationId"].(string)
	tv.wait("focus", func(m map[string]any) bool { return m["type"] == "focusConversation" && m["conversationId"] == id })
	tv.wait("成功", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "已匯入對話「我命名的標題」")
	})
	h.mu.Lock()
	meta := h.convs[id].Meta
	n := len(h.convs[id].Items)
	h.mu.Unlock()
	if meta.SessionID != importSID || !meta.SessionStarted || meta.WorkingDirectory != work || meta.IsDraft || n != 5 {
		t.Fatalf("meta：%+v、%d 個項目", meta, n)
	}

	// 再列一次：已匯入的不再出現
	tv.send(map[string]any{"cmd": "listExternalConversations", "requestId": "imp-2"})
	m = tv.wait("清單 2", func(m map[string]any) bool { return m["type"] == "externalConversations" && m["requestId"] == "imp-2" })
	if len(m["items"].([]any)) != 0 {
		t.Fatalf("已匯入的不該再列：%v", m["items"])
	}
}

func TestImportExistingOpensOriginal(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	h.mu.Lock()
	dir := h.accounts[0].claudeConfigDir()
	h.mu.Unlock()
	proj := filepath.Join(dir, "projects", "-p")
	os.MkdirAll(proj, 0o755)
	os.WriteFile(filepath.Join(proj, importSID+".jsonl"), []byte(importTranscript("/nonexistent-dir")), 0o644)
	tv.send(map[string]any{"cmd": "listExternalConversations", "requestId": "r"})
	m := tv.wait("清單", func(m map[string]any) bool { return m["type"] == "externalConversations" })
	key := m["items"].([]any)[0].(map[string]any)["sourceKey"]
	// 清單產生之後，同一個 session 已經被別的路徑建成對話（競態）：直接開啟原對話
	id := tv.newDraft()
	h.mu.Lock()
	h.convs[id].Meta.IsDraft = false
	h.convs[id].Meta.SessionID = strings.ToUpper(importSID)
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "importExternalConversation", "sourceKey": key})
	tv.wait("已在清單中", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "已在清單中")
	})
	tv.wait("focus 原對話", func(m map[string]any) bool { return m["type"] == "focusConversation" && m["conversationId"] == id })
	h.mu.Lock()
	count := len(h.convs)
	h.mu.Unlock()
	if count != 1 {
		t.Fatalf("不該多出新對話：%d", count)
	}
}
