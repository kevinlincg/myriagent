package agent

import (
	"context"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/claude"
)

// Claude 對話的背景工作（C# 的 AgentHub.Background／TaskDetail／TaskStop／MoveToBackground 與 ClaudeStreamParser 的背景登記）：
// run_in_background 的指令、Monitor、背景子代理。以 CLI 的 system/background_tasks_changed 清單為準（取代式），
// task_started（is_backgrounded）與 task_notification 只當輔助。狀態放在 c.proc（Claude 對話不用它），跟著 claude 程序走：
// 程序換了（結束、重開）狀態就當成空的。
//
// 還沒移植（相依的部分還沒在 Go 版）：Codex 的背景指令、Grok／Antigravity 的背景工作回報、換帳戶時留守的舊程序（carried）、
// 背景工作結束後自動接續。這些在 Go 版的標頭都不會有 background。

// claudeBG 是一個 Claude 程序的背景工作登記表
type claudeBG struct {
	sess *claude.Session // 這份登記屬於哪個程序

	tasks      []string          // 存活的背景工作 task_id（照 CLI 回報的順序）
	tools      map[string]bgTool // task_id → 開始它的工具卡（TaskID、StopID 在輸出時才補）
	types      map[string]string // task_id → task_type（local_bash、local_agent…）
	starts     map[string]int64  // task_id → 第一次看到它的時間（毫秒）
	foreground map[string]bool   // 前景指令的 task_id（task_started 的 is_backgrounded 是 false）
	toolOf     map[string]string // task_id → tool_use_id
	movable    map[string]bool   // 已登記成前景工作的工具 tool_use_id：只有它們移得動

	stopping bool // 停止背景工作還在進行（連按只做一次）
	moving   bool // 移到背景的請求還在進行
}

func newClaudeBG(sess *claude.Session) *claudeBG {
	return &claudeBG{sess: sess, tools: map[string]bgTool{}, types: map[string]string{}, starts: map[string]int64{},
		foreground: map[string]bool{}, toolOf: map[string]string{}, movable: map[string]bool{}}
}

// claudeBGOf 取出（必要時建立）這個對話目前程序的背景登記；不是 Claude 的對話、沒有程序回 nil
func claudeBGOf(c *Conv) *claudeBG {
	if c == nil || c.Meta.Provider != "Claude" || c.sess == nil {
		return nil
	}
	st, _ := c.proc.(*claudeBG)
	if st == nil || st.sess != c.sess {
		st = newClaudeBG(c.sess)
		c.proc = st
	}
	return st
}

// toolCard 以 tool_use_id 找工具卡（串流中的在 toolItems，結束的對一輪的項目）
func (c *Conv) toolCard(toolUseID string) *Item {
	if toolUseID == "" {
		return nil
	}
	if it := c.toolItems[toolUseID]; it != nil {
		return it
	}
	for i := len(c.Items) - 1; i >= 0; i-- {
		if it := c.Items[i]; it.Kind == "Tool" && it.ToolUseID == toolUseID {
			return it
		}
	}
	return nil
}

// mapTool：把工作（task_id）對到開始它的工具卡（只對一次：之後的回報不改）
func (st *claudeBG) mapTool(c *Conv, taskID, toolUseID string) {
	if taskID == "" || toolUseID == "" {
		return
	}
	st.toolOf[taskID] = toolUseID
	if _, ok := st.tools[taskID]; ok {
		return
	}
	if it := c.toolCard(toolUseID); it != nil {
		st.tools[taskID] = bgTool{ToolName: it.ToolName, ToolKind: it.ToolKind, Title: it.Title, Detail: it.Detail}
	}
}

func (st *claudeBG) rememberType(taskID, taskType string) {
	if taskID != "" && taskType != "" {
		st.types[taskID] = taskType
	}
}

func (st *claudeBG) has(id string) bool {
	for _, t := range st.tasks {
		if t == id {
			return true
		}
	}
	return false
}

func (st *claudeBG) remove(id string) {
	for i, t := range st.tasks {
		if t == id {
			st.tasks = append(st.tasks[:i:i], st.tasks[i+1:]...)
			break
		}
	}
}

// bgTools：存活的背景工作對到的工具（依 CLI 的順序，對不到工具的不列）；每一個都能以 stop_task 停止（StopID 是 task_id）
func (st *claudeBG) bgTools() []bgTool {
	var out []bgTool
	for _, id := range st.tasks {
		t, ok := st.tools[id]
		if !ok {
			continue
		}
		if bgHasTaskOutput(st.types[id], t.ToolKind) {
			t.TaskID = id
		}
		t.StopID = id
		out = append(out, t)
	}
	return out
}

func (st *claudeBG) startList() []int64 {
	var out []int64
	for _, id := range st.tasks {
		if _, ok := st.tools[id]; ok {
			out = append(out, st.starts[id])
		}
	}
	return out
}

func strOf(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// onClaudeBackgroundSystem：onClaudeSystem 不認得的 system 訊息裡和背景工作有關的（呼叫時持有 h.mu）
func (h *Hub) onClaudeBackgroundSystem(c *Conv, msg map[string]any) {
	sub := strOf(msg, "subtype")
	if sub != "background_tasks_changed" && sub != "task_started" && sub != "task_notification" {
		return
	}
	st := claudeBGOf(c)
	if st == nil {
		return
	}
	before := len(st.tasks)
	switch sub {
	case "background_tasks_changed":
		// 所有存活背景工作的完整清單（取代式；E-11）：程序重開就清空，不必配對 started／notification
		list, _ := msg["tasks"].([]any)
		var ids []string
		seen := map[string]bool{}
		for _, t := range list {
			tm, _ := t.(map[string]any)
			id := strOf(tm, "task_id")
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
			st.mapTool(c, id, strOf(tm, "tool_use_id"))
			st.rememberType(id, strOf(tm, "task_type"))
			if st.starts[id] == 0 {
				st.starts[id] = nowMs()
			}
		}
		st.tasks = ids
		for id := range st.starts {
			if !seen[id] {
				delete(st.starts, id)
			}
		}
	case "task_started":
		id := strOf(msg, "task_id")
		backgrounded, hasFlag := msg["is_backgrounded"].(bool)
		toolUseID := strOf(msg, "tool_use_id")
		if id != "" && hasFlag && backgrounded && !st.has(id) {
			st.tasks = append(st.tasks, id)
			if st.starts[id] == 0 {
				st.starts[id] = nowMs()
			}
		} else if id != "" && hasFlag && !backgrounded {
			st.foreground[id] = true
			// 前景的工具登記好了才移得動（指令開始約 3 秒後才登記，子代理一開始就登記）
			if toolUseID != "" && !st.movable[toolUseID] {
				st.movable[toolUseID] = true
				c.dirtyHeader = true
			}
		}
		// 前景的也記下：跑久了被移到背景時 background_tasks_changed 會列著它
		st.mapTool(c, id, toolUseID)
		st.rememberType(id, strOf(msg, "task_type"))
	case "task_notification":
		id := strOf(msg, "task_id")
		if id == "" {
			return
		}
		st.remove(id)
		delete(st.tools, id)
		delete(st.types, id)
		delete(st.starts, id)
		delete(st.foreground, id)
		if tu := st.toolOf[id]; tu != "" {
			delete(st.movable, tu)
		}
		delete(st.toolOf, id)
	}
	if before != len(st.tasks) || sub == "background_tasks_changed" || sub == "task_notification" {
		c.dirtyHeader = true
		c.dirtyList = true
	}
}

func init() {
	// 一輪開始或結束：前景工作的登記作廢（下一輪的工具重新登記）
	registerTurnHook(func(h *Hub, c *Conv) { clearMovable(c) }, func(h *Hub, c *Conv) {
		clearMovable(c)
		// 這一輪結束時背景工作還在跑：清單與帳戶卡改成「等背景工作回報」
		if st := claudeBGOf(c); st != nil && len(st.tasks) > 0 {
			c.dirtyHeader = true
		}
	})
}

func clearMovable(c *Conv) {
	if st := claudeBGOf(c); st != nil && len(st.movable) > 0 {
		st.movable = map[string]bool{}
		st.foreground = map[string]bool{}
		c.dirtyHeader = true
	}
}

// bgWorkCount：這個對話存活的背景工作數（Claude；其他代理還沒移植）
func (h *Hub) bgWorkCount(c *Conv) int {
	if st := claudeBGOf(c); st != nil {
		return len(st.tasks)
	}
	if p := codexOf(c); p != nil {
		tools, _ := p.bgTools()
		return len(tools)
	}
	return 0
}

// hasBackgroundWork：這一輪結束了、背景工作還在跑（清單與帳戶卡的 background；執行中的不算）
func (h *Hub) hasBackgroundWork(c *Conv) bool {
	return !c.Meta.IsDraft && !c.running && h.bgWorkCount(c) > 0
}

// headerBackground：標頭的 background（沒有背景工作是 nil）
func (h *Hub) headerBackground(c *Conv) any {
	st := claudeBGOf(c)
	if p := codexOf(c); p != nil && !c.Meta.IsDraft {
		tools, starts := p.bgTools()
		if v := bgView(len(tools), tools, starts, c.startedAt); v != nil {
			return v
		}
		return nil
	}
	if st == nil || c.Meta.IsDraft || len(st.tasks) == 0 {
		return nil
	}
	v := bgView(len(st.tasks), st.bgTools(), st.startList(), c.startedAt)
	if v == nil {
		return nil
	}
	return v
}

// canMoveToBackground：前景有能移到背景的工作：CLI 已登記的執行中指令或子代理
func (h *Hub) canMoveToBackground(c *Conv) bool {
	st := claudeBGOf(c)
	if st == nil || !c.running || c.Meta.IsDraft || st.moving || len(st.movable) == 0 {
		return false
	}
	for id := range st.movable {
		if it := c.toolItems[id]; it != nil && it.Status == "Running" && (it.ToolKind == "bash" || it.ToolKind == "agent") {
			return true
		}
	}
	return false
}

func init() {
	registerCommand("taskDetail", cmdTaskDetail)
	registerCommand("taskStop", cmdTaskStop)
	registerCommand("backgroundTasks", cmdBackgroundTasks)
}

// ---- taskDetail ----

const taskOutputMaxChars = 200_000

// cmdTaskDetail：等背景工作回報那一行的「詳細」：這個背景工作在做什麼、指令全文、目前的輸出，結果只回給問的視窗。
// 只認目前回報的背景工作；背景工作屬於活著的程序，沒有程序不開新的
func cmdTaskDetail(h *Hub, v *View, c *Conv, msg map[string]any) {
	key := str(msg, "key")
	if c == nil || c.Meta.IsDraft || key == "" {
		return
	}
	reply := map[string]any{"type": "taskDetail", "conversationId": c.Meta.ID, "requestId": msg["requestId"], "key": key}
	st := claudeBGOf(c)
	var tool *bgTool
	if st != nil {
		for _, t := range st.bgTools() {
			if bgTaskKey(t) == key {
				t := t
				tool = &t
				break
			}
		}
	}
	if tool == nil {
		reply["error"] = "這個背景工作已經結束了"
		h.sendTo(v, reply)
		return
	}
	d := describeBackground(*tool)
	reply["carried"] = nil
	reply["tool"] = tool.ToolName
	reply["title"] = tool.Title
	reply["explain"] = d.Explain
	reply["agentNote"] = nilIfEmpty(d.AgentNote)
	reply["content"] = nilIfEmpty(d.Content)
	reply["contentLabel"] = d.ContentLabel
	if tool.TaskID == "" {
		reply["outputNote"] = bgNoOutputNote(c.Meta.Provider, tool.ToolKind)
		h.sendTo(v, reply)
		return
	}
	// get_task_output 要等 CLI 回應：放到 goroutine，回來時自己拿鎖
	sess, convID := st.sess, c.Meta.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		resp, err := sess.Control(ctx, map[string]any{"subtype": "get_task_output", "task_id": tool.TaskID})
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.convs[convID] == nil || v.closed {
			return
		}
		if err != nil {
			reply["outputNote"] = taskOutputError(err)
		} else {
			out, total, truncated := parseTaskOutput(resp)
			reply["output"], reply["totalBytes"], reply["truncated"] = out, total, truncated
		}
		h.sendTo(v, reply)
		h.kick()
	}()
}

func taskOutputError(err error) string {
	if err == context.DeadlineExceeded {
		return "Claude 沒有回應（逾時或程序已結束）"
	}
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return "取不到這個背景工作的輸出"
	}
	return msg
}

// parseTaskOutput：get_task_output 的回應 {output, total_bytes, truncated}；超過上限只留尾端（算截掉）
func parseTaskOutput(resp map[string]any) (output string, total int64, truncated bool) {
	output, _ = resp["output"].(string)
	total = int64(len([]byte(output)))
	if f, ok := resp["total_bytes"].(float64); ok {
		total = int64(f)
	}
	truncated, _ = resp["truncated"].(bool)
	if r := []rune(output); len(r) > taskOutputMaxChars {
		output = string(r[len(r)-taskOutputMaxChars:])
		truncated = true
	}
	return output, total, truncated
}

// ---- taskStop ----

// cmdTaskStop：等背景工作回報那一行的「停止」：帶 stopId 停一個，不帶是全部。只認目前回報的背景工作；
// 停了就在對話加一則提示（代理不會因此自動接著處理），沒停掉的原因只提示送指令的視窗
func cmdTaskStop(h *Hub, v *View, c *Conv, msg map[string]any) {
	st := claudeBGOf(c)
	if c == nil || c.Meta.IsDraft || (st != nil && st.stopping) {
		return
	}
	if st == nil || len(st.tasks) == 0 {
		h.toast(v, "背景工作已經結束了")
		return
	}
	stopID := str(msg, "stopId")
	var ids []string
	var tool *bgTool
	if stopID != "" {
		for _, t := range st.bgTools() {
			if t.StopID == stopID {
				t := t
				tool = &t
				ids = []string{stopID}
				break
			}
		}
		if tool == nil {
			h.toast(v, "這個背景工作已經結束了")
			return
		}
	} else {
		ids = append(ids, st.tasks...)
	}
	toolsOf := map[string]bgTool{}
	for _, t := range st.bgTools() {
		toolsOf[t.StopID] = t
	}
	st.stopping = true
	sess, convID, total := st.sess, c.Meta.ID, len(ids)
	go func() {
		stopped := map[string]bool{}
		var firstErr string
		for _, id := range ids {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_, err := sess.Control(ctx, map[string]any{"subtype": "stop_task", "task_id": id})
			cancel()
			if err == nil {
				stopped[id] = true
			} else if firstErr == "" {
				firstErr = strings.TrimSpace(err.Error())
				if err == context.DeadlineExceeded || firstErr == "" {
					firstErr = "Claude 沒有回應（逾時或程序已結束）"
				}
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		st.stopping = false
		live := h.convs[convID]
		if live == nil || live != c {
			return
		}
		if len(stopped) > 0 {
			var stoppedTools []bgTool
			for _, id := range ids {
				if t, ok := toolsOf[id]; ok && stopped[id] {
					stoppedTools = append(stoppedTools, t)
				}
			}
			count := total // 全部停止時是停止的個數（含對不到工具的）；停一個是 1
			if tool != nil {
				count = 1
			}
			c.notice(h, "backgroundTask", bgStoppedNotice(count, stoppedTools))
			c.needSave = true
			c.dirtyHeader = true
		}
		if firstErr != "" {
			text := "沒有停止背景工作：" + firstErr
			if len(stopped) > 0 {
				text = "有背景工作沒有停止：" + firstErr
			}
			h.toastLevel(v, text, "error")
		}
	}()
}

// ---- backgroundTasks（移到背景） ----

// cmdBackgroundTasks：把執行中的前景指令與子代理移到背景（同終端機的 Ctrl+B）：被移走的工具立刻以「在背景執行」結束、這一輪接著做
func cmdBackgroundTasks(h *Hub, v *View, c *Conv, msg map[string]any) {
	st := claudeBGOf(c)
	if c == nil || c.Meta.IsDraft || (st != nil && st.moving) {
		return
	}
	if !h.canMoveToBackground(c) {
		h.toast(v, "目前沒有可以移到背景的指令或子代理")
		return
	}
	st.moving = true
	c.dirtyHeader = true
	sess, convID := st.sess, c.Meta.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		resp, err := sess.Control(ctx, map[string]any{"subtype": "background_tasks"})
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		st.moving = false
		if h.convs[convID] != c {
			return
		}
		c.dirtyHeader = true
		var problem string
		switch {
		case err != nil:
			problem = strings.TrimSpace(err.Error())
			if err == context.DeadlineExceeded || problem == "" {
				problem = "Claude 沒有回應（逾時或程序已結束）"
			}
		default:
			// 實測回 {backgrounded: true}；沒有前景工作可移（剛好結束了）時是 false
			if b, ok := resp["backgrounded"].(bool); ok && !b {
				problem = "目前沒有可以移到背景的指令或子代理"
			}
		}
		if problem != "" {
			h.toastLevel(v, "沒有移到背景："+problem, "error")
		}
	}()
}
