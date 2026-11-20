// Package claude 啟動 Claude Code CLI（claude -p，stream-json 雙向），一行一個 JSON 物件收送。
// 這一層只管程序與訊息的收送；訊息的意義（工具卡、核准、一輪的開始與結束）由 agent 套件解讀。
// 參數與控制訊息的格式照 C# 版實測過的（src/Myriagent/Agents/ClaudeStreamRules.cs）。
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Options 是啟動一個 claude 程序要的東西
type Options struct {
	Executable     string // claude 的完整路徑
	WorkDir        string
	SessionID      string // 新對話預先產生的 UUID；Resume 時是要接續的 session
	Resume         bool
	Model          string // 空＝帳戶預設
	Effort         string // 空＝CLI 預設
	PermissionMode string // default | acceptEdits | plan | auto | bypassPermissions
	ConfigDir      string // 隔離帳戶的設定資料夾（CLAUDE_CONFIG_DIR）；空＝預設帳戶
	AppendSystem   string
	Env            []string // 另外加的環境變數（KEY=VALUE）

	// ResumeTranscript：以逐字稿的完整路徑續接（換過工作資料夾、延伸出來的對話第一次啟動）；空＝以 SessionID 續接
	ResumeTranscript string
	// ResumeAt：回溯的分支點（前一輪最後一則 assistant 的 uuid）：--resume-session-at 它 --fork-session
	ResumeAt string
	// ForkSession：延伸出來的對話第一次啟動：--resume <ResumeTranscript> --fork-session --session-id <SessionID>
	ForkSession bool
	Agent       string // 自訂主代理（--agent）；空＝預設
	OutputStyle string // 輸出風格（--settings 的 outputStyle）；空＝照帳戶設定
	// SafeMode：精簡模式（--safe-mode：不載入外掛、hooks、MCP、CLAUDE.md、自訂代理；以 --setting-sources 排除使用者層設定）
	SafeMode bool
	// AutoMemoryDir：共用設定的自動記憶資料夾（--settings 的 autoMemoryDirectory）；McpConfig：共用設定的 MCP 設定檔（--mcp-config）
	AutoMemoryDir, McpConfig string
	// ResumePrompt 不為空＝系統重開（app 重開後接續中斷的一輪）：CLI 以 --resume 啟動時自己接續中途結束的一輪
	ResumePrompt string
}

// DisallowedTools：app 自己有介面或不適合在 -p 模式用的工具（同 C# 版）
var DisallowedTools = []string{"CronCreate", "CronDelete", "CronList", "ScheduleWakeup", "RemoteTrigger", "EnterWorktree", "ExitWorktree"}

// Args 組出 claude 的參數（不含執行檔本身；ClaudeStreamRules.BuildArguments）
func Args(o Options) []string {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		// 子代理的回覆文字也送出來（parent_tool_use_id 是它的 Agent 工具）：接在 Agent 工具卡的子代理過程
		"--forward-subagent-text",
		"--replay-user-messages",
		"--permission-prompt-tool", "stdio",
		"--permission-mode", orDefault(o.PermissionMode, "default"),
		"--allow-dangerously-skip-permissions",
	}
	if o.Resume {
		target := o.SessionID
		if o.ResumeTranscript != "" {
			target = o.ResumeTranscript
		}
		args = append(args, "--resume", target)
	} else {
		args = append(args, "--session-id", o.SessionID)
	}
	// 回溯：從這個 assistant 訊息之後分支出新的 session（實測 2.1.310：給使用者訊息的 uuid 會連那則一起留著、代理接著回答它）
	resumeAt := o.Resume && o.ResumeAt != ""
	if resumeAt {
		args = append(args, "--resume-session-at", o.ResumeAt, "--fork-session")
	}
	// 延伸出來的對話：從原對話逐字稿的副本分支，分支的 id 事先決定（之後照常以它續接）
	if o.Resume && o.ForkSession && o.ResumeTranscript != "" {
		if !resumeAt {
			args = append(args, "--fork-session")
		}
		args = append(args, "--session-id", o.SessionID)
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	// 自訂主代理（精簡模式不載入自訂代理，不帶）
	if o.Agent != "" && !o.SafeMode {
		args = append(args, "--agent", o.Agent)
	}
	// --settings 只帶一個（強度的環境變數與輸出風格併在同一份 JSON）
	settings := map[string]any{}
	if o.Effort != "" {
		// 使用者 settings.json 的 env.CLAUDE_CODE_EFFORT_LEVEL 會蓋過 --effort：以 --settings 帶同名變數（CLI 設定優先於使用者設定）
		args = append(args, "--effort", o.Effort)
		settings["env"] = map[string]string{"CLAUDE_CODE_EFFORT_LEVEL": o.Effort}
	}
	if o.AutoMemoryDir != "" && !o.SafeMode {
		settings["autoMemoryDirectory"] = o.AutoMemoryDir
	}
	if o.OutputStyle != "" {
		settings["outputStyle"] = o.OutputStyle
	}
	if len(settings) > 0 {
		b, _ := json.Marshal(settings)
		args = append(args, "--settings", string(b))
	}
	if o.SafeMode {
		// 精簡模式：使用者 settings.json 的權限放行規則仍會生效，另以 --setting-sources 排除使用者層設定（實測訂閱登入不受影響）
		args = append(args, "--safe-mode", "--setting-sources", "project,local")
	} else if o.McpConfig != "" {
		args = append(args, "--mcp-config", o.McpConfig)
	}
	if len(DisallowedTools) > 0 {
		args = append(args, "--disallowedTools", joinComma(DisallowedTools))
	}
	if o.AppendSystem != "" {
		args = append(args, "--append-system-prompt", o.AppendSystem)
	}
	return args
}

// Session 是一個執行中的 claude 程序
type Session struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	waiters map[string]chan map[string]any
	done    chan struct{}
	exitErr error
	stderr  *tailBuffer
}

// Start 啟動程序；onMessage 在讀取的 goroutine 上逐行呼叫（control_response 先交給等它的 Control 呼叫，不轉給 onMessage）。
// onExit 在程序結束、所有輸出都讀完之後呼叫一次。
func Start(o Options, onMessage func(map[string]any), onExit func(err error, stderr string)) (*Session, error) {
	if o.Executable == "" {
		return nil, errors.New("找不到 claude")
	}
	cmd := exec.Command(o.Executable, Args(o)...)
	cmd.Dir = o.WorkDir
	cmd.Env = buildEnv(o)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // 自己一個程序群組：停止時連子程序一起
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	s := &Session{cmd: cmd, stdin: stdin, waiters: map[string]chan map[string]any{}, done: make(chan struct{}), stderr: &tailBuffer{max: 16 << 10}}
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		r := bufio.NewReaderSize(stdout, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				var msg map[string]any
				if json.Unmarshal(line, &msg) == nil {
					if !s.deliverControlResponse(msg) {
						onMessage(msg)
					}
				}
			}
			if err != nil {
				break
			}
		}
		werr := cmd.Wait()
		s.mu.Lock()
		s.exitErr = werr
		for id, ch := range s.waiters {
			close(ch)
			delete(s.waiters, id)
		}
		s.mu.Unlock()
		close(s.done)
		if onExit != nil {
			onExit(werr, s.stderr.String())
		}
	}()
	return s, nil
}

func buildEnv(o Options) []string {
	env := []string{}
	for _, kv := range os.Environ() {
		// 帳戶的設定資料夾由這裡決定；繼承來的 CLAUDE_CONFIG_DIR 會讓所有帳戶都變成同一個
		if hasPrefix(kv, "CLAUDE_CONFIG_DIR=") || hasPrefix(kv, "CLAUDECODE=") || hasPrefix(kv, "CLAUDE_CODE_ENTRYPOINT=") ||
			hasPrefix(kv, "CLAUDE_CODE_RESUME_") || hasPrefix(kv, "CLAUDE_CODE_EFFORT_LEVEL=") {
			continue
		}
		env = append(env, kv)
	}
	if o.ConfigDir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+o.ConfigDir)
	}
	// 不在背景自動更新；檔案檢查點（回溯的 rewind_files 要它；沒開時回 canRewind false「File rewinding is not enabled.」）
	env = append(env, "DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_ENABLE_SDK_FILE_CHECKPOINTING=1")
	if o.Effort != "" {
		env = append(env, "CLAUDE_CODE_EFFORT_LEVEL="+o.Effort)
	}
	if o.ResumePrompt != "" {
		// 系統重開：新程序以 --resume 啟動時 CLI 自己接續中途結束的一輪（ClaudeStreamRules.BuildEnvironmentOverrides）
		env = append(env, "CLAUDE_CODE_RESUME_INTERRUPTED_TURN=1", "CLAUDE_CODE_RESUME_INTERRUPTED_TURN_MAX_AGE_MS=3600000",
			"CLAUDE_CODE_RESUME_PROMPT="+o.ResumePrompt, "CLAUDE_CODE_RESUME_REASON=myriagent_cli_update")
	}
	return append(env, o.Env...)
}

// Done 在程序結束後關閉
func (s *Session) Done() <-chan struct{} { return s.done }

// Alive 程序還在跑
func (s *Session) Alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// Write 寫一行 JSON 給 CLI
func (s *Session) Write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.stdin.Write(append(b, '\n'))
	return err
}

// SendUser 送一則使用者訊息（images 是 base64 的圖片：[媒體型別, 資料]）
func (s *Session) SendUser(text string, uuid string, images [][2]string) error {
	content := []any{}
	for _, im := range images {
		content = append(content, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": im[0], "data": im[1]}})
	}
	content = append(content, map[string]any{"type": "text", "text": text})
	msg := map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": content},
		"parent_tool_use_id": nil,
		"session_id":         "",
	}
	if uuid != "" {
		msg["uuid"] = uuid
	}
	return s.Write(msg)
}

// Control 送一個 control_request 並等回應（逾時或程序結束回錯誤）
func (s *Session) Control(ctx context.Context, request map[string]any) (map[string]any, error) {
	id := "req_" + strconv.FormatInt(s.nextID.Add(1), 10)
	ch := make(chan map[string]any, 1)
	s.mu.Lock()
	s.waiters[id] = ch
	s.mu.Unlock()
	if err := s.Write(map[string]any{"type": "control_request", "request_id": id, "request": request}); err != nil {
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
		return nil, err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, errors.New("claude 已結束")
		}
		if sub, _ := resp["subtype"].(string); sub != "success" {
			msg, _ := resp["error"].(string)
			return nil, fmt.Errorf("claude 拒絕 %v：%s", request["subtype"], msg)
		}
		inner, _ := resp["response"].(map[string]any)
		return inner, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// ControlAsync 送 control_request，不等回應
func (s *Session) ControlAsync(request map[string]any) error {
	id := "req_" + strconv.FormatInt(s.nextID.Add(1), 10)
	return s.Write(map[string]any{"type": "control_request", "request_id": id, "request": request})
}

// Respond 回應 CLI 送來的 control_request（can_use_tool 等）
func (s *Session) Respond(requestID string, response map[string]any) error {
	return s.Write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": requestID, "response": response}})
}

// RespondError 以錯誤回應 CLI 的 control_request
func (s *Session) RespondError(requestID, message string) error {
	return s.Write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": requestID, "error": message}})
}

// Interrupt 停止這一輪（程序留著）
func (s *Session) Interrupt() error { return s.ControlAsync(map[string]any{"subtype": "interrupt"}) }

// Close 關掉 stdin 讓 CLI 自己結束；grace 之後還在就結束整個程序群組
func (s *Session) Close(grace time.Duration) {
	s.writeMu.Lock()
	_ = s.stdin.Close()
	s.writeMu.Unlock()
	select {
	case <-s.done:
		return
	case <-time.After(grace):
	}
	if p := s.cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
		}
	}
}

// Pid 程序的 PID（還沒啟動是 0）
func (s *Session) Pid() int {
	if s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

func (s *Session) deliverControlResponse(msg map[string]any) bool {
	if t, _ := msg["type"].(string); t != "control_response" {
		return false
	}
	resp, _ := msg["response"].(map[string]any)
	id, _ := resp["request_id"].(string)
	s.mu.Lock()
	ch, ok := s.waiters[id]
	if ok {
		delete(s.waiters, id)
	}
	s.mu.Unlock()
	if ok {
		ch <- resp
	}
	return true // 對不到等待者的（回送的）也不轉出去
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

func joinComma(xs []string) string {
	out := ""
	for i, x := range xs {
		if i > 0 {
			out += ","
		}
		out += x
	}
	return out
}
