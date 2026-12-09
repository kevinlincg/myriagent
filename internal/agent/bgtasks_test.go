package agent

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func init() { fakeCLIs["claudebg"] = fakeClaudeBG }

// fakeClaudeBG：背景工作的假 Claude。訊息文字決定劇本：
//   - 含「背景」：Bash（run_in_background）開了背景工作 bg1（task_started、background_tasks_changed），這一輪正常結束
//   - 含「前景」：Bash 開始（task_started is_backgrounded=false）後不結束，等 background_tasks 才移到背景
//
// control_request：get_task_output 回固定輸出、stop_task 回 task_notification stopped＋空清單、background_tasks 回 {backgrounded:true}
func fakeClaudeBG() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 64<<20)
	out := bufio.NewWriter(os.Stdout)
	emit(out, map[string]any{"type": "system", "subtype": "init", "session_id": "s", "permissionMode": "default"})
	changed := func(tasks ...any) {
		emit(out, map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": tasks})
	}
	bgTask := map[string]any{"task_id": "bg1", "tool_use_id": "tb1", "task_type": "local_bash"}
	notionAuthed, statusCalls := false, 0
	for in.Scan() {
		var msg map[string]any
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "control_request":
			req, _ := msg["request"].(map[string]any)
			id, _ := msg["request_id"].(string)
			resp := map[string]any{}
			switch req["subtype"] {
			case "get_task_output":
				if req["task_id"] == "bg1" {
					resp = map[string]any{"output": "line1\nline2\n", "total_bytes": 12, "truncated": false}
				}
			case "background_tasks":
				resp = map[string]any{"backgrounded": true}
			case "mcp_status":
				// MCP 儀表板：notion 要授權（授權後連上）、slow 第一次問是 pending（要再問一次）
				statusCalls++
				notion := "needs-auth"
				if notionAuthed {
					notion = "connected"
				}
				slow := "connected"
				if statusCalls == 1 {
					slow = "pending"
				}
				resp = map[string]any{"mcpServers": []any{
					map[string]any{"name": "github", "status": "connected", "scope": "user", "config": map[string]any{"type": "http"}, "tools": []any{1, 2, 3}},
					map[string]any{"name": "notion", "status": notion, "source": "claudeai"},
					map[string]any{"name": "slow", "status": slow, "scope": "dynamic", "source": "plugin"},
					map[string]any{"name": "broken", "status": "failed", "scope": "user", "error": "Connection closed\n  at x"},
				}}
			case "mcp_authenticate":
				notionAuthed = true
				resp = map[string]any{"authUrl": "https://example.com/auth?x=1", "requiresUserAction": true}
			case "mcp_reconnect":
				if req["serverName"] == "broken" {
					emit(out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": id, "error": "Connection closed"}})
					continue
				}
			}
			if req["subtype"] == "stop_task" && req["task_id"] == "nope" {
				emit(out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": id, "error": "no such task"}})
				continue
			}
			emit(out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": resp}})
			switch req["subtype"] {
			case "stop_task":
				emit(out, map[string]any{"type": "system", "subtype": "task_notification", "task_id": req["task_id"], "status": "stopped"})
				changed()
			case "background_tasks":
				// 前景的工具被移到背景：工具結果立刻回、這一輪接著做，工作改列在背景
				emit(out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tf1", "content": "在背景執行"}}}})
				changed(map[string]any{"task_id": "fg1", "tool_use_id": "tf1", "task_type": "local_bash"})
				streamText(out, "mf", "移到背景了")
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": false, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
			}
		case "user":
			m, _ := msg["message"].(map[string]any)
			content, _ := m["content"].([]any)
			text := ""
			for _, c := range content {
				cm, _ := c.(map[string]any)
				if t, ok := cm["text"].(string); ok {
					text += t
				}
			}
			switch {
			case strings.Contains(text, "背景"):
				emit(out, map[string]any{"type": "assistant", "message": map[string]any{"id": "m1", "content": []any{map[string]any{"type": "tool_use", "id": "tb1", "name": "Bash",
					"input": map[string]any{"command": "sleep 100 && npm test", "description": "等測試", "run_in_background": true}}}}})
				emit(out, map[string]any{"type": "system", "subtype": "task_started", "task_id": "bg1", "tool_use_id": "tb1", "is_backgrounded": true, "task_type": "local_bash"})
				changed(bgTask)
				emit(out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tb1", "content": "Command running in background"}}}})
				streamText(out, "m2", "已在背景執行")
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": false, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
			case strings.Contains(text, "前景"):
				emit(out, map[string]any{"type": "assistant", "message": map[string]any{"id": "m1", "content": []any{map[string]any{"type": "tool_use", "id": "tf1", "name": "Bash",
					"input": map[string]any{"command": "sleep 100"}}}}})
				emit(out, map[string]any{"type": "system", "subtype": "task_started", "task_id": "fg1", "tool_use_id": "tf1", "is_backgrounded": false, "task_type": "local_bash"})
			default:
				streamText(out, "m1", "收到")
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": false, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
			}
		}
	}
}

func bgHub(t *testing.T) (*Hub, *testView, string) {
	h, tv := newTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_CLI", "claudebg")
	id := tv.newDraft()
	return h, tv, id
}

// lastHeader：這個對話最近一則 header 訊息的標頭
func (tv *testView) lastHeader(id string) map[string]any {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	var hd map[string]any
	for _, m := range tv.msgs {
		if m["type"] == "header" && m["conversationId"] == id {
			hd, _ = m["header"].(map[string]any)
		}
		if m["type"] == "conversation" && m["conversationId"] == id {
			hd, _ = m["header"].(map[string]any)
		}
	}
	return hd
}

func (tv *testView) waitBackground(id string, ok func(bg map[string]any) bool, what string) map[string]any {
	tv.t.Helper()
	m := tv.wait(what, func(m map[string]any) bool {
		if m["conversationId"] != id {
			return false
		}
		hd, _ := m["header"].(map[string]any)
		if hd == nil || (m["type"] != "header" && m["type"] != "conversation") {
			return false
		}
		bg, _ := hd["background"].(map[string]any)
		return ok(bg)
	})
	return m["header"].(map[string]any)["background"].(map[string]any)
}

func TestBackgroundTaskHeaderDetailAndStop(t *testing.T) {
	_, tv, id := bgHub(t)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請開背景工作"})
	bg := tv.waitBackground(id, func(bg map[string]any) bool { return bg != nil }, "標頭出現 background")
	if bg["count"] != float64(1) {
		t.Fatalf("count：%v", bg["count"])
	}
	task := bg["tasks"].([]any)[0].(map[string]any)
	if task["tool"] != "執行指令" || task["title"] != "sleep 100 && npm test" || task["taskId"] != "bg1" || task["stopId"] != "bg1" {
		t.Fatalf("task：%v", task)
	}
	key := task["key"].(string)
	if want := bgTaskKey(bgTool{ToolName: "執行指令", Title: "sleep 100 && npm test"}); key != want {
		t.Fatalf("key %q != %q", key, want)
	}
	// 對話清單與帳戶卡：這一輪結束了、背景工作還在跑
	tv.wait("清單 background", func(m map[string]any) bool {
		if m["type"] != "conversations" && m["type"] != "list" {
			return false
		}
		return strings.Contains(toJSON(m), `"background":true`)
	})

	// 詳細：說明、指令全文、get_task_output 的輸出
	tv.send(map[string]any{"cmd": "taskDetail", "conversationId": id, "key": key, "requestId": "td1"})
	d := tv.wait("taskDetail", func(m map[string]any) bool { return m["type"] == "taskDetail" && m["requestId"] == "td1" })
	if d["error"] != nil || d["agentNote"] != "等測試" || d["content"] != "sleep 100 && npm test" || d["contentLabel"] != "指令" ||
		d["output"] != "line1\nline2\n" || d["totalBytes"] != float64(12) || d["truncated"] != false || d["explain"] != "執行測試，跑完會得到通過或失敗的結果，代理會接著看結果。" {
		t.Fatalf("taskDetail：%v", d)
	}
	// 不是目前回報的背景工作
	tv.send(map[string]any{"cmd": "taskDetail", "conversationId": id, "key": "tdeadbeef", "requestId": "td2"})
	d = tv.wait("taskDetail 已結束", func(m map[string]any) bool { return m["type"] == "taskDetail" && m["requestId"] == "td2" })
	if d["error"] != "這個背景工作已經結束了" || d["output"] != nil {
		t.Fatalf("stale：%v", d)
	}

	// 停止這一個：對話加提示、標頭的 background 消失
	tv.send(map[string]any{"cmd": "taskStop", "conversationId": id, "stopId": "bg1"})
	tv.wait("停止提示", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["kind"] == "Notice" && it["noticeKind"] == "backgroundTask" && strings.Contains(it["html"].(string), "已強制停止背景工作：執行指令：sleep 100 &amp;&amp; npm test（代理不會自動接著處理）。")
	})
	tv.wait("background 清掉", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "header" && m["conversationId"] == id && hd != nil && hd["background"] == nil && hd["running"] == false
	})
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestTaskStopUnknownAndAll(t *testing.T) {
	_, tv, id := bgHub(t)
	// 沒有背景工作：只提示
	tv.send(map[string]any{"cmd": "taskStop", "conversationId": id, "stopId": "bg1"})
	// 草稿沒有程序也沒有背景工作；開一輪再試
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請開背景工作"})
	tv.waitBackground(id, func(bg map[string]any) bool { return bg != nil }, "background")
	tv.send(map[string]any{"cmd": "taskStop", "conversationId": id, "stopId": "zzz"})
	tv.wait("已結束提示", func(m map[string]any) bool {
		return m["type"] == "toast" && m["text"] == "這個背景工作已經結束了"
	})
	// 不帶 stopId＝全部
	tv.send(map[string]any{"cmd": "taskStop", "conversationId": id})
	tv.wait("全部停止提示", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["noticeKind"] == "backgroundTask" && strings.Contains(it["html"].(string), "已強制停止背景工作：執行指令")
	})
}

func TestMoveForegroundToBackground(t *testing.T) {
	_, tv, id := bgHub(t)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "前景指令"})
	tv.wait("canBackground", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["conversationId"] == id && hd != nil && hd["canBackground"] == true
	})
	tv.send(map[string]any{"cmd": "backgroundTasks", "conversationId": id})
	bg := tv.waitBackground(id, func(bg map[string]any) bool { return bg != nil }, "移到背景後出現 background")
	if bg["count"] != float64(1) {
		t.Fatalf("count：%v", bg["count"])
	}
	// 這一輪結束後前景登記作廢：不再有 canBackground
	tv.wait("canBackground 收掉", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "header" && m["conversationId"] == id && hd != nil && hd["canBackground"] == nil && hd["running"] == false
	})
	// 沒有前景工作時再按：提示
	tv.send(map[string]any{"cmd": "backgroundTasks", "conversationId": id})
	tv.wait("沒有可移的", func(m map[string]any) bool {
		return m["type"] == "toast" && m["text"] == "目前沒有可以移到背景的指令或子代理"
	})
}
