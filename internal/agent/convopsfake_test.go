package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 對話操作用的假 Claude（MYRIAGENT_FAKE_CLI=claudeops）：比 fakecli_test.go 的多
//   - 回送使用者訊息（--replay-user-messages）、result 帶 user_message_uuid；
//   - 逐字稿（<CLAUDE 設定>/projects/<資料夾>/<session>.jsonl）照實寫 user／assistant 的 uuid 與 parentUuid（回溯要用）；
//   - 控制請求：rewind_files、cancel_async_message、set_model、apply_flag_settings、initialize（帶代理與輸出風格清單）；
//   - 文字劇本：「工具」＝跑一個不結束的工具（等取消插入或停止）、「攔」＝安全機制攔下回覆改用別的模型、「慢」＝串流後不送 result；
//   - MYRIAGENT_FAKE_LOG 指到的檔案記下收到的每個控制請求與啟動參數（一行一個 JSON）。
func init() { fakeCLIs["claudeops"] = fakeClaudeOps }

var opsNonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

func fakeClaudeOps() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 64<<20)
	out := bufio.NewWriter(os.Stdout)
	logf := func(v any) {
		p := os.Getenv("MYRIAGENT_FAKE_LOG")
		if p == "" {
			return
		}
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		b, _ := json.Marshal(v)
		f.Write(append(b, '\n'))
		f.Close()
	}
	logf(map[string]any{"launch": os.Args[1:], "nativeHome": os.Getenv("CLAUDE_CONFIG_DIR")})
	sid := "s"
	for i, a := range os.Args {
		if (a == "--session-id" || a == "--resume") && i+1 < len(os.Args) {
			sid = os.Args[i+1]
		}
	}
	for _, a := range os.Args {
		if a == "--resume-session-at" {
			sid = "11111111-2222-3333-4444-555555555555" // 回溯分支出新的 session
		}
	}
	cwd, _ := os.Getwd() // 真的 CLI 也是用真實的工作資料夾（符號連結已解開）算專案資料夾名稱
	home := os.Getenv("CLAUDE_CONFIG_DIR")
	if home == "" {
		home = filepath.Join(os.Getenv("HOME"), ".claude")
	}
	if p := os.Getenv("MYRIAGENT_FAKE_NATIVE_CLAUDE_LOG"); p != "" {
		b, _ := json.Marshal(map[string]string{"home": home, "cwd": cwd})
		_ = os.WriteFile(p, b, 0600)
	}
	transcript := filepath.Join(home, "projects", opsNonAlnum.ReplaceAllString(cwd, "-"), sid+".jsonl")
	_ = os.MkdirAll(filepath.Dir(transcript), 0o755)
	write := func(v any) {
		f, err := os.OpenFile(transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		b, _ := json.Marshal(v)
		f.Write(append(b, '\n'))
		f.Close()
	}
	emit(out, map[string]any{"type": "system", "subtype": "init", "session_id": sid, "permissionMode": "default"})
	n := 0
	lastAssistant := ""
	turnUuid := ""
	var pendingSteer []string // 工具跑著時收到、還沒讀走的插入訊息 uuid
	for in.Scan() {
		var msg map[string]any
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "control_request":
			req, _ := msg["request"].(map[string]any)
			id, _ := msg["request_id"].(string)
			logf(map[string]any{"control": req})
			ok := func(resp map[string]any) {
				emit(out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": resp}})
			}
			switch req["subtype"] {
			case "initialize":
				ok(map[string]any{
					"commands":                []any{},
					"models":                  []any{map[string]any{"value": "default", "displayName": "預設"}},
					"agents":                  []any{map[string]any{"name": "claude", "description": "內建"}, map[string]any{"name": "reviewer", "description": "審查\n程式"}, map[string]any{"name": "bad name"}},
					"available_output_styles": []any{"default", "Explanatory"},
				})
			case "rewind_files":
				if os.Getenv("MYRIAGENT_FAKE_NOCHECKPOINT") != "" {
					ok(map[string]any{"canRewind": false, "error": "No file checkpoint found for this message"})
				} else {
					ok(map[string]any{"canRewind": true, "filesChanged": []any{filepath.Join(cwd, "a.txt"), "/elsewhere/b.txt"}, "insertions": 4, "deletions": 1})
				}
			case "generate_session_title":
				if os.Getenv("MYRIAGENT_FAKE_NOTITLE") != "" {
					ok(map[string]any{})
				} else {
					ok(map[string]any{"title": "「修正報表日期」。"})
				}
			case "cancel_async_message":
				u, _ := req["message_uuid"].(string)
				cancelled := false
				for i, p := range pendingSteer {
					if p == u && os.Getenv("MYRIAGENT_FAKE_NOCANCEL") == "" {
						cancelled = true
						pendingSteer = append(pendingSteer[:i], pendingSteer[i+1:]...)
					}
				}
				ok(map[string]any{"cancelled": cancelled})
			case "interrupt":
				ok(map[string]any{})
				emit(out, map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": false, "user_message_uuid": turnUuid, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
			default:
				ok(map[string]any{})
			}
		case "user":
			u, _ := msg["uuid"].(string)
			m, _ := msg["message"].(map[string]any)
			content, _ := m["content"].([]any)
			text := ""
			for _, c := range content {
				cm, _ := c.(map[string]any)
				if t, ok := cm["text"].(string); ok {
					text += t
				}
			}
			if turnUuid != "" && strings.Contains(text, "插入") {
				// 這一輪還在跑（工具執行中）：排在 CLI 的佇列，等工具結果之後才讀
				pendingSteer = append(pendingSteer, u)
				continue
			}
			turnUuid = u
			n++
			mid := fmt.Sprintf("m%d", n)
			emit(out, map[string]any{"type": "user", "uuid": u, "isReplay": true, "message": m})
			parent := lastAssistant
			write(map[string]any{"type": "user", "uuid": u, "parentUuid": opsNilIf(parent)})
			finish := func(model string) {
				au := fmt.Sprintf("a-%s", u)
				write(map[string]any{"type": "assistant", "uuid": au, "parentUuid": u})
				lastAssistant = au
				emit(out, map[string]any{"type": "result", "subtype": "success", "is_error": false, "user_message_uuid": u, "usage": map[string]any{"input_tokens": 3, "output_tokens": 2}})
				turnUuid = ""
			}
			switch {
			case strings.Contains(text, "工具"):
				emit(out, map[string]any{"type": "assistant", "uuid": "t-" + u, "message": map[string]any{"id": mid, "content": []any{map[string]any{"type": "tool_use", "id": "tu" + mid, "name": "Bash", "input": map[string]any{"command": "sleep 100"}}}}})
				// 不結束：等取消插入、停止
			case strings.Contains(text, "攔"):
				au := "a1-" + u
				emit(out, map[string]any{"type": "assistant", "uuid": au, "message": map[string]any{"id": mid, "model": "claude-fable-5-2", "content": []any{map[string]any{"type": "text", "text": "原回覆"}}}})
				emit(out, map[string]any{"type": "system", "subtype": "model_refusal_fallback", "original_model": "claude-fable-5-2", "fallback_model": "claude-opus-4-8", "scope": "session", "api_refusal_category": "cyber", "retracted_message_uuids": []any{au}})
				emit(out, map[string]any{"type": "assistant", "uuid": "a2-" + u, "message": map[string]any{"id": mid + "b", "model": "claude-opus-4-8", "content": []any{map[string]any{"type": "text", "text": "接手回覆"}}}})
				finish("")
			case strings.Contains(text, "慢"):
				streamText(out, mid, "慢慢來")
			default:
				streamText(out, mid, "收到："+text)
				finish("")
			}
		}
	}
}

func opsNilIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// newOpsHub 開一個用 claudeops 假 CLI 的中樞，回傳它與記錄檔的路徑
func newOpsHub(t *testing.T) (*Hub, *testView, string) {
	t.Helper()
	h, tv := newTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_CLI", "claudeops")
	logPath := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("MYRIAGENT_FAKE_LOG", logPath)
	return h, tv, logPath
}

// opsLog 讀記錄檔（每行一個 JSON）
func opsLog(path string) []map[string]any {
	b, _ := os.ReadFile(path)
	var out []map[string]any
	for _, l := range strings.Split(string(b), "\n") {
		var m map[string]any
		if l != "" && json.Unmarshal([]byte(l), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// opsControls 記錄檔裡某種控制請求
func opsControls(path, subtype string) []map[string]any {
	var out []map[string]any
	for _, m := range opsLog(path) {
		if c, ok := m["control"].(map[string]any); ok && c["subtype"] == subtype {
			out = append(out, c)
		}
	}
	return out
}

func opsLaunches(path string) [][]any {
	var out [][]any
	for _, m := range opsLog(path) {
		if l, ok := m["launch"].([]any); ok {
			out = append(out, l)
		}
	}
	return out
}

func opsHasArg(args []any, a string) bool {
	for _, x := range args {
		if x == a {
			return true
		}
	}
	return false
}

// opsWait 輪詢到條件成立（最多 10 秒）
func opsWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("等不到：%s", what)
}
