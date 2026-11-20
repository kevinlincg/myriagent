package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/claude"
	"github.com/kevinlincg/myriagent/internal/render"
)

// 這個檔把 Claude CLI 的串流（stream-json）轉成對話的項目：一輪的開始與結束、文字串流、工具卡、核准與問卷。
// 事件的意義照 C# 版（src/Myriagent/Agents/ClaudeAgentSession.cs、ClaudeStreamRules.cs）。

// ensureSession 確保這個對話有活著的 claude 程序（呼叫時持有 h.mu）
func (h *Hub) ensureSession(c *Conv) error {
	_, err := h.ensureSessionWith(c, "")
	return err
}

// ensureSessionWith：resumePrompt 不為空＝系統重開（app 重開後接續中斷的一輪）。回傳要附在下一則訊息前面的說明
// （換過工作資料夾時告訴代理新的資料夾：CLI 沿用對話第一次請求時記下的系統提示，背景說明裡還是舊的工作資料夾）
func (h *Hub) ensureSessionWith(c *Conv, resumePrompt string) (string, error) {
	if c.sess != nil && c.sess.Alive() {
		return "", nil
	}
	a := h.account(c.Meta.AccountID)
	if a == nil {
		return "", fmt.Errorf("這個對話的帳戶已經移除，請先換一個帳戶")
	}
	cli := h.clis["Claude"]
	if cli == nil || cli.path == "" {
		return "", fmt.Errorf("這台電腦沒有安裝 Claude Code（claude）")
	}
	wd := c.workDir(h)
	if c.Meta.CustomFolder {
		if fi, err := os.Stat(wd); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("工作資料夾不存在：%s，請重新選擇", wd)
		}
	} else if err := os.MkdirAll(wd, 0o755); err != nil {
		return "", err
	}
	if c.Meta.SessionID == "" {
		c.Meta.SessionID = newUUID()
	}
	model := c.Meta.Model
	if model == "default" {
		model = ""
	}
	effort := c.Meta.Effort
	if effort == "default" {
		effort = ""
	}
	opts := claude.Options{
		Executable: cli.path, WorkDir: wd, SessionID: c.Meta.SessionID, Resume: c.Meta.SessionStarted,
		Model: model, Effort: effort, PermissionMode: claudePermission(c.Meta.Permission), ConfigDir: a.ConfigDir,
		AppendSystem: h.instructions(c), Agent: c.Meta.Agent, OutputStyle: c.Meta.OutputStyle, ResumePrompt: resumePrompt,
		Env: h.agentEnv(c),
	}
	// 帳戶的啟動準備（共用設定的記憶資料夾、MCP 設定檔；launchprep.go）與精簡模式
	shared := h.prepareAccountLaunch(a, wd)
	opts.SafeMode = a.SafeMode && supportsSafeMode(a.Provider)
	if !opts.SafeMode {
		opts.AutoMemoryDir, opts.McpConfig = shared.ClaudeMemoryDir, shared.ClaudeMcpConfig
	}
	prefix := ""
	c.x.claude.forking = false
	switch {
	case c.Meta.SessionStarted && c.Meta.ForkSource != "":
		// 延伸出來的對話第一次啟動：以原對話逐字稿的副本 --fork-session --session-id 這個對話的 sid 分支
		opts.ResumeTranscript, opts.ForkSession = c.Meta.ForkSource, true
		c.x.claude.forking = true
	case c.Meta.SessionStarted:
		// 換過工作資料夾：CLI 依建立 session 時的工作資料夾存逐字稿，改以逐字稿的完整路徑續接
		if t := claude.FindTranscript(a.ConfigDir, c.Meta.SessionID, wd); t != "" && t != claude.TranscriptPath(a.ConfigDir, c.Meta.SessionID, wd) {
			opts.ResumeTranscript = t
			prefix = "（系統說明：使用者已把工作資料夾改為 " + wd + "，之後讀寫檔案、執行指令都以這個資料夾為準；先前說明中的工作資料夾已不適用。）\n\n"
		}
	}
	if c.Meta.SessionStarted && c.Meta.ResumeAt != "" {
		// 回溯：從分支點 --fork-session 出新的 session（新的 session id 由 system/init 回報）
		opts.ResumeAt = c.Meta.ResumeAt
		c.x.claude.forking = true
	}
	convID := c.Meta.ID
	// 回呼在讀取的 goroutine 上：sess 在持有 h.mu 時才讀（這裡指定它時也持有 h.mu），不會和指定競爭
	var sess *claude.Session
	sess, err := claude.Start(opts,
		func(msg map[string]any) { h.onClaudeMessage(convID, &sess, msg) },
		func(err error, stderr string) { h.onClaudeExit(convID, &sess, err, stderr) })
	if err != nil {
		return "", err
	}
	c.sess = sess
	c.Meta.SessionStarted = true
	c.needSave = true
	c.x.lastActivity = nowMs()
	c.x.procStarted = nowMs()
	// 工作階段名稱跟著對話標題（claude.ai／Claude App 上的 Remote Control 工作階段）
	if !c.Meta.IsDraft {
		h.renameSession(c)
	}
	// initialize：拿 / 指令、模型清單與帳戶資訊（不擋住送出：CLI 會依序處理）
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		// perTaskStopAffordance：app 有逐一停止背景工作的介面（taskStop），按停止只結束這一輪、不砍背景子代理
		resp, err := sess.Control(ctx, map[string]any{"subtype": "initialize", "hooks": nil, "perTaskStopAffordance": true})
		if err != nil {
			log.Printf("claude initialize：%v", err)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if a := h.account(c.Meta.AccountID); a != nil {
			a.applyInitialize(resp)
			for _, other := range h.convs {
				if other.Meta.AccountID == a.ID {
					other.dirtyHeader = true
				}
			}
			h.pushAccounts()
			h.broadcast(map[string]any{"type": "settings", "settings": h.settingsView()})
			h.applyClaudeCaps(a.ID, resp)
		}
		h.kick()
	}()
	return prefix, nil
}

// instructions：附加給代理的說明（設定頁的 instructions；{cwd} 代換成工作資料夾）
func (h *Hub) instructions(c *Conv) string {
	s, _ := h.setting("instructions").(string)
	return strings.ReplaceAll(s, "{cwd}", c.workDir(h)) + h.extraInstructions(c)
}

// claudeProvider：Claude Code CLI（claude -p，stream-json）
type claudeProvider struct{}

func init() { registerProvider("Claude", claudeProvider{}) }

func (claudeProvider) Steer() bool { return true }

func (claudeProvider) Send(h *Hub, c *Conv, text string, images [][2]string) error {
	recap := ""
	if !c.Meta.SessionStarted && c.Meta.HistoryRecap != "" {
		recap = c.Meta.HistoryRecap
	}
	prefix, err := h.ensureSessionWith(c, "")
	if err != nil {
		return err
	}
	if recap != "" {
		c.Meta.HistoryRecap = ""
	}
	text = recap + prefix + text
	uuid := c.x.sendUUID
	if uuid == "" {
		uuid = newUUID()
	}
	c.x.claude.begin(uuid)
	return c.sess.SendUser(text, uuid, images)
}

func (claudeProvider) Stop(h *Hub, c *Conv) {
	if c.sess != nil {
		_ = c.sess.Interrupt()
	}
}

func (claudeProvider) Alive(c *Conv) bool { return c.sess != nil && c.sess.Alive() }

func (claudeProvider) Close(c *Conv) {
	if s := c.sess; s != nil {
		c.sess = nil
		c.x.claude.reset()
		for _, f := range claudeProcessGoneHooks {
			f(c)
		}
		go s.Close(2 * time.Second)
	}
}

// claudeProcessGoneHooks：程序關閉或結束時清掉跟著程序的狀態（背景工作、目標…）
var claudeProcessGoneHooks []func(c *Conv)

// claudeExitHandlers：程序自己結束（不是 app 關的）時看 stderr 決定要做什麼（續接不到…；持有 h.mu）
var claudeExitHandlers []func(h *Hub, c *Conv, stderr string)

func (claudeProvider) RefreshAccount(h *Hub, a *Account) { refreshClaudeAccount(h, a) }

// SetOption：模型與權限模式在執行中也能即時套用；推理強度只能在啟動時帶
func (claudeProvider) SetOption(h *Hub, c *Conv, key, value string) bool {
	switch key {
	case "model":
		m := any(value)
		if value == "default" {
			m = nil
		}
		_ = c.sess.ControlAsync(map[string]any{"subtype": "set_model", "model": m})
		return true
	case "permission":
		_ = c.sess.ControlAsync(map[string]any{"subtype": "set_permission_mode", "mode": claudePermission(value)})
		return true
	}
	return false
}

func (h *Hub) onClaudeExit(convID string, sessp **claude.Session, err error, stderr string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess := *sessp
	c := h.convs[convID]
	if c == nil || c.sess != sess {
		return
	}
	c.sess = nil
	c.x.claude.reset()
	for _, f := range claudeProcessGoneHooks {
		f(c)
	}
	for _, f := range claudeExitHandlers {
		f(h, c, stderr)
	}
	h.closeOpenCards(c, "CLI 已重新啟動，這張卡已失效；代理會視需要重新提出")
	for _, it := range c.Items {
		if it.Status == "Running" {
			it.Status = "Cancelled"
			c.touch(it)
		}
	}
	c.streamText = map[string][]*Item{}
	c.toolItems = map[string]*Item{}
	c.curBlock = nil
	if c.running {
		if c.stopping {
			h.finishTurn(c, outcomeInterrupted)
		} else {
			c.errorItem(claudeExitMessage(err, stderr))
			h.finishTurn(c, outcomeFailed)
		}
	}
	c.changed()
	h.kick()
}

// claudeExitMessage：程序在一輪中途結束的說明（含 stderr 的最後幾行）
func claudeExitMessage(err error, stderr string) string {
	msg := "Claude 程序意外結束"
	if err != nil {
		msg += "（" + err.Error() + "）"
	}
	if t := strings.TrimSpace(lastLines(stderr, 8)); t != "" {
		msg += "：\n\n```\n" + t + "\n```"
	}
	return msg
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (h *Hub) closeOpenCards(c *Conv, reason string) {
	for id := range c.pending {
		if it := c.item(id); it != nil && it.Status == "Waiting" {
			it.Status = "Cancelled"
			it.Output = reason
			c.touch(it)
		}
		delete(c.pending, id)
	}
}

func (h *Hub) onClaudeMessage(convID string, sessp **claude.Session, msg map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess := *sessp
	c := h.convs[convID]
	if c == nil || c.sess != sess {
		return
	}
	c.x.lastActivity = nowMs()
	h.observeClaudeTurn(c, msg)
	if !c.running && claudeActivity(msg) {
		h.startCliTurn(c)
	}
	for _, f := range claudeObservers {
		f(h, c, msg)
	}
	switch str(msg, "type") {
	case "system":
		h.onClaudeSystem(c, msg)
	case "stream_event":
		h.onClaudeStream(c, msg)
	case "assistant":
		h.onClaudeAssistant(c, msg)
	case "user":
		h.onClaudeUser(c, msg)
	case "result":
		h.onClaudeResult(c, msg)
	case "control_request":
		h.onClaudeControlRequest(c, msg)
	case "rate_limit_event":
		// 對話中的額度回報即時合併進帳戶的用量（accountmgr.go）
		if info, ok := msg["rate_limit_info"].(map[string]any); ok {
			h.accountRateLimit(c.Meta.AccountID, info)
		}
	}
	h.kick()
}

// claudeObservers：各功能看 CLI 的每一行（子代理、背景工作、上下文用量、token…；呼叫時持有 h.mu，在畫成項目之前）
var claudeObservers []func(h *Hub, c *Conv, msg map[string]any)

func registerClaudeObserver(f func(h *Hub, c *Conv, msg map[string]any)) {
	claudeObservers = append(claudeObservers, f)
}

func (h *Hub) onClaudeSystem(c *Conv, msg map[string]any) {
	switch str(msg, "subtype") {
	case "init":
		// 分支出來的程序（回溯、延伸）：記下新的 session id（之後照常以它續接），分支點與逐字稿的副本用過就清掉
		if c.x.claude.forking {
			if sid := str(msg, "session_id"); sid != "" {
				c.Meta.SessionID = sid
			}
			c.Meta.ResumeAt = ""
			if c.Meta.ForkSource != "" {
				src := c.Meta.ForkSource
				c.Meta.ForkSource = ""
				go os.Remove(src)
			}
			c.x.claude.forking = false
			c.needSave = true
		}
		if mode := fromClaudePermission(str(msg, "permissionMode")); mode != "" && mode != c.Meta.Permission {
			c.Meta.Permission = mode
			c.changed()
		}
	case "status":
		if s := str(msg, "status"); s == "compacting" {
			c.status = "壓縮對話中…"
			c.dirtyHeader = true
		}
	case "compact_boundary":
		c.notice(h, "", "對話已壓縮")
	}
}

// 子代理的事件（parent_tool_use_id 有值）先不畫成主對話的項目
func isSubagent(msg map[string]any) bool {
	p, _ := msg["parent_tool_use_id"].(string)
	return p != ""
}

func (h *Hub) onClaudeStream(c *Conv, msg map[string]any) {
	if isSubagent(msg) {
		return
	}
	ev, _ := msg["event"].(map[string]any)
	switch str(ev, "type") {
	case "message_start":
		m, _ := ev["message"].(map[string]any)
		c.curMessage = str(m, "id")
	case "content_block_start":
		block, _ := ev["content_block"].(map[string]any)
		switch str(block, "type") {
		case "text":
			it := c.addItem("Assistant")
			it.Status = "Running"
			c.streamText[c.curMessage] = append(c.streamText[c.curMessage], it)
			c.curBlock = it
		case "thinking":
			it := c.addItem("Thinking")
			it.Status = "Running"
			c.streamText[c.curMessage] = append(c.streamText[c.curMessage], it)
			c.curBlock = it
			c.status = "思考中…"
			c.dirtyHeader = true
		case "tool_use":
			c.curBlock = nil
			id := str(block, "id")
			name := str(block, "name")
			if id != "" && c.toolItems[id] == nil && name != "AskUserQuestion" && name != "ExitPlanMode" {
				it := c.addItem("Tool")
				it.Status = "Running"
				it.ToolUseID = id
				d := describeTool(name, nil)
				it.ToolKind, it.ToolName = d.Kind, d.Name
				c.toolItems[id] = it
			}
		default:
			c.curBlock = nil
		}
	case "content_block_delta":
		delta, _ := ev["delta"].(map[string]any)
		if c.curBlock == nil {
			return
		}
		switch str(delta, "type") {
		case "text_delta":
			c.curBlock.Text += str(delta, "text")
			c.touch(c.curBlock)
			if c.status != "回覆中…" {
				c.status = "回覆中…"
				c.dirtyHeader = true
			}
		case "thinking_delta":
			c.curBlock.Text += str(delta, "thinking")
			c.touch(c.curBlock)
		}
	case "content_block_stop":
		c.curBlock = nil
	}
}

// takeStream 取出這則訊息下一個還沒收尾的同種串流項目
func (c *Conv) takeStream(msgID, kind string) *Item {
	list := c.streamText[msgID]
	for i, it := range list {
		if it.Kind == kind {
			c.streamText[msgID] = append(list[:i:i], list[i+1:]...)
			return it
		}
	}
	return nil
}

func (h *Hub) onClaudeAssistant(c *Conv, msg map[string]any) {
	if isSubagent(msg) {
		return
	}
	m, _ := msg["message"].(map[string]any)
	msgID := str(m, "id")
	content, _ := m["content"].([]any)
	for _, b := range content {
		block, _ := b.(map[string]any)
		switch str(block, "type") {
		case "text":
			text := str(block, "text")
			it := c.takeStream(msgID, "Assistant")
			if it == nil {
				if strings.TrimSpace(text) == "" {
					continue
				}
				it = c.addItem("Assistant")
			}
			it.Text = text
			it.Status = "Done"
			it.HTML = render.Markdown(text)
			c.touch(it)
		case "thinking":
			text := str(block, "thinking")
			it := c.takeStream(msgID, "Thinking")
			if it == nil {
				if strings.TrimSpace(text) == "" {
					continue
				}
				it = c.addItem("Thinking")
			}
			it.Text = text
			it.Status = "Done"
			it.HTML = render.Markdown(text)
			c.touch(it)
		case "tool_use":
			h.onToolUse(c, block)
		}
	}
}

func (h *Hub) onToolUse(c *Conv, block map[string]any) {
	id := str(block, "id")
	name := str(block, "name")
	input, _ := block["input"].(map[string]any)
	if name == "AskUserQuestion" || name == "ExitPlanMode" {
		return // 卡片在 can_use_tool 時建立
	}
	if name == "TodoWrite" {
		it := c.addItem("Plan")
		it.Plan = parseTodos(input["todos"])
		c.toolItems[id] = it
		return
	}
	it := c.toolItems[id]
	if it == nil {
		it = c.addItem("Tool")
		it.Status = "Running"
		it.ToolUseID = id
		c.toolItems[id] = it
	}
	d := describeTool(name, input)
	it.ToolKind, it.ToolName, it.Title, it.Detail, it.FilePath, it.Diff, it.DiffStats = d.Kind, d.Name, d.Title, d.Detail, d.File, d.Diff, d.Stats
	c.touch(it)
	c.status = d.Name + "：" + truncate(d.Title, 80)
	c.dirtyHeader = true
	h.runToolStartHooks(c, it)
}

func (h *Hub) onClaudeUser(c *Conv, msg map[string]any) {
	if isSubagent(msg) {
		return
	}
	m, _ := msg["message"].(map[string]any)
	content, _ := m["content"].([]any)
	for _, b := range content {
		block, _ := b.(map[string]any)
		if str(block, "type") != "tool_result" {
			continue
		}
		it := c.toolItems[str(block, "tool_use_id")]
		if it == nil || it.Kind != "Tool" {
			continue
		}
		it.Output = truncateTail(c.subagentOutput(str(block, "tool_use_id"), toolResultText(block["content"])), 20000)
		if isErr, _ := block["is_error"].(bool); isErr {
			it.Status = "Failed"
		} else if it.Status != "Declined" {
			it.Status = "Done"
		}
		c.touch(it)
	}
}

func toolResultText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, p := range x {
			pm, _ := p.(map[string]any)
			if t := str(pm, "text"); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func truncateTail(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return fmt.Sprintf("⋯（前面省略 %d 字）\n", len(r)-n) + string(r[len(r)-n:])
}

func (h *Hub) onClaudeResult(c *Conv, msg map[string]any) {
	t := &c.x.claude
	// 插進這一輪的訊息還沒開始時到的 result 是前一則的（CLI 接著以插入的那則開下一輪）：不是這一輪的結尾
	if c.running && t.isResultForOtherTurn(str(msg, "user_message_uuid")) {
		return
	}
	c.curBlock = nil
	for _, list := range c.streamText {
		for _, it := range list {
			it.Status = "Done"
			c.touch(it)
		}
	}
	c.streamText = map[string][]*Item{}
	isErr, _ := msg["is_error"].(bool)
	outcome := outcomeCompleted
	switch {
	case c.stopping || t.interrupted:
		// 被停止的一輪（app 或 claude.ai 按停止）是 error_during_execution：顯示成已停止，不是失敗
		outcome = outcomeInterrupted
	case isErr || str(msg, "subtype") != "success":
		outcome = outcomeFailed
	}
	for _, it := range c.toolItems {
		if it.Status == "Running" && !c.x.bg.keepsCard(it) {
			if outcome == outcomeCompleted {
				it.Status = "Done"
			} else {
				it.Status = "Cancelled"
			}
			c.touch(it)
		}
	}
	c.toolItems = map[string]*Item{}
	if usage, ok := msg["usage"].(map[string]any); ok {
		in := num(usage["input_tokens"]) + num(usage["cache_creation_input_tokens"]) + num(usage["cache_read_input_tokens"])
		out := num(usage["output_tokens"])
		c.Meta.LastTurn = turnTokensText(in, out)
	} else if c.x.turnTokens.input+c.x.turnTokens.output > 0 {
		// 沒回報（停止、失敗）：用這一輪即時記到的，畫面不會跳回更早一輪（TurnTokenRules.Final）
		c.Meta.LastTurn = turnTokensText(c.x.turnTokens.input, c.x.turnTokens.output)
	}
	if outcome == outcomeFailed {
		text := str(msg, "result")
		if text == "" {
			if errs, ok := msg["errors"].([]any); ok && len(errs) > 0 {
				var parts []string
				for _, e := range errs {
					parts = append(parts, fmt.Sprint(e))
				}
				text = strings.Join(parts, "；")
			}
		}
		if text == "" {
			text = "這一輪失敗了（" + str(msg, "subtype") + "）"
		}
		c.errorItem(text)
	}
	t.begin("")
	if !c.running {
		c.changed()
		return
	}
	h.claudeResultHooks(c, msg, outcome)
	h.accountTurnCompleted(c.Meta.AccountID) // 10 秒後查一次用量
	h.finishTurn(c, outcome)
}

// claudeResultHandlers：一輪結束（result）時各功能要做的事（在 finishTurn 之前；可以改 outcome 之外的狀態）
var claudeResultHandlers []func(h *Hub, c *Conv, msg map[string]any, outcome string)

func registerClaudeResultHandler(f func(h *Hub, c *Conv, msg map[string]any, outcome string)) {
	claudeResultHandlers = append(claudeResultHandlers, f)
}

func (h *Hub) claudeResultHooks(c *Conv, msg map[string]any, outcome string) {
	for _, f := range claudeResultHandlers {
		f(h, c, msg, outcome)
	}
}

// turnTokensText：網頁認得的格式（fxrules.parseTurnTokens）
func turnTokensText(in, out int64) string {
	return fmt.Sprintf("輸入 %s・輸出 %s tokens", commas(in), commas(out))
}

func num(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	}
	return 0
}

func commas(n int64) string {
	s := fmt.Sprintf("%d", n)
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return string(out)
}

// viewing：有沒有 view 正在顯示這個對話
func (h *Hub) viewing(id string) bool {
	for v := range h.views {
		if v.visible[id] {
			return true
		}
	}
	return false
}

// ---- 核准、問卷、計畫確認（CLI 的 can_use_tool） ----

func (h *Hub) onClaudeControlRequest(c *Conv, msg map[string]any) {
	reqID := str(msg, "request_id")
	req, _ := msg["request"].(map[string]any)
	if str(req, "subtype") != "can_use_tool" {
		_ = c.sess.RespondError(reqID, "這個 app 還不支援 "+str(req, "subtype"))
		return
	}
	name := str(req, "tool_name")
	input, _ := req["input"].(map[string]any)
	suggestions, _ := req["permission_suggestions"].([]any)
	p := &pendingRequest{requestID: reqID, toolName: name, input: input, suggestions: suggestions}
	var it *Item
	switch name {
	case "AskUserQuestion":
		it = c.addItem("Question")
		it.Questions = parseQuestions(input)
		it.Answers = map[string][]string{}
	case "ExitPlanMode":
		it = c.addItem("PlanApproval")
		it.DetailHTML = render.Markdown(str(input, "plan"))
		it.ToolKind, it.ToolName, it.Title = "plan", "確認執行計畫", "代理已規劃好做法，請確認是否照計畫執行"
	default:
		it = c.addItem("Approval")
		d := describeTool(name, input)
		it.ToolKind, it.ToolName, it.Title, it.Detail, it.FilePath, it.Diff, it.DiffStats = d.Kind, d.Name, d.Title, d.Detail, d.File, d.Diff, d.Stats
		if len(suggestions) > 0 {
			it.CanAllowForSession = true
			it.AllowSessionLabel = "本對話都允許"
		}
	}
	it.Status = "Waiting"
	it.RequestID = reqID
	c.pending[it.ID] = p
	h.requestAttention(c, it, str(input, "plan"))
	c.status = "等你回應"
	if !h.viewing(c.Meta.ID) {
		c.unread = true
		switch it.Kind {
		case "Question":
			h.notify(c, "代理有問題要問你")
		case "PlanApproval":
			h.notify(c, "代理規劃好了，等你確認")
		default:
			h.notify(c, "要你核准："+it.ToolName+" "+truncate(it.Title, 60))
		}
	}
	c.changed()
}

func (claudeProvider) Approve(h *Hub, c *Conv, it *Item, p *pendingRequest, choice, message string) {
	if c.sess == nil {
		return
	}
	switch choice {
	case "allow", "allowSession":
		resp := map[string]any{"behavior": "allow", "updatedInput": orEmpty(p.input)}
		if choice == "allowSession" {
			var perms []any
			for _, s := range p.suggestions {
				sm, _ := s.(map[string]any)
				if sm == nil || str(sm, "type") == "setMode" {
					continue
				}
				cp := map[string]any{}
				for k, v := range sm {
					cp[k] = v
				}
				cp["destination"] = "session"
				perms = append(perms, cp)
			}
			if len(perms) > 0 {
				resp["updatedPermissions"] = perms
			}
		}
		_ = c.sess.Respond(p.requestID, resp)
		it.Status, it.Decision = "Done", choice
	default:
		text := "使用者拒絕了這個操作。不要改用其他方式繞過，請說明你原本要做什麼，並詢問使用者希望怎麼處理。"
		if strings.TrimSpace(message) != "" {
			text = "使用者拒絕了這個操作，並說明：「" + strings.TrimSpace(message) + "」。請依照使用者的說明調整做法。"
			it.Output = "你的說明：" + strings.TrimSpace(message)
		}
		_ = c.sess.Respond(p.requestID, map[string]any{"behavior": "deny", "message": text, "interrupt": false})
		it.Status, it.Decision = "Declined", "deny"
	}
	c.status = "思考中…"
	c.touch(it)
	c.changed()
}

func (claudeProvider) Answer(h *Hub, c *Conv, it *Item, p *pendingRequest, answers map[string][]string, skip bool) {
	if c.sess == nil {
		return
	}
	if skip {
		_ = c.sess.Respond(p.requestID, map[string]any{"behavior": "deny", "message": "使用者略過了這個問題，請依你的判斷繼續。", "interrupt": false})
		it.Status, it.Decision = "Done", "skip"
	} else {
		updated := map[string]any{}
		for k, v := range p.input {
			updated[k] = v
		}
		ans := map[string]any{}
		for q, vals := range answers {
			var clean []string
			for _, v := range vals {
				if s := strings.TrimSpace(v); s != "" {
					clean = append(clean, s)
				}
			}
			if len(clean) > 0 {
				ans[q] = strings.Join(clean, ", ")
			}
		}
		updated["answers"] = ans
		_ = c.sess.Respond(p.requestID, map[string]any{"behavior": "allow", "updatedInput": updated})
		it.Status, it.Decision, it.Answers = "Done", "answered", answers
	}
	c.status = "思考中…"
	c.touch(it)
	c.changed()
}

func (claudeProvider) ApprovePlan(h *Hub, c *Conv, it *Item, p *pendingRequest, choice, message string) {
	if c.sess == nil {
		return
	}
	switch choice {
	case "acceptEdits", "manual":
		_ = c.sess.Respond(p.requestID, map[string]any{"behavior": "allow", "updatedInput": orEmpty(p.input)})
		mode := "AcceptEdits"
		if choice == "manual" {
			mode = "Ask"
		}
		c.Meta.Permission = mode
		_ = c.sess.ControlAsync(map[string]any{"subtype": "set_permission_mode", "mode": claudePermission(mode)})
		it.Status, it.Decision = "Done", choice
	default:
		text := "使用者還不同意這個計畫，請繼續規劃，必要時用 AskUserQuestion 詢問使用者想調整的地方。"
		if strings.TrimSpace(message) != "" {
			text = "使用者還不同意這個計畫，並說明：「" + strings.TrimSpace(message) + "」。請依照說明修改計畫後再提出。"
			it.Output = "你的說明：" + strings.TrimSpace(message)
		}
		_ = c.sess.Respond(p.requestID, map[string]any{"behavior": "deny", "message": text, "interrupt": false})
		it.Status, it.Decision = "Done", "keepPlanning"
	}
	c.touch(it)
	c.changed()
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
