package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 測試一律用暫存資料夾（HOME 由 newTestHub 換成暫存），不讀真正的 ~/.codex、~/.grok、~/.gemini

const (
	codexRolloutID = "44444444-4444-4444-8444-44444444dddd"
	agyConvID      = "a9f00001-0000-4000-8000-000000000001"
	agySubID       = "b9f00002-0000-4000-8000-000000000002"
)

func linesOf(l ...string) string { return strings.Join(l, "\n") + "\n" }

func codexRollout(cwd string) string {
	return linesOf(
		`{"timestamp":"2026-12-01T10:00:00Z","type":"session_meta","payload":{"id":"`+codexRolloutID+`","cwd":"`+cwd+`"}}`,
		`{"timestamp":"2026-12-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>x</environment_context>"},{"type":"input_text","text":"幫我看 main.go"}]}}`,
		`{"timestamp":"2026-12-01T10:00:02Z","type":"response_item","payload":{"type":"reasoning","summary":[{"text":"先讀檔"}]}}`,
		`{"timestamp":"2026-12-01T10:00:03Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"cat main.go\"}"}}`,
		`{"timestamp":"2026-12-01T10:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"package main"}}`,
		`{"timestamp":"2026-12-01T10:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"看完了"}]}}`,
		`{"timestamp":"2026-12-01T10:00:06Z","type":"event_msg","payload":{"type":"agent_message","message":"事件版不收（已有 response_item）"}}`,
	)
}

func TestParseCodexRollout(t *testing.T) {
	d := parseCodexRollout("fallback", strings.Split(codexRollout("/tmp"), "\n"), 1, "")
	if d == nil || d.SessionID != codexRolloutID || d.WorkingDirectory != "/tmp" || d.Title != "幫我看 main.go" {
		t.Fatalf("%+v", d)
	}
	var kinds []string
	for _, it := range d.Items {
		kinds = append(kinds, it.Kind)
	}
	if strings.Join(kinds, ",") != "User,Thinking,Tool,Assistant" {
		t.Fatalf("項目：%v", kinds)
	}
	if tool := d.Items[2]; tool.ToolName != "執行指令" || tool.Title != "cat main.go" || tool.Output != "package main" {
		t.Fatalf("工具：%+v", tool)
	}
	// 沒有 response_item 時用事件訊息
	ev := parseCodexRollout("x", []string{`{"type":"event_msg","payload":{"type":"user_message","message":"嗨"}}`}, 5, "索引標題")
	if ev == nil || ev.Title != "索引標題" || len(ev.Items) != 1 {
		t.Fatalf("事件：%+v", ev)
	}
	// 子代理的 rollout 不收
	sub := `{"type":"session_meta","payload":{"id":"s","source":{"subagent":{}}}}`
	if parseCodexRollout("x", []string{sub, `{"type":"event_msg","payload":{"type":"user_message","message":"嗨"}}`}, 5, "") != nil {
		t.Fatal("子代理要排除")
	}
	if codexThreadIDFromFileName("rollout-2026-12-01T10-00-00-"+codexRolloutID+".jsonl") != codexRolloutID || codexThreadIDFromFileName("x.jsonl") != "" {
		t.Fatal("檔名取 threadId")
	}
}

func accountOf(h *Hub, provider string) *Account {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.accounts {
		if a.Provider == provider {
			return a
		}
	}
	return nil
}

func listExternal(t *testing.T, tv *testView, reqID string) []any {
	t.Helper()
	tv.send(map[string]any{"cmd": "listExternalConversations", "requestId": reqID})
	m := tv.wait("清單 "+reqID, func(m map[string]any) bool { return m["type"] == "externalConversations" && m["requestId"] == reqID })
	items, _ := m["items"].([]any)
	return items
}

func importAndWait(t *testing.T, tv *testView, key any, pane string) string {
	t.Helper()
	tv.send(map[string]any{"cmd": "importExternalConversation", "sourceKey": key, "paneId": pane})
	conv := tv.wait("匯入 "+pane, func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == pane })
	return conv["conversationId"].(string)
}

// Codex：沒有 CLI 時退回掃描 rollout（含 session_index 的標題），子代理 rollout 不列；匯入後以原 thread 續接
func TestImportCodexRolloutFallback(t *testing.T) {
	h, tv := newTestHub(t)
	a := accountOf(h, "Codex")
	if a == nil {
		t.Skip("沒有 Codex 帳戶")
	}
	h.mu.Lock()
	dir := a.resolveConfigDir()
	h.mu.Unlock()
	work := t.TempDir()
	day := filepath.Join(dir, "sessions", "2026", "12", "01")
	os.MkdirAll(day, 0o755)
	os.WriteFile(filepath.Join(day, "rollout-2026-12-01T10-00-00-"+codexRolloutID+".jsonl"), []byte(codexRollout(work)), 0o644)
	os.WriteFile(filepath.Join(day, "rollout-2026-12-01T11-00-00-55555555-5555-4555-8555-555555555555.jsonl"),
		[]byte(`{"type":"session_meta","payload":{"id":"55555555-5555-4555-8555-555555555555","parent_thread_id":"x"}}`+"\n"+`{"type":"event_msg","payload":{"type":"user_message","message":"子代理"}}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "session_index.jsonl"), []byte(`{"id":"`+codexRolloutID+`","thread_name":"我改的名字"}`+"\n"), 0o644)

	items := listExternal(t, tv, "cx-1")
	if len(items) != 1 {
		t.Fatalf("清單：%v", items)
	}
	it := items[0].(map[string]any)
	if it["provider"] != "Codex" || it["sessionId"] != codexRolloutID || it["title"] != "我改的名字" || it["workingDirectory"] != work || it["messageCount"] != float64(2) {
		t.Fatalf("項目：%v", it)
	}
	id := importAndWait(t, tv, it["sourceKey"], "px")
	h.mu.Lock()
	meta, n := h.convs[id].Meta, len(h.convs[id].Items)
	h.mu.Unlock()
	if meta.Provider != "Codex" || meta.SessionID != codexRolloutID || !meta.SessionStarted || meta.Title != "我改的名字" || meta.AccountID != a.ID || n != 4 {
		t.Fatalf("meta：%+v、%d 個項目", meta, n)
	}
	if items := listExternal(t, tv, "cx-2"); len(items) != 0 {
		t.Fatalf("已匯入的不再列：%v", items)
	}
}

// Codex：有 CLI 時用 app-server 的 thread/list 與 thread/items/list（假 CLI）；子代理與非 UUID 的不列
func TestImportCodexThreadAPI(t *testing.T) {
	h, tv, _ := newCodexTestHub(t)
	items := listExternal(t, tv, "ct-1")
	if len(items) != 1 {
		t.Fatalf("清單：%v", items)
	}
	it := items[0].(map[string]any)
	if it["sessionId"] != histPaginated || it["title"] != "歷史對話" || it["updatedAt"] != float64(1700000100000) || it["messageCount"] != float64(0) {
		t.Fatalf("項目：%v", it)
	}
	id := importAndWait(t, tv, it["sourceKey"], "pt")
	h.mu.Lock()
	c := h.convs[id]
	meta, kinds := c.Meta, []string{}
	for _, x := range c.Items {
		kinds = append(kinds, x.Kind)
	}
	h.mu.Unlock()
	if meta.SessionID != histPaginated || !meta.SessionStarted || meta.CreatedAt != 1700000000000 || meta.UpdatedAt != 1700000100000 {
		t.Fatalf("meta：%+v", meta)
	}
	// t1 的 5 個項目（空白 agentMessage 略過）＋ t2 的使用者與代理
	if got := strings.Join(kinds, ","); got != "User,Assistant,Tool,Tool,Tool,User,Assistant" {
		t.Fatalf("項目：%s", got)
	}
	if cmd := c.Items[2]; cmd.ToolKind != "bash" || cmd.Title != "ls" || cmd.Output != "a\n" {
		t.Fatalf("指令：%+v", cmd)
	}
	// 另一個帳戶的同一個 thread 不算已匯入（Codex 的 thread 屬於帳戶）
	if externalSessionKey("Codex", "a1", "X") == externalSessionKey("Codex", "a2", "x") || externalSessionKey("Grok", "a1", "X") != externalSessionKey("Grok", "a2", "x") {
		t.Fatal("去重鍵：Codex 帶帳戶、其他不帶")
	}
}

// 沒有 CLI 路徑時 Codex 的 thread 候選匯入要回清楚的錯誤，不是「檔案被移除」
func TestImportCodexThreadNeedsCLI(t *testing.T) {
	data, err := loadExternal(externalCandidate{Provider: "Codex", CodexHome: t.TempDir(), SessionID: histPaginated}, "", t.TempDir())
	if data != nil || err == nil || !strings.Contains(err.Error(), "請先安裝 Codex CLI") {
		t.Fatalf("%v %v", data, err)
	}
}

func agyTranscript(cwd string) string {
	return linesOf(
		`{"step_index":0,"type":"USER_INPUT","source":"USER","created_at":"2026-12-02T01:00:00Z","content":"<USER_REQUEST>\n請建立 a.txt\n</USER_REQUEST>\nCommand Working Directory: `+cwd+`"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-02T01:00:05Z","thinking":"想想","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"`+cwd+`/a.txt","Content":"hello\nworld"}},{"name":"run_command","args":{"CommandLine":"ls"}}],"content":"完成了"}`,
		`{"step_index":2,"type":"USER_INPUT","source":"SYSTEM","content":"系統訊息不收"}`,
	)
}

func TestParseAgyTranscript(t *testing.T) {
	d := parseAgyTranscript(agyConvID, strings.Split(agyTranscript("/tmp"), "\n"), 1)
	if d == nil || d.WorkingDirectory != "/tmp" || d.Title != "請建立 a.txt" || d.SessionID != agyConvID {
		t.Fatalf("%+v", d)
	}
	var kinds []string
	for _, it := range d.Items {
		kinds = append(kinds, it.Kind)
	}
	if strings.Join(kinds, ",") != "User,Thinking,Tool,Tool,Assistant" {
		t.Fatalf("項目：%v", kinds)
	}
	w := d.Items[2]
	if w.ToolName != "寫入檔案" || w.FilePath != "/tmp/a.txt" || w.DiffStats == nil || w.DiffStats.Add != 2 || strings.Contains(w.Detail, "hello") {
		t.Fatalf("寫檔：%+v", w)
	}
	if c := d.Items[3]; c.ToolKind != "bash" || c.Title != "ls" {
		t.Fatalf("指令：%+v", c)
	}
	// 子代理提醒的逐字稿與沒有使用者訊息的不收
	if parseAgyTranscript("s", []string{`{"step_index":0,"type":"SYSTEM_PROMPT","content":"<subagent_reminder>x"}`}, 1) != nil {
		t.Fatal("子代理要排除")
	}
	if parseAgyTranscript("s", []string{`{"step_index":1,"type":"PLANNER_RESPONSE","content":"只有代理"}`}, 1) != nil {
		t.Fatal("沒有使用者訊息要回 nil")
	}
	// compact 版把參數值再編碼一次
	if got := agyUnwrapArgs(map[string]any{"a": `"x"`, "b": `{"k":1}`, "c": "true", "d": "plain"}); got["a"] != "x" || got["c"] != true || got["d"] != "plain" {
		t.Fatalf("%v", got)
	}
}

func TestImportAntigravityScan(t *testing.T) {
	h, tv := newTestHub(t)
	a := accountOf(h, "Antigravity")
	if a == nil {
		t.Skip("沒有 Antigravity 帳戶")
	}
	h.mu.Lock()
	dir := a.resolveConfigDir()
	h.mu.Unlock()
	work := t.TempDir()
	write := func(id, body string) {
		p := filepath.Join(dir, "brain", id, ".system_generated", "logs")
		os.MkdirAll(p, 0o755)
		os.WriteFile(filepath.Join(p, "transcript_full.jsonl"), []byte(body), 0o644)
	}
	// 主對話呼叫 invoke_subagent，子代理的對話 id 要從主清單排除
	main := agyTranscript(work) + `{"step_index":3,"type":"PLANNER_RESPONSE","tool_calls":[{"name":"invoke_subagent","args":{}}]}` + "\n" +
		`{"step_index":4,"type":"TOOL","content":"{\"conversation_id\":\"` + agySubID + `\",\"spawnStepIndex\":3}"}` + "\n"
	write(agyConvID, main)
	write(agySubID, agyTranscript(work))
	items := listExternal(t, tv, "ag-1")
	if len(items) != 1 {
		t.Fatalf("清單：%v", items)
	}
	it := items[0].(map[string]any)
	if it["provider"] != "Antigravity" || it["sessionId"] != agyConvID || it["workingDirectory"] != work {
		t.Fatalf("項目：%v", it)
	}
	id := importAndWait(t, tv, it["sourceKey"], "pa")
	h.mu.Lock()
	meta := h.convs[id].Meta
	h.mu.Unlock()
	if meta.Provider != "Antigravity" || meta.SessionID != agyConvID || !meta.SessionStarted || meta.WorkingDirectory != work {
		t.Fatalf("meta：%+v", meta)
	}
}

func TestParseGrokFileAndSidecar(t *testing.T) {
	chat := linesOf(
		`{"role":"user","content":"你好","timestamp":"2026-12-03T00:00:00Z"}`,
		`{"role":"assistant","summary":"想想","content":"嗨","tool_calls":[{"id":"t1","function":{"name":"run_terminal_command","arguments":"{\"command\":\"pwd\"}"}}],"timestamp":"2026-12-03T00:00:02Z"}`,
		`{"role":"tool","tool_call_id":"t1","content":"/w"}`,
	)
	sc := grokSidecar{SessionID: "sess-1", WorkingDirectory: "/tmp", Title: "側車標題", UpdatedAt: 1796000000000}
	d := parseGrokFile("sess-1", strings.Split(chat, "\n"), 1, sc)
	if d == nil || d.Title != "側車標題" || d.WorkingDirectory != "/tmp" || len(d.Items) != 4 {
		t.Fatalf("%+v", d)
	}
	if tool := d.Items[2]; tool.Kind != "Tool" || tool.Output != "/w" || tool.ToolName != "run_terminal_command" {
		t.Fatalf("工具：%+v", d.Items)
	}
	// 舊式單檔
	single := `{"sessionId":"old-1","title":"舊對話","cwd":"/tmp","messages":[{"role":"user","content":"問"},{"role":"assistant","content":"答"}]}`
	o := parseGrokFile("x", []string{single}, 7, grokSidecar{})
	if o == nil || o.SessionID != "old-1" || o.Title != "舊對話" || len(o.Items) != 2 {
		t.Fatalf("%+v", o)
	}
	cwd, title, upd := parseGrokSidecarMetadata(`{"working_directory":"/a b"}`, `{"generated_title":"T","updated_at":"2026-12-03T00:00:00Z"}`, "")
	if cwd != "/a b" || title != "T" || upd != 1796256000000 {
		t.Fatalf("%q %q %d", cwd, title, upd)
	}
	// 沒有 prompt_context：由 URL 編碼的資料夾名稱還原
	if cwd, _, _ := parseGrokSidecarMetadata("", "", "%2Ftmp%2Fmy%20proj"); cwd != "/tmp/my proj" {
		t.Fatalf("%q", cwd)
	}
}

func TestImportGrokScan(t *testing.T) {
	h, tv := newTestHub(t)
	a := accountOf(h, "Grok")
	if a == nil {
		t.Skip("沒有 Grok 帳戶")
	}
	h.mu.Lock()
	dir := a.resolveConfigDir()
	h.mu.Unlock()
	work := t.TempDir()
	sess := filepath.Join(dir, "sessions", "%2Ftmp%2Fx", "grok-sess-9")
	os.MkdirAll(sess, 0o755)
	os.WriteFile(filepath.Join(sess, "chat_history.jsonl"), []byte(linesOf(`{"role":"user","content":"嗨 grok"}`, `{"role":"assistant","content":"哈囉"}`)), 0o644)
	os.WriteFile(filepath.Join(sess, "prompt_context.json"), []byte(`{"working_directory":"`+work+`"}`), 0o644)
	os.WriteFile(filepath.Join(sess, "summary.json"), []byte(`{"generated_title":"Grok 標題"}`), 0o644)
	os.WriteFile(filepath.Join(sess, "state.json"), []byte(`{"messages":[{"role":"user","content":"不該被當成對話"}]}`), 0o644)
	items := listExternal(t, tv, "gk-1")
	if len(items) != 1 {
		t.Fatalf("清單：%v", items)
	}
	it := items[0].(map[string]any)
	if it["provider"] != "Grok" || it["sessionId"] != "grok-sess-9" || it["title"] != "Grok 標題" || it["workingDirectory"] != work {
		t.Fatalf("項目：%v", it)
	}
	id := importAndWait(t, tv, it["sourceKey"], "pg")
	h.mu.Lock()
	meta, n := h.convs[id].Meta, len(h.convs[id].Items)
	h.mu.Unlock()
	if meta.Provider != "Grok" || meta.SessionID != "grok-sess-9" || !meta.SessionStarted || n != 2 {
		t.Fatalf("meta：%+v、%d", meta, n)
	}
}
