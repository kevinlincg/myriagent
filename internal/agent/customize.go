package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// Claude 對話的主代理、輸出風格與持續目標（C# AgentHub.ClaudeCustomizations.cs、ClaudeCustomizationRules、AgentHub.Goal.cs、ClaudeGoalRules）：
//   - 清單是各帳戶上次 CLI 在 initialize 回報的（agents、available_output_styles）；主代理只在啟動時套用（換了下一則訊息重開程序、續接同一個 session），
//     輸出風格對活著的程序以 apply_flag_settings 立即套用（沒套上的、改回「照設定」的下一次啟動生效）
//   - /goal 是程序的 Stop hook：每一輪結束時讀逐字稿尾端最後一筆 goal_status（只看這個程序啟動之後寫的），還沒達成就放在標頭

type claudeCaps struct {
	agents []Option
	styles []string
}

const defaultMainAgent = "claude"

// validAgentName：外掛的帶命名空間（autopilot:debugger），只收英數字與 . _ - :，最多 128 字
func validAgentName(n string) bool {
	if strings.TrimSpace(n) == "" || len(n) > 128 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-:", r)) {
			return false
		}
	}
	return true
}

// normalizeAgent：空字串、"default"、內建的 "claude" 都是預設主代理（不帶 --agent）
func normalizeAgent(a string) string {
	a = strings.TrimSpace(a)
	if a == "" || strings.EqualFold(a, "default") || a == defaultMainAgent {
		return ""
	}
	return a
}

func (h *Hub) applyClaudeCaps(accountID string, resp map[string]any) {
	if h.x.claudeCaps == nil {
		h.x.claudeCaps = map[string]*claudeCaps{}
	}
	caps := &claudeCaps{}
	if list, ok := resp["agents"].([]any); ok {
		seen := map[string]bool{}
		for _, x := range list {
			m, _ := x.(map[string]any)
			name := strings.TrimSpace(str(m, "name"))
			if !validAgentName(name) || name == defaultMainAgent || seen[name] {
				continue
			}
			seen[name] = true
			caps.agents = append(caps.agents, Option{Value: name, Label: name, Description: oneLine(str(m, "description"), 300)})
		}
	}
	if list, ok := resp["available_output_styles"].([]any); ok {
		for _, x := range list {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				caps.styles = append(caps.styles, s)
			}
		}
	}
	h.x.claudeCaps[accountID] = caps
	for _, c := range h.convs {
		if c.Meta.AccountID == accountID {
			c.dirtyHeader = true
		}
	}
}

func (h *Hub) capsOf(accountID string) *claudeCaps {
	if c := h.x.claudeCaps[accountID]; c != nil {
		return c
	}
	return &claudeCaps{}
}

// restartWhenIdle：要以新的設定重開程序（主代理、改回照設定的輸出風格）：閒置時現在關掉，執行中等這一輪結束
func (h *Hub) restartWhenIdle(c *Conv) {
	if !h.alive(c) {
		return
	}
	if c.running {
		c.x.restartAfterTurn = true
		return
	}
	h.closeSession(c)
}

func init() {
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		if c.x.restartAfterTurn {
			c.x.restartAfterTurn = false
			h.closeSession(c)
		}
	})
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if c.Meta.Provider != "Claude" {
			return
		}
		caps := h.capsOf(c.Meta.AccountID)
		hd.Agent = orDefault(c.Meta.Agent, "default")
		if len(caps.agents) > 0 || c.Meta.Agent != "" {
			hd.Agents = append([]Option{{Value: "default", Label: "預設", Description: "Claude Code 內建的主代理"}}, caps.agents...)
		}
		if c.Meta.OutputStyle != "" {
			s := c.Meta.OutputStyle
			hd.OutputStyle = &s
		}
		hd.OutputStyles = append([]string{}, caps.styles...)
		if c.x.goal != "" {
			hd.Goal = map[string]any{"condition": c.x.goal}
		}
	})
	registerCommand("setAgent", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil || c.Meta.Provider != "Claude" {
			return
		}
		a := normalizeAgent(str(msg, "agent"))
		if a != "" && !validAgentName(a) {
			return
		}
		if caps := h.capsOf(c.Meta.AccountID); a != "" && len(caps.agents) > 0 {
			found := false
			for _, o := range caps.agents {
				found = found || o.Value == a
			}
			if !found {
				h.toast(v, "這個帳戶沒有「"+a+"」這個代理")
				return
			}
		}
		if c.Meta.Agent == a {
			return
		}
		c.Meta.Agent = a
		c.changed()
		if c.running {
			h.toast(v, "主代理從下一則訊息起生效")
		}
		h.restartWhenIdle(c)
	})
	registerCommand("setOutputStyle", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil || c.Meta.Provider != "Claude" {
			return
		}
		s := strings.TrimSpace(str(msg, "style"))
		if caps := h.capsOf(c.Meta.AccountID); s != "" && (len(s) > 100 || len(caps.styles) > 0 && !contains(caps.styles, s)) {
			h.toast(v, "這個帳戶沒有「"+s+"」這個輸出風格")
			return
		}
		if c.Meta.OutputStyle == s {
			return
		}
		c.Meta.OutputStyle = s
		c.changed()
		if s == "" {
			// 回到「照設定」要拿掉旗標的設定：下一次啟動才準
			h.restartWhenIdle(c)
			return
		}
		// 活著的程序立即套用（下一輪起）；沒套上的下一次啟動以 --settings 帶
		if h.alive(c) {
			sess := c.sess
			convID := c.Meta.ID
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, err := sess.Control(ctx, map[string]any{"subtype": "apply_flag_settings", "settings": map[string]any{"outputStyle": s}})
				cancel()
				if err != nil {
					h.mu.Lock()
					if c := h.convs[convID]; c != nil {
						h.restartWhenIdle(c)
					}
					h.mu.Unlock()
				}
			}()
		}
	})
	registerCommand("goalClear", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil || c.Meta.IsDraft || c.Meta.Provider != "Claude" || c.x.goal == "" {
			return
		}
		if c.running {
			h.toast(v, "這一輪還在執行：先按停止，再清除目標")
			return
		}
		h.send(v, c, "/goal clear")
	})
	// 一輪結束後讀逐字稿尾端最後一筆 goal_status
	registerClaudeResultHandler(func(h *Hub, c *Conv, msg map[string]any, outcome string) {
		path, since, convID, sess := h.transcriptOf(c), c.x.procStarted, c.Meta.ID, c.sess
		if path == "" {
			return
		}
		go func() {
			goal, known := lastGoal(readTail(path, 512<<10), since-5000)
			if !known {
				return
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if c := h.convs[convID]; c != nil && c.sess == sess && c.x.goal != goal {
				c.x.goal = goal
				c.dirtyHeader = true
				h.kick()
			}
		}()
	})
	// 程序開始、結束：目標跟著程序沒了
	claudeProcessGoneHooks = append(claudeProcessGoneHooks, func(c *Conv) {
		if c.x.goal != "" {
			c.x.goal = ""
			c.dirtyHeader = true
		}
	})
}

// readTail 讀檔尾的完整行（第一行可能被切掉一半，丟掉）
func readTail(path string, maxBytes int64) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	start := max(0, fi.Size()-maxBytes)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(string(b), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	return lines
}

// lastGoal（ClaudeGoalRules.LastGoal）：最後一筆 goal_status（時間早於 sinceMs 的不算）：還沒達成回條件，達成、清除或失敗回空字串；
// 沒有任何一筆回 known=false（不知道：沿用之前的判斷）
func lastGoal(lines []string, sinceMs int64) (string, bool) {
	goal, known := "", false
	for _, line := range lines {
		if !strings.Contains(line, `"goal_status"`) {
			continue
		}
		var o map[string]any
		if json.Unmarshal(bytes.TrimSpace([]byte(line)), &o) != nil {
			continue
		}
		a, _ := o["attachment"].(map[string]any)
		if str(a, "type") != "goal_status" {
			continue
		}
		if ts := str(o, "timestamp"); ts != "" {
			if t, err := time.Parse(time.RFC3339Nano, ts); err == nil && t.UnixMilli() < sinceMs {
				continue
			}
		}
		met, _ := a["met"].(bool)
		failed, _ := a["failed"].(bool)
		cond := strings.TrimSpace(str(a, "condition"))
		known = true
		if met || failed || cond == "" {
			goal = ""
		} else {
			goal = truncateNoDots(cond, 2000)
		}
	}
	return goal, known
}
