package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// 背景工作（C# AgentHub.Background.cs、TaskStop.cs、TaskDetail.cs、MoveToBackground.cs、BackgroundWorkRules、BackgroundTaskDetailRules）：
// 代理以 run_in_background 開始的指令、背景子代理、Monitor。CLI 以 background_tasks_changed 回報存活的完整清單（取代式），
// task_started 以 tool_use_id 對到工具卡。這一輪結束了它們還在跑，完成後 CLI 自己開一輪告訴模型（claudeturn.go 的 startCliTurn）。
// 只在記憶體；程序結束或關閉時清掉。

const maxBackgroundTasks = 5

type backgroundState struct {
	ids        []string          // 存活的背景工作（task_id，回報的順序）
	taskTool   map[string]string // task_id → tool_use_id
	taskType   map[string]string // task_id → task_type（local_bash、local_agent…）
	foreground map[string]bool   // 前景指令的 task_id（結束時不是背景工作完成）
	cards      map[string]string // tool_use_id → 工具卡的項目 id（這個程序畫過的）
	starts     map[string]int64  // task_id → 第一次回報的時間
	since      int64             // 這個程序開始有背景工作的時間
	stopping   bool
}

func (b *backgroundState) count() int { return len(b.ids) }

func (b *backgroundState) keepsCard(it *Item) bool { return false }

func (b *backgroundState) init() {
	if b.taskTool == nil {
		b.taskTool, b.taskType, b.foreground, b.cards, b.starts = map[string]string{}, map[string]string{}, map[string]bool{}, map[string]string{}, map[string]int64{}
	}
}

// bgTool：一個背景工作是由哪個工具開始的（AgentBackgroundTool）
type bgTool struct {
	TaskID, StopID     string
	ToolName, ToolKind string
	Title, Detail      string
	start              int64
	hasOutput          bool
}

// tools：對到工具卡的存活背景工作（回報的順序）
func (h *Hub) backgroundTools(c *Conv) []bgTool {
	b := &c.x.bg
	var out []bgTool
	for _, id := range b.ids {
		toolUse := b.taskTool[id]
		it := c.item(b.cards[toolUse])
		if toolUse == "" || it == nil {
			continue
		}
		t := bgTool{TaskID: id, StopID: id, ToolName: it.ToolName, ToolKind: it.ToolKind, Title: it.Title, Detail: it.Detail, start: b.starts[id]}
		tt := b.taskType[id]
		if tt != "" {
			t.hasOutput = strings.HasPrefix(strings.ToLower(tt), "local_bash") || strings.Contains(strings.ToLower(tt), "monitor")
		} else {
			t.hasOutput = it.ToolKind == "bash"
		}
		out = append(out, t)
	}
	return out
}

// textFirstLine（TextRules.FirstLine）：第一個非空白行，最多 200 字
func textFirstLine(s string) string {
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return truncateNoDots(l, 200)
		}
	}
	return ""
}

func truncateNoDots(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// taskKey（BackgroundTaskDetailRules.Key）：工具名稱＋一行摘要的 SHA-256 前 12 碼，前面加 t
func taskKey(t bgTool) string {
	sum := sha256.Sum256([]byte(t.ToolName + "\n" + textFirstLine(t.Title)))
	return "t" + hex.EncodeToString(sum[:6])
}

// backgroundView（BackgroundWorkRules.View）：標頭的 background；沒有背景工作是 nil
func backgroundView(count int, tools []bgTool, since int64) map[string]any {
	if count < 1 {
		return nil
	}
	tasks := []any{}
	listed := map[string]map[string]any{}
	var earliest int64
	for _, t := range tools {
		if t.start > 0 && (earliest == 0 || t.start < earliest) {
			earliest = t.start
		}
		title := textFirstLine(t.Title)
		key := t.ToolName + "\n" + title
		if prev, ok := listed[key]; ok {
			if s, _ := prev["startedAt"].(int64); t.start > 0 && (s == 0 || t.start < s) {
				prev["startedAt"] = t.start
			}
			continue
		}
		if len(tasks) == maxBackgroundTasks {
			listed[key] = map[string]any{}
			continue
		}
		item := map[string]any{"key": taskKey(t), "tool": t.ToolName, "title": nilIfEmpty(title), "startedAt": nilIfZero(t.start)}
		if t.hasOutput {
			item["taskId"] = t.TaskID
		}
		if t.StopID != "" {
			item["stopId"] = t.StopID
		}
		tasks = append(tasks, item)
		listed[key] = item
	}
	started := earliest
	if started == 0 {
		started = since
	}
	return map[string]any{"count": count, "startedAt": nilIfZero(started), "tasks": tasks}
}

func nilIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func init() {
	registerClaudeObserver(func(h *Hub, c *Conv, msg map[string]any) {
		b := &c.x.bg
		b.init()
		switch str(msg, "type") {
		case "assistant", "stream_event":
			// 記下主對話畫過的工具卡（task_started 以 tool_use_id 對到它）
			for id, it := range c.toolItems {
				b.cards[id] = it.ID
			}
			return
		case "system":
		default:
			return
		}
		for id, it := range c.toolItems {
			b.cards[id] = it.ID
		}
		changed := false
		switch str(msg, "subtype") {
		case "background_tasks_changed":
			tasks, _ := msg["tasks"].([]any)
			var ids []string
			for _, t := range tasks {
				tm, _ := t.(map[string]any)
				id := str(tm, "task_id")
				if id == "" {
					continue
				}
				ids = append(ids, id)
				if tu := str(tm, "tool_use_id"); tu != "" {
					b.taskTool[id] = tu
				}
				if tt := str(tm, "task_type"); tt != "" {
					b.taskType[id] = tt
				}
			}
			b.setIDs(ids)
			changed = true
		case "task_started":
			id := str(msg, "task_id")
			if id == "" {
				return
			}
			if tu := str(msg, "tool_use_id"); tu != "" {
				b.taskTool[id] = tu
			}
			if tt := str(msg, "task_type"); tt != "" {
				b.taskType[id] = tt
			}
			if bg, ok := msg["is_backgrounded"].(bool); ok {
				if bg && !contains(b.ids, id) {
					b.setIDs(append(append([]string{}, b.ids...), id))
				} else if !bg {
					b.foreground[id] = true
				}
			}
			changed = true
		case "task_notification":
			id := str(msg, "task_id")
			if id == "" {
				return
			}
			delete(b.foreground, id)
			var rest []string
			for _, x := range b.ids {
				if x != id {
					rest = append(rest, x)
				}
			}
			b.setIDs(rest)
			changed = true
		}
		if changed {
			c.dirtyHeader = true
			c.dirtyList = true
		}
	})
	claudeProcessGoneHooks = append(claudeProcessGoneHooks, func(c *Conv) {
		if c.x.bg.count() > 0 {
			c.dirtyHeader = true
			c.dirtyList = true
		}
		c.x.bg = backgroundState{}
	})
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if c.Meta.IsDraft || c.x.bg.count() == 0 {
			return
		}
		hd.Background = backgroundView(c.x.bg.count(), h.backgroundTools(c), c.x.bg.since)
	})
	// 能不能移到背景：執行中、前景有指令或子代理在跑（Header.canBackground）
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if !c.running || c.Meta.Provider != "Claude" || c.sess == nil {
			return
		}
		for id := range c.x.claude.toolsRunning {
			if it := c.toolItems[id]; it != nil && it.Status == "Running" && (it.ToolKind == "bash" || it.ToolKind == "agent") {
				hd.CanBackground = true
				return
			}
		}
	})
	registerCommand("taskStop", func(h *Hub, v *View, c *Conv, msg map[string]any) { h.taskStop(v, c, str(msg, "stopId")) })
	registerCommand("taskDetail", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.taskDetail(v, c, str(msg, "key"), msg["requestId"])
	})
	registerCommand("backgroundTasks", func(h *Hub, v *View, c *Conv, msg map[string]any) { h.moveToBackground(v, c, str(msg, "toolUseId")) })
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// setIDs 換成新的存活清單；新出現的記下開始時間
func (b *backgroundState) setIDs(ids []string) {
	now := nowMs()
	for _, id := range ids {
		if b.starts[id] == 0 {
			b.starts[id] = now
		}
	}
	for id := range b.starts {
		if !contains(ids, id) {
			delete(b.starts, id)
		}
	}
	if len(b.ids) == 0 && len(ids) > 0 {
		b.since = now
	}
	if len(ids) == 0 {
		b.since = 0
	}
	b.ids = ids
}

// taskStop：停止一個（stopId）或全部背景工作（stop_task；CLI 不為此開一輪）
func (h *Hub) taskStop(v *View, c *Conv, stopID string) {
	if c == nil || c.Meta.IsDraft || c.x.bg.stopping {
		return
	}
	if c.x.bg.count() == 0 || c.sess == nil || !c.sess.Alive() {
		h.toast(v, "背景工作已經結束了")
		return
	}
	tools := h.backgroundTools(c)
	var ids []string
	var stoppedTools []bgTool
	count := c.x.bg.count()
	if stopID != "" {
		for _, t := range tools {
			if t.StopID == stopID {
				ids, stoppedTools, count = []string{t.TaskID}, []bgTool{t}, 1
			}
		}
		if len(ids) == 0 {
			h.toast(v, "這個背景工作已經結束了")
			return
		}
	} else {
		ids = append(ids, c.x.bg.ids...)
		stoppedTools = tools
	}
	c.x.bg.stopping = true
	sess, convID := c.sess, c.Meta.ID
	go func() {
		stopped := 0
		var firstErr string
		for _, id := range ids {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_, err := sess.Control(ctx, map[string]any{"subtype": "stop_task", "task_id": id})
			cancel()
			if err == nil {
				stopped++
			} else if firstErr == "" {
				firstErr = err.Error()
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		c := h.convs[convID]
		if c == nil {
			return
		}
		c.x.bg.stopping = false
		if stopped > 0 {
			c.notice(h, "backgroundTask", stoppedBackgroundNotice(count, stoppedTools))
		}
		if firstErr != "" {
			if stopped > 0 {
				h.toast(v, "有背景工作沒有停止："+firstErr)
			} else {
				h.toast(v, "沒有停止背景工作："+firstErr)
			}
		}
	}()
}

// stoppedBackgroundNotice（BackgroundWorkRules.StoppedNotice）
func stoppedBackgroundNotice(count int, tools []bgTool) string {
	var labels []string
	for _, t := range tools {
		name := strings.TrimSpace(t.ToolName)
		if name == "" {
			name = "工具"
		}
		label := name
		if title := textFirstLine(t.Title); title != "" {
			label = name + "：" + title
		}
		if !contains(labels, label) {
			labels = append(labels, label)
		}
		if len(labels) == maxBackgroundTasks {
			break
		}
	}
	head := "已強制停止背景工作"
	if count > 1 {
		head = fmt.Sprintf("已強制停止 %d 個背景工作", count)
	}
	list := ""
	if len(labels) > 0 {
		list = "：" + strings.Join(labels, "、")
		if count > len(labels) {
			list += " 等"
		}
	}
	return head + list + "（代理不會自動接著處理）。"
}

// taskDetail：背景工作在做什麼、指令或交代的內容與目前的輸出（get_task_output；只回給問的視窗）
func (h *Hub) taskDetail(v *View, c *Conv, key string, requestID any) {
	if c == nil || c.Meta.IsDraft || key == "" {
		return
	}
	reply := map[string]any{"type": "taskDetail", "conversationId": c.Meta.ID, "requestId": requestID, "key": key}
	var tool *bgTool
	for _, t := range h.backgroundTools(c) {
		if taskKey(t) == key {
			t := t
			tool = &t
			break
		}
	}
	if tool == nil || c.sess == nil || !c.sess.Alive() {
		reply["error"] = "這個背景工作已經結束了"
		h.sendTo(v, reply)
		return
	}
	explain, note, content, label := describeBackgroundTask(*tool)
	reply["tool"], reply["title"], reply["explain"], reply["agentNote"], reply["content"], reply["contentLabel"] = tool.ToolName, tool.Title, explain, nilIfEmpty(note), nilIfEmpty(content), label
	if !tool.hasOutput {
		if tool.ToolKind == "agent" {
			reply["outputNote"] = "子代理沒有即時的輸出，做完時結果會交給代理。"
		} else {
			reply["outputNote"] = "這個背景工作沒有即時的輸出。"
		}
		h.sendTo(v, reply)
		return
	}
	sess, taskID := c.sess, tool.TaskID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		resp, err := sess.Control(ctx, map[string]any{"subtype": "get_task_output", "task_id": taskID})
		cancel()
		if err != nil {
			reply["outputNote"] = err.Error()
		} else {
			out := str(resp, "output")
			total := num(resp["total_bytes"])
			if total == 0 {
				total = int64(len(out))
			}
			truncated, _ := resp["truncated"].(bool)
			if r := []rune(out); len(r) > 200_000 {
				out, truncated = string(r[len(r)-200_000:]), true
			}
			reply["output"], reply["totalBytes"], reply["truncated"] = out, total, truncated
		}
		h.mu.Lock()
		h.sendTo(v, reply)
		h.mu.Unlock()
	}()
}

// moveToBackground：前景的指令與子代理移到背景（background_tasks；等於終端機的 Ctrl+B）
func (h *Hub) moveToBackground(v *View, c *Conv, toolUseID string) {
	if c == nil || c.sess == nil || !c.sess.Alive() {
		if c != nil {
			h.toast(v, "Claude 程序已經結束了")
		}
		return
	}
	if !c.running {
		h.toast(v, "這一輪已經結束了")
		return
	}
	req := map[string]any{"subtype": "background_tasks"}
	if toolUseID != "" {
		req["tool_use_id"] = toolUseID
	}
	sess := c.sess
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		resp, err := sess.Control(ctx, req)
		cancel()
		msg := ""
		switch {
		case err != nil:
			msg = err.Error()
		case resp["backgrounded"] == false:
			msg = "目前沒有可以移到背景的指令或子代理"
		}
		if msg != "" {
			h.mu.Lock()
			h.toast(v, msg)
			h.mu.Unlock()
		}
	}()
}

// describeBackgroundTask（BackgroundTaskDetailRules.Describe）：白話說明、代理寫的說明、內容與內容的標題
func describeBackgroundTask(t bgTool) (explain, note, content, label string) {
	title := textFirstLine(t.Title)
	switch t.ToolKind {
	case "agent":
		if title != "" {
			explain = "子代理（另一個代理）在背景處理「" + title + "」"
		} else {
			explain = "子代理（另一個代理）在背景處理一件工作"
		}
		return explain + "，做完會把結果交給這個對話的代理。", "", strings.TrimSpace(t.Detail), "交代給子代理的工作"
	case "bash":
		note, cmd := splitCommand(t.Detail, t.Title)
		return explainCommand(cmd), note, cmd, "指令"
	}
	what := "一件工作"
	if title != "" {
		what = "「" + title + "」"
	}
	switch {
	case t.ToolName == "Monitor":
		explain = "持續監看" + what + "的輸出，有新的事件就通知代理；通常要停止才會結束。"
	case strings.Contains(t.ToolName, "排程") || strings.Contains(t.ToolName, "計時"):
		explain = "排定的計時或排程：時間到了會叫代理處理" + what + "。"
	default:
		explain = "代理以「" + t.ToolName + "」在背景執行" + what + "，完成後代理會接著處理。"
	}
	return explain, "", strings.TrimSpace(t.Detail), "內容"
}

// splitCommand：指令卡的說明是「description＋空行＋指令」（describeTool）：拆成代理寫的說明與指令全文
func splitCommand(detail, title string) (string, string) {
	if strings.TrimSpace(detail) == "" {
		return "", strings.TrimSpace(title)
	}
	first := textFirstLine(title)
	if i := strings.Index(detail, "\n\n"); i > 0 && first != "" {
		rest := detail[i+2:]
		if textFirstLine(rest) == first {
			return strings.TrimSpace(detail[:i]), strings.TrimSpace(rest)
		}
	}
	return "", strings.TrimSpace(detail)
}

var (
	reDevServer = regexp.MustCompile(`(?i)\b(npm|pnpm|yarn|bun)\s+(run\s+)?(dev|start|serve|preview)\b|\bvite(\s|$)|\bnext\s+(dev|start)\b|\bdotnet\s+(watch|run)\b|\bhttp\.server\b|\buvicorn\b|\bflask\s+run\b|\bng\s+serve\b|\bwebpack(-dev-server|\s+serve)\b|\b(hugo|jekyll)\s+serve|\brails\s+s(erver)?\b|\bdocker(-|\s+)compose\s+up\b|\bnodemon\b|\bhttp-server\b|\bnpx\s+serve\b`)
	reWatch     = regexp.MustCompile(`(?i)\btail\s+(-\w*f|--follow)\b|\bGet-Content\b.*-Wait\b|\bwatch\s|--watch\b|\binotifywait\b`)
	reTest      = regexp.MustCompile(`(?i)\b(dotnet|go|cargo|mvn|gradlew?|deno|bun)\s+test\b|\b(npm|pnpm|yarn)\s+(run\s+)?test|\bpytest\b|\bjest\b|\bvitest\b|\bmocha\b|\bnode\s+--test\b|\bplaywright\s+test\b|\bphpunit\b|\brspec\b|\bctest\b|\bunittest\b`)
	reBuild     = regexp.MustCompile(`(?i)\bdotnet\s+(build|publish|pack|msbuild)\b|\bmsbuild\b|\b(npm|pnpm|yarn|bun)\s+(run\s+)?build\b|\btsc\b|\bcargo\s+build\b|\bgo\s+build\b|\bc?make\b|\bgradlew?\s+(build|assemble)|\bmvn\s+(package|install|compile|verify)\b|\bwebpack\b`)
	reInstall   = regexp.MustCompile(`(?i)\b(npm|pnpm|yarn|bun)\s+(install|i|add|ci)\b|\bpip3?\s+install\b|\buv\s+(pip|sync|add)\b|\bdotnet\s+(restore|tool\s+install)\b|\b(winget|choco|scoop|apt|apt-get|brew)\s+install\b`)
	reDeploy    = regexp.MustCompile(`(?i)deploy|\bgit\s+push\b|\bscp\b|\brsync\b|\bnpm\s+publish\b|\bkubectl\s+apply\b|\bterraform\s+apply\b|Publish-`)
	reWait      = regexp.MustCompile(`(?i)\b(sleep|Start-Sleep)\b|\btimeout\s+/t\b|\buntil\b.*\bdo\b|\bwhile\b.*\b(sleep|Start-Sleep)\b|\bping\s+(-n|-c)\s+\d+`)
	reNetwork   = regexp.MustCompile(`(?i)\b(curl|wget|Invoke-WebRequest|Invoke-RestMethod|iwr|irm)\b|\bgit\s+(clone|fetch|pull)\b`)
	reScript    = regexp.MustCompile(`(?i)\b(?:python3?|py|node|deno|bun|tsx|ts-node|pwsh|powershell(?:\.exe)?|bash|sh|ruby|php)\b[^;&|]*?\s"?([^\s"]+\.(?:py|js|mjs|cjs|ts|ps1|sh|rb|php))\b`)
)

// explainCommand（BackgroundTaskDetailRules.ExplainCommand）：依指令的樣子寫一句白話的說明
func explainCommand(cmd string) string {
	switch {
	case reDevServer.MatchString(cmd):
		return "啟動開發伺服器或其他會一直執行的程式（例如網站的預覽），通常要停止才會結束。"
	case reWatch.MatchString(cmd):
		return "持續監看檔案或記錄的變化（有改動就重新執行或印出來），通常要停止才會結束。"
	case reTest.MatchString(cmd):
		return "執行測試，跑完會得到通過或失敗的結果，代理會接著看結果。"
	case reBuild.MatchString(cmd):
		return "建置專案（編譯、打包），完成後代理會接著處理。"
	case reInstall.MatchString(cmd):
		return "安裝或還原套件，完成後代理會接著處理。"
	case reDeploy.MatchString(cmd):
		return "部署或上傳到別的地方，完成後代理會接著處理；中途停止可能讓對方停在做到一半的狀態。"
	case reWait.MatchString(cmd):
		return "等待一段時間，或反覆檢查某個條件、成立了才結束（輪詢），結束時代理會接著處理。"
	case reNetwork.MatchString(cmd):
		return "下載或連到網路服務，完成後代理會接著處理。"
	}
	if m := reScript.FindStringSubmatch(cmd); m != nil {
		return "執行腳本 " + filepath.Base(m[1]) + "，完成後代理會接著處理。"
	}
	return "在背景執行指令，完成後代理會接著處理。"
}
