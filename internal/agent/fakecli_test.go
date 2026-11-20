package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 測試用的假 CLI：測試執行檔本身在 MYRIAGENT_FAKE_CLI 有值時改當成那一家的 CLI（照它的 stdin／stdout 協定回應），
// 中樞照常以子程序啟動它。這樣不用真的帳戶與網路，也能在 CI 跑完整的流程。
func TestMain(m *testing.M) {
	switch name := os.Getenv("MYRIAGENT_FAKE_CLI"); name {
	case "claude":
		fakeClaude()
		os.Exit(0)
	default:
		if f := fakeCLIs[name]; f != nil {
			f()
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// fakeCLIs：其他代理的假 CLI（各自的測試檔在 init 裡登記）
var fakeCLIs = map[string]func(){}

func emit(w *bufio.Writer, v any) {
	b, _ := json.Marshal(v)
	w.Write(b)
	w.WriteByte('\n')
	w.Flush()
}

// fakeClaudeState：假 claude 的狀態（一個程序一份）
type fakeClaudeState struct {
	out     *bufio.Writer
	in      chan map[string]any
	turn    int
	waiting map[string]string // control request id → 劇本
	args    string
	// 這個程序的 modelUsage 累計（result 帶）
	usage map[string]int64
	// 逐字稿（照 CLI 的位置：<設定資料夾>/projects/<工作資料夾>/<session id>.jsonl）與最後一筆的 uuid
	sessionID, transcript, last string
}

var reNonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// openTranscript：決定這個程序的 session 與逐字稿；--resume-session-at／--fork-session 分支時複製到新的 session
func (st *fakeClaudeState) openTranscript() {
	args := os.Args[1:]
	cfg := os.Getenv("CLAUDE_CONFIG_DIR")
	if cfg == "" {
		home, _ := os.UserHomeDir()
		cfg = filepath.Join(home, ".claude")
	}
	wd, _ := os.Getwd()
	dir := filepath.Join(cfg, "projects", reNonAlnum.ReplaceAllString(wd, "-"))
	_ = os.MkdirAll(dir, 0o755)
	resume := argAfter(args, "--resume")
	sid := argAfter(args, "--session-id")
	var src string
	switch {
	case strings.HasSuffix(resume, ".jsonl"):
		src = resume
	case resume != "":
		src = filepath.Join(dir, resume+".jsonl")
		if sid == "" {
			sid = resume
		}
	}
	at := argAfter(args, "--resume-session-at")
	if at != "" && argAfter(args, "--session-id") == "" {
		sid = fmt.Sprintf("fork-%d", time.Now().UnixNano())
	}
	st.sessionID = sid
	st.transcript = filepath.Join(dir, sid+".jsonl")
	if src != "" && src != st.transcript {
		// 分支：複製來源到分支點為止
		b, _ := os.ReadFile(src)
		var keep []string
		for _, line := range strings.Split(string(b), "\n") {
			if line == "" {
				continue
			}
			keep = append(keep, line)
			var m map[string]any
			_ = json.Unmarshal([]byte(line), &m)
			if u, _ := m["uuid"].(string); u != "" {
				st.last = u
			}
			if at != "" && m["uuid"] == at {
				break
			}
		}
		_ = os.WriteFile(st.transcript, []byte(strings.Join(keep, "\n")+"\n"), 0o600)
	} else if b, err := os.ReadFile(st.transcript); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				if u, _ := m["uuid"].(string); u != "" {
					st.last = u
				}
			}
		}
	}
}

func (st *fakeClaudeState) record(v map[string]any) {
	if u, _ := v["uuid"].(string); u != "" {
		if st.last != "" {
			v["parentUuid"] = st.last
		} else {
			v["parentUuid"] = nil
		}
		st.last = u
	}
	b, _ := json.Marshal(v)
	f, err := os.OpenFile(st.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		f.Write(append(b, '\n'))
		f.Close()
	}
}

// fakeClaude：照 claude -p 的 stream-json 回應（2.1.329 實測的形狀：command_lifecycle、回送的使用者訊息、result 的 user_message_uuid）。
// 訊息文字決定劇本：
//   - 含「工具」：先要求核准一個 Bash 指令，核准後回工具結果
//   - 含「提問」：AskUserQuestion，收到答案後把答案說出來
//   - 含「慢」：串流一段文字後不結束，等停止（interrupt）或插入的訊息（沒有工具邊界：先以這一則的 result 結束，再以插入的那則開下一輪）；
//     含「很慢」時停止要 500ms 才生效
//   - 含「長工具」：執行一個前景指令，指令執行中插入的訊息併進同一輪（只有一個 result）；指令在收到 stdin 的下一行之後 300ms 才結束
//   - 含「背景」：以 run_in_background 開一個背景指令（bg1）；含「背景完成」時 300ms 後背景指令完成，CLI 自己開一輪
//   - 含「子代理」：Agent 工具，子代理的過程與用量（task_progress、task_notification）
//   - 含「失敗」：這一輪以錯誤結束
//   - 其他：串流一段文字回覆（有圖片時說幾張）
func fakeClaude() {
	if strings.Contains(strings.Join(os.Args[1:], " "), "--output-format json") {
		// claude -p --output-format json（自動重新命名）：節錄從 stdin 讀，回一個標題
		b, _ := io.ReadAll(os.Stdin)
		title := "「修正登入頁的錯誤」。"
		if strings.Contains(string(b), "標題壞掉") {
			fmt.Println(`{"type":"result","is_error":true,"result":"模型掛了"}`)
			os.Exit(1)
		}
		out, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": title})
		fmt.Println(string(out))
		return
	}
	st := &fakeClaudeState{out: bufio.NewWriter(os.Stdout), in: make(chan map[string]any, 100), waiting: map[string]string{}, args: strings.Join(os.Args[1:], " "), usage: map[string]int64{}}
	go func() {
		in := bufio.NewScanner(os.Stdin)
		in.Buffer(make([]byte, 1<<20), 64<<20)
		for in.Scan() {
			var msg map[string]any
			if json.Unmarshal(in.Bytes(), &msg) == nil {
				st.in <- msg
			}
		}
		close(st.in)
	}()
	st.openTranscript()
	// 續接不到（逐字稿不見了）：同 CLI，印錯誤後結束
	if r := argAfter(os.Args[1:], "--resume"); r != "" && !strings.HasSuffix(r, ".jsonl") {
		if _, err := os.Stat(st.transcript); err != nil && argAfter(os.Args[1:], "--resume-session-at") == "" {
			fmt.Fprintf(os.Stderr, "No conversation found with session ID: %s\n", r)
			os.Exit(1)
		}
	}
	// 同真的 CLI：init 回報啟動時的 --permission-mode
	mode := "default"
	if m := argAfter(os.Args[1:], "--permission-mode"); m != "" {
		mode = m
	}
	emit(st.out, map[string]any{"type": "system", "subtype": "init", "session_id": st.sessionID, "permissionMode": mode, "args": st.args})
	for msg := range st.in {
		st.handle(msg)
	}
}

// handle 處理一行（閒置時）
func (st *fakeClaudeState) handle(msg map[string]any) {
	switch msg["type"] {
	case "control_request":
		st.control(msg)
	case "control_response":
		st.cardResponse(msg)
	case "user":
		st.userTurn(msg)
	}
}

func (st *fakeClaudeState) ok(id string, resp map[string]any) {
	emit(st.out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": resp}})
}

// control 回應 app 的控制請求；回 true＝這是 interrupt
func (st *fakeClaudeState) control(msg map[string]any) bool {
	req, _ := msg["request"].(map[string]any)
	id, _ := msg["request_id"].(string)
	switch req["subtype"] {
	case "initialize":
		st.ok(id, map[string]any{
			"commands":                []any{map[string]any{"name": "compact", "description": "壓縮對話", "argumentHint": ""}},
			"models":                  []any{map[string]any{"value": "default", "displayName": "預設"}, map[string]any{"value": "opus", "displayName": "Opus", "supportedEffortLevels": []any{"low", "high"}}},
			"account":                 map[string]any{"email": "fake@example.com", "subscriptionType": "max"},
			"agents":                  []any{map[string]any{"name": "reviewer", "description": "審查程式碼"}},
			"output_style":            "default",
			"available_output_styles": []any{"default", "Explanatory"},
		})
	case "interrupt":
		st.ok(id, map[string]any{})
		return true
	case "get_context_usage":
		st.ok(id, map[string]any{"rawMaxTokens": 200000, "maxTokens": 200000, "autoCompactThreshold": 160000, "isAutoCompactEnabled": true, "coldResumeQuota": map[string]any{"percentPerMillionTokens": 0.9, "minPercent": 5}})
	case "get_task_output":
		if req["task_id"] == "bg1" {
			st.ok(id, map[string]any{"output": "第一行\n第二行\n", "total_bytes": 20, "truncated": false})
		} else {
			emit(st.out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": id, "error": "no such task"}})
		}
	case "stop_task":
		st.ok(id, map[string]any{})
		emit(st.out, map[string]any{"type": "system", "subtype": "task_notification", "task_id": req["task_id"], "tool_use_id": "tu-bg", "status": "stopped"})
		emit(st.out, map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": []any{}})
	case "cancel_async_message":
		st.ok(id, map[string]any{"cancelled": true})
	case "rewind_files":
		wd, _ := os.Getwd()
		if dry, _ := req["dry_run"].(bool); !dry {
			_ = os.WriteFile(filepath.Join(wd, "a.txt"), []byte("還原了"), 0o644)
		}
		st.ok(id, map[string]any{"canRewind": true, "filesChanged": []any{filepath.Join(wd, "a.txt")}, "insertions": 1, "deletions": 2})
	case "generate_session_title":
		st.ok(id, map[string]any{})
	case "rename_session":
		st.ok(id, map[string]any{})
		emit(st.out, map[string]any{"type": "system", "subtype": "session_title_changed", "title": req["title"]})
	default:
		st.ok(id, map[string]any{})
	}
	return false
}

func userText(msg map[string]any) (string, int) {
	m, _ := msg["message"].(map[string]any)
	content, _ := m["content"].([]any)
	text, images := "", 0
	for _, c := range content {
		cm, _ := c.(map[string]any)
		if t, ok := cm["text"].(string); ok {
			text += t
		}
		if cm["type"] == "image" {
			images++
		}
	}
	// 附件說明（app 接在訊息後面的）不算劇本的關鍵字
	text, _, _ = strings.Cut(text, "\n\n---\n使用者附加了")
	return text, images
}

// begin：一則使用者訊息開始處理（command_lifecycle started、回送）
func (st *fakeClaudeState) begin(msg map[string]any) string {
	uuid, _ := msg["uuid"].(string)
	if uuid != "" {
		emit(st.out, map[string]any{"type": "command_lifecycle", "state": "started", "command_uuid": uuid})
	}
	emit(st.out, map[string]any{"type": "system", "subtype": "init", "session_id": st.sessionID})
	emit(st.out, map[string]any{"type": "user", "uuid": uuid, "isReplay": true, "message": msg["message"]})
	if uuid != "" {
		text, _ := userText(msg)
		st.record(map[string]any{"type": "user", "uuid": uuid, "message": map[string]any{"role": "user", "content": text}})
		if strings.HasPrefix(text, "/goal clear") {
			st.record(map[string]any{"type": "attachment", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "attachment": map[string]any{"type": "goal_status", "met": false, "condition": ""}})
		} else if g, ok := strings.CutPrefix(text, "/goal "); ok {
			st.record(map[string]any{"type": "attachment", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "attachment": map[string]any{"type": "goal_status", "met": false, "condition": g}})
		}
	}
	return uuid
}

func (st *fakeClaudeState) queued(msg map[string]any) {
	if uuid, _ := msg["uuid"].(string); uuid != "" {
		emit(st.out, map[string]any{"type": "command_lifecycle", "state": "queued", "command_uuid": uuid})
	}
}

func (st *fakeClaudeState) result(uuid string, ok bool, text string) {
	st.record(map[string]any{"type": "assistant", "uuid": fmt.Sprintf("a-%d", time.Now().UnixNano()), "message": map[string]any{"role": "assistant"}})
	st.usage["in"] += 100
	st.usage["out"] += 20
	r := map[string]any{"type": "result", "subtype": "success", "is_error": false, "user_message_uuid": uuid,
		"usage":      map[string]any{"input_tokens": 10, "output_tokens": 5},
		"modelUsage": map[string]any{"claude-fake": map[string]any{"inputTokens": st.usage["in"], "outputTokens": st.usage["out"], "cacheReadInputTokens": 0, "cacheCreationInputTokens": 0, "contextWindow": 1000000}},
	}
	if !ok {
		r["subtype"], r["is_error"], r["result"] = "error_during_execution", true, text
	}
	emit(st.out, r)
	if uuid != "" {
		emit(st.out, map[string]any{"type": "command_lifecycle", "state": "completed", "command_uuid": uuid})
	}
}

func (st *fakeClaudeState) mid() string {
	st.turn++
	return fmt.Sprintf("m%d", st.turn)
}

// next 等下一行（逾時回 nil）
func (st *fakeClaudeState) next(d time.Duration) map[string]any {
	select {
	case m, ok := <-st.in:
		if !ok {
			os.Exit(0)
		}
		return m
	case <-time.After(d):
		return nil
	}
}

func (st *fakeClaudeState) userTurn(msg map[string]any) {
	st.queued(msg)
	uuid := st.begin(msg)
	text, images := userText(msg)
	mid := st.mid()
	// 新加的劇本只認短的訊息（其他功能的測試送的長訊息，例如排程頁交給代理的工作，可能剛好含這些字）
	short := len([]rune(text)) <= 60
	switch {
	case strings.HasPrefix(text, "（系統通知"):
		streamText(st.out, mid, "接著做完了")
		st.result(uuid, true, "")
	case strings.Contains(text, "工具") && !(short && strings.Contains(text, "長工具")):
		emit(st.out, map[string]any{"type": "assistant", "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "tool_use", "id": "tu1", "name": "Bash", "input": map[string]any{"command": "echo hello"}}}}})
		st.waiting["cr1"] = "tool:" + uuid
		emit(st.out, map[string]any{"type": "control_request", "request_id": "cr1", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": "echo hello"}, "tool_use_id": "tu1",
			"permission_suggestions": []any{map[string]any{"type": "addRules", "behavior": "allow", "rules": []any{map[string]any{"toolName": "Bash", "ruleContent": "echo:*"}}, "destination": "localSettings"}}}})
	case strings.Contains(text, "提問"):
		st.waiting["cr2"] = "question:" + uuid
		emit(st.out, map[string]any{"type": "control_request", "request_id": "cr2", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "input": map[string]any{
			"questions": []any{map[string]any{"question": "要哪一個？", "header": "選擇", "multiSelect": false, "options": []any{map[string]any{"label": "甲"}, map[string]any{"label": "乙"}}}}}}})
	case strings.Contains(text, "慢"):
		streamText(st.out, mid, "慢慢來")
		// 不送 result：等停止或插入的訊息
		for {
			m := st.next(time.Hour)
			switch m["type"] {
			case "control_request":
				if st.control(m) {
					if strings.Contains(text, "很慢") {
						time.Sleep(500 * time.Millisecond) // 停止要一點時間才生效
					}
					emit(st.out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "[Request interrupted by user]"}}}})
					st.result(uuid, false, "")
					return
				}
			case "user":
				// 沒有工具邊界：先以這一則的 result 結束，再以插入的那則開下一輪
				st.queued(m)
				st.result(uuid, true, "")
				st.userTurn2(m)
				return
			}
		}
	case short && strings.Contains(text, "長工具"):
		emit(st.out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_start", "message": map[string]any{"id": mid, "model": "claude-fake", "usage": map[string]any{"input_tokens": 3, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 1000, "output_tokens": 1}}}})
		emit(st.out, map[string]any{"type": "assistant", "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "tool_use", "id": "tu-long", "name": "Bash", "input": map[string]any{"command": "sleep 5"}}}}})
		emit(st.out, map[string]any{"type": "system", "subtype": "task_started", "task_id": "fg1", "tool_use_id": "tu-long", "is_backgrounded": false, "task_type": "local_bash"})
		var steered []map[string]any
		for {
			m := st.next(time.Hour)
			if m["type"] == "user" {
				st.queued(m)
				steered = append(steered, m)
				// 再等一下：給取消插入的請求機會
				if c := st.next(300 * time.Millisecond); c != nil && c["type"] == "control_request" {
					req, _ := c["request"].(map[string]any)
					st.control(c)
					if req["subtype"] == "cancel_async_message" {
						steered = steered[:len(steered)-1]
					}
				}
				break
			}
			if m["type"] == "control_request" && st.control(m) {
				st.result(uuid, false, "")
				return
			}
		}
		emit(st.out, map[string]any{"type": "system", "subtype": "task_notification", "task_id": "fg1", "tool_use_id": "tu-long", "status": "completed"})
		emit(st.out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu-long", "content": "done"}}}})
		reply := "指令跑完了"
		for _, m := range steered {
			st.begin(m)
			t, _ := userText(m)
			reply += "；也收到：" + t
		}
		streamText(st.out, st.mid(), reply)
		st.result(uuid, true, "")
	case short && strings.Contains(text, "背景"):
		emit(st.out, map[string]any{"type": "assistant", "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "tool_use", "id": "tu-bg", "name": "Bash", "input": map[string]any{"command": "npm test", "description": "跑測試", "run_in_background": true}}}}})
		emit(st.out, map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": []any{map[string]any{"task_id": "bg1", "task_type": "local_bash", "description": "跑測試"}}})
		emit(st.out, map[string]any{"type": "system", "subtype": "task_started", "task_id": "bg1", "tool_use_id": "tu-bg", "is_backgrounded": true, "task_type": "local_bash"})
		emit(st.out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu-bg", "content": "Command running in background with ID: bg1"}}}})
		streamText(st.out, st.mid(), "在背景跑測試")
		st.result(uuid, true, "")
		if strings.Contains(text, "背景完成") {
			time.Sleep(300 * time.Millisecond)
			emit(st.out, map[string]any{"type": "system", "subtype": "task_notification", "task_id": "bg1", "tool_use_id": "tu-bg", "status": "completed"})
			emit(st.out, map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": []any{}})
			emit(st.out, map[string]any{"type": "system", "subtype": "init", "session_id": "s"})
			time.Sleep(300 * time.Millisecond) // CLI 自己那一輪要一點時間（畫面看得到執行中）
			streamText(st.out, st.mid(), "背景的測試跑完了")
			st.result("", true, "")
		}
	case short && strings.Contains(text, "子代理"):
		emit(st.out, map[string]any{"type": "assistant", "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "tool_use", "id": "tu-ag", "name": "Agent", "input": map[string]any{"description": "找檔案", "prompt": "找出所有 go 檔"}}}}})
		emit(st.out, map[string]any{"type": "system", "subtype": "task_started", "task_id": "ag1", "tool_use_id": "tu-ag", "is_backgrounded": false, "task_type": "local_agent"})
		emit(st.out, map[string]any{"type": "assistant", "parent_tool_use_id": "tu-ag", "message": map[string]any{"id": "sub1", "content": []any{map[string]any{"type": "tool_use", "id": "s-tu1", "name": "Grep", "input": map[string]any{"pattern": "package"}}}}})
		emit(st.out, map[string]any{"type": "system", "subtype": "task_progress", "task_id": "ag1", "tool_use_id": "tu-ag", "usage": map[string]any{"total_tokens": 1500, "tool_uses": 1, "duration_ms": 1000}, "last_tool_name": "Grep"})
		emit(st.out, map[string]any{"type": "user", "parent_tool_use_id": "tu-ag", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "s-tu1", "content": "a.go"}}}})
		emit(st.out, map[string]any{"type": "system", "subtype": "task_notification", "task_id": "ag1", "tool_use_id": "tu-ag", "status": "completed", "usage": map[string]any{"total_tokens": 2500, "tool_uses": 1, "duration_ms": 2000}})
		emit(st.out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu-ag", "content": "找到 1 個檔案"}}}})
		streamText(st.out, st.mid(), "子代理找完了")
		st.result(uuid, true, "")
	case short && strings.Contains(text, "失敗"):
		st.result(uuid, false, "出錯了")
	case short && strings.Contains(text, "過載吧"):
		emit(st.out, map[string]any{"type": "assistant", "isApiErrorMessage": true, "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "text", "text": "API Error: 529 Overloaded"}}}})
		emit(st.out, map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": "API Error: 529 Overloaded", "user_message_uuid": uuid})
	case short && strings.Contains(text, "用完額度"):
		emit(st.out, map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": time.Now().Unix() + 1}})
		emit(st.out, map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": "You've hit your limit", "user_message_uuid": uuid})
	case text == "參數":
		streamText(st.out, mid, "參數："+st.args)
		st.result(uuid, true, "")
	case short && strings.Contains(text, "手機改名"):
		emit(st.out, map[string]any{"type": "system", "subtype": "session_title_changed", "title": "從手機改的名字"})
		streamText(st.out, mid, "好")
		st.result(uuid, true, "")
	default:
		st.reply(mid, text, images)
		st.result(uuid, true, "")
	}
}

// userTurn2：插入的那則開的下一輪（已經 queued）
func (st *fakeClaudeState) userTurn2(m map[string]any) {
	uuid := st.begin(m)
	t, images := userText(m)
	st.reply(st.mid(), t, images)
	st.result(uuid, true, "")
}

func (st *fakeClaudeState) reply(mid, text string, images int) {
	emit(st.out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_start", "message": map[string]any{"id": mid, "model": "claude-fake", "usage": map[string]any{"input_tokens": 3, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 1000, "output_tokens": 1}}}})
	msg := "收到：" + text
	if images > 0 {
		msg = fmt.Sprintf("收到 %d 張圖：%s", images, text)
	}
	streamText(st.out, mid, msg)
	emit(st.out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_delta", "usage": map[string]any{"input_tokens": 3, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 1000, "output_tokens": 7}}})
}

// cardResponse：app 回應了核准、問卷（can_use_tool）
func (st *fakeClaudeState) cardResponse(msg map[string]any) {
	resp, _ := msg["response"].(map[string]any)
	id, _ := resp["request_id"].(string)
	inner, _ := resp["response"].(map[string]any)
	script := st.waiting[id]
	delete(st.waiting, id)
	kind, uuid, _ := strings.Cut(script, ":")
	mid := st.mid()
	switch kind {
	case "tool":
		if inner["behavior"] == "allow" {
			emit(st.out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": "hello\n"}}}})
			streamText(st.out, mid, "指令跑完了")
		} else {
			emit(st.out, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": inner["message"], "is_error": true}}}})
			streamText(st.out, mid, "好，不跑了")
		}
	case "question":
		up, _ := inner["updatedInput"].(map[string]any)
		ans, _ := up["answers"].(map[string]any)
		streamText(st.out, mid, fmt.Sprintf("你選了 %v", ans["要哪一個？"]))
	default:
		return
	}
	st.result(uuid, true, "")
}

func streamText(out *bufio.Writer, mid, text string) {
	emit(out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_start", "message": map[string]any{"id": mid}}})
	emit(out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}})
	for _, r := range []rune(text) {
		emit(out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": string(r)}}})
	}
	emit(out, map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_stop", "index": 0}})
	emit(out, map[string]any{"type": "assistant", "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "text", "text": text}}}})
}
