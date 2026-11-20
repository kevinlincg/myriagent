package agent

import (
	"fmt"
	"regexp"
	"strings"
)

// 子代理（Agent 工具；C# ClaudeStreamParser.ParseSubagent、AgentHub.Subagents.cs）：
//   - 子代理的訊息（parent_tool_use_id 是它所在的 Agent 工具）不畫成主對話的項目，過程（DescribeSubagentStep）一行一行接在那張 Agent 卡的輸出，
//     卡片的結果到了把過程放在結論前面；巢狀的子代理接在最外層的卡上。
//   - task_progress（每做一步）與 task_notification（結束）帶的用量放在標頭的 subagents（項目 id → {tokens, tools, ms, last, done}），
//     網頁畫在卡片的標題列。子代理常在背景跑到這一輪結束之後，所以 tool_use_id 對到的項目另外記著。

const (
	maxSubagentSteps  = 200
	maxSubagentLine   = 300
	maxSubagentError  = 160
	maxSubagentUsages = 30
)

type subagentUsage struct {
	itemID string
	tokens int64
	tools  int64
	ms     int64
	last   string
	done   bool
	seq    int64 // 更新的先後（最舊的先丟）
}

type subagentLog struct {
	lines []string
	total int
}

// subagentState：主對話畫了卡的 Agent 工具、巢狀子代理對到的最外層卡、各卡到目前的過程
type subagentState struct {
	roots map[string]string // 子代理自己呼叫的 Agent 工具 → 最外層那張卡
	logs  map[string]*subagentLog
	cards map[string]string // tool_use_id → 項目 id（一輪結束後還在背景跑的也找得到）
	seq   int64
}

func (c *Conv) subagentState() *subagentState {
	s := &c.x.sub
	if s.roots == nil {
		s.roots, s.logs, s.cards = map[string]string{}, map[string]*subagentLog{}, map[string]string{}
	}
	return s
}

var reWhitespace = regexp.MustCompile(`\s+`)

// oneLine：壓成一行，超過 max 截斷並加「…」
func oneLine(s string, max int) string {
	s = strings.TrimSpace(reWhitespace.ReplaceAllString(s, " "))
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimRight(string(r[:max]), " ") + "…"
}

// describeSubagentStep（ClaudeStreamRules.DescribeSubagentStep）：子代理一則訊息的過程行
func describeSubagentStep(msg map[string]any) []string {
	m, _ := msg["message"].(map[string]any)
	content, _ := m["content"].([]any)
	typ := str(msg, "type")
	var lines []string
	for _, b := range content {
		block, _ := b.(map[string]any)
		switch typ + "/" + str(block, "type") {
		case "assistant/tool_use":
			input, _ := block["input"].(map[string]any)
			d := describeTool(str(block, "name"), input)
			if t := oneLine(d.Title, maxSubagentLine); t != "" {
				lines = append(lines, "▸ "+d.Name+"："+t)
			} else {
				lines = append(lines, "▸ "+d.Name)
			}
		case "assistant/text":
			if t := oneLine(str(block, "text"), maxSubagentLine); t != "" {
				lines = append(lines, "💬 "+t)
			}
		case "assistant/thinking":
			if t := oneLine(str(block, "thinking"), maxSubagentLine); t != "" {
				lines = append(lines, "💭 思考："+t)
			}
		case "user/tool_result":
			if isErr, _ := block["is_error"].(bool); isErr {
				if e := oneLine(toolResultText(block["content"]), maxSubagentError); e != "" {
					lines = append(lines, "  ✗ "+e)
				} else {
					lines = append(lines, "  ✗ 失敗")
				}
			}
		}
	}
	return lines
}

// withSubagentTranscript：子代理結束時工具卡的輸出：過程在前、結論在後
func withSubagentTranscript(steps []string, total int, conclusion string) string {
	head := fmt.Sprintf("── 子代理執行紀錄（共 %d 項步驟）──", total)
	if omitted := total - len(steps); omitted > 0 {
		head = fmt.Sprintf("── 子代理執行紀錄（共 %d 項步驟，只列最後 %d 項）──", total, len(steps))
	}
	return head + "\n" + strings.Join(steps, "\n") + "\n\n── 子代理結論 ──\n" + conclusion
}

// subagentOutput：Agent 卡的結果到了：有過程就放在結論前面（claudeconv.go 的 onClaudeUser 呼叫）
func (c *Conv) subagentOutput(toolUseID, conclusion string) string {
	s := c.subagentState()
	log := s.logs[toolUseID]
	if log == nil || len(log.lines) == 0 {
		return conclusion
	}
	delete(s.logs, toolUseID)
	return withSubagentTranscript(log.lines, log.total, conclusion)
}

func init() {
	registerClaudeObserver(func(h *Hub, c *Conv, msg map[string]any) {
		s := c.subagentState()
		// 主對話的 Agent 卡（含一輪結束後還在背景跑的）：tool_use_id → 項目
		for id, it := range c.toolItems {
			if it.ToolKind == "agent" {
				s.cards[id] = it.ID
			}
		}
		switch str(msg, "type") {
		case "assistant", "user":
			if !isSubagent(msg) {
				return
			}
			parent := str(msg, "parent_tool_use_id")
			root := parent
			if r, ok := s.roots[parent]; ok {
				root = r
			}
			it := c.item(s.cards[root])
			if it == nil || it.Status != "Running" {
				return // 卡片已經有結果（背景子代理的結果一開始就回來）就不接
			}
			// 子代理自己又派了子代理：之後 parent 是這個工具的訊息也接在同一張卡上
			if str(msg, "type") == "assistant" {
				m, _ := msg["message"].(map[string]any)
				content, _ := m["content"].([]any)
				for _, b := range content {
					bm, _ := b.(map[string]any)
					if str(bm, "type") == "tool_use" && (str(bm, "name") == "Agent" || str(bm, "name") == "Task") && str(bm, "id") != "" {
						s.roots[str(bm, "id")] = root
					}
				}
			}
			lines := describeSubagentStep(msg)
			if len(lines) == 0 {
				return
			}
			log := s.logs[root]
			if log == nil {
				log = &subagentLog{}
				s.logs[root] = log
			}
			log.lines = append(log.lines, lines...)
			log.total += len(lines)
			if len(log.lines) > maxSubagentSteps {
				log.lines = log.lines[len(log.lines)-maxSubagentSteps:]
			}
			it.Output = truncateTail(it.Output+strings.Join(lines, "\n")+"\n", 20000)
			c.touch(it)
		case "system":
			sub := str(msg, "subtype")
			if sub != "task_progress" && sub != "task_notification" {
				return
			}
			toolUse := str(msg, "tool_use_id")
			usage, ok := msg["usage"].(map[string]any)
			if toolUse == "" || !ok {
				return
			}
			itemID := s.cards[toolUse]
			if itemID == "" {
				return
			}
			s.seq++
			u := &subagentUsage{itemID: itemID, tokens: num(usage["total_tokens"]), tools: num(usage["tool_uses"]), ms: num(usage["duration_ms"]), done: sub == "task_notification", seq: s.seq}
			if !u.done {
				u.last = strings.TrimSpace(str(msg, "last_tool_name"))
			}
			if c.x.subagents == nil {
				c.x.subagents = map[string]*subagentUsage{}
			}
			c.x.subagents[itemID] = u
			for len(c.x.subagents) > maxSubagentUsages {
				var oldest *subagentUsage
				for _, x := range c.x.subagents {
					if oldest == nil || x.seq < oldest.seq {
						oldest = x
					}
				}
				delete(c.x.subagents, oldest.itemID)
			}
			c.dirtyHeader = true
		}
	})
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if len(c.x.subagents) == 0 {
			return
		}
		out := map[string]any{}
		for id, u := range c.x.subagents {
			out[id] = map[string]any{"tokens": u.tokens, "tools": u.tools, "ms": u.ms, "last": nilIfEmpty(u.last), "done": u.done}
		}
		hd.Subagents = out
	})
}
