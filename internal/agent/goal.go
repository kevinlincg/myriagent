package agent

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// Claude 的持續目標（/goal；web-protocol 的 Header.goal、goalClear；C# AgentHub.Goal.cs、ClaudeGoalRules.cs）：
// 目標是程序的 Stop hook，每一輪結束時評估一次並在逐字稿記一筆 goal_status
// （{"type":"attachment","attachment":{"type":"goal_status","met":false,"condition":"…"}}）。目標只活在程序的記憶體裡——
// 實測 2.1.310 停止之後目標還在（下一則訊息又接著追），--resume 開的新程序就沒有了，所以只看這個程序啟動之後寫的那幾筆。
// 只在記憶體：程序開始、結束時清掉

const (
	goalTailBytes    = 512 * 1024 // 只讀逐字稿最後這麼多位元組（每一輪結束都會寫一筆）
	goalStartSlack   = 5 * time.Second
	goalMaxCondition = 2000 // 標頭上目標的條件最多這麼多字
	goalCheckDelay   = 300 * time.Millisecond
	goalClearCommand = "/goal clear"
)

func init() {
	registerCommand("goalClear", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.clearGoal(v, c)
		}
	})
	// 一輪結束後讀逐字稿尾端最後一筆 goal_status（Stop hook 在 result 之前寫，稍等一下再讀）
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) { h.scheduleGoalCheck(c) })
}

// renderGoal：標頭的目標（有進行中的目標時才帶）
func renderGoal(c *Conv) any {
	if c.goal != "" && !c.Meta.IsDraft && c.Meta.Provider == "Claude" {
		return map[string]any{"condition": c.goal}
	}
	return nil
}

// clearGoal（goalClear）：照一般的訊息送出 /goal clear；這一輪還在執行時先要使用者停止（插進這一輪的斜線指令不會被當成指令）
func (h *Hub) clearGoal(v *View, c *Conv) {
	if c.Meta.IsDraft || c.Meta.Provider != "Claude" || c.goal == "" {
		return
	}
	if c.running {
		h.toast(v, "這一輪還在執行：先按停止，再清除目標")
		return
	}
	h.send(v, c, goalClearCommand)
}

// lastGoal：最後一筆 goal_status（時間早於 since 的不算）：還沒達成（met 是 false、沒有 failed）回目標的條件，
// 達成、清除或失敗回 ""；沒有任何一筆回 nil（不知道：沿用之前的判斷）
func lastGoal(lines []string, since time.Time) *string {
	var last *string
	for _, line := range lines {
		if !strings.Contains(line, `"goal_status"`) {
			continue
		}
		var o map[string]any
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		a, _ := o["attachment"].(map[string]any)
		if a == nil || str(a, "type") != "goal_status" {
			continue
		}
		if ts := str(o, "timestamp"); ts != "" {
			if at, err := time.Parse(time.RFC3339Nano, ts); err == nil && at.Before(since) {
				continue
			}
		}
		met, _ := a["met"].(bool)
		failed, _ := a["failed"].(bool)
		cond := strings.TrimSpace(str(a, "condition"))
		v := cond
		if met || failed || cond == "" {
			v = ""
		}
		last = &v
	}
	return last
}

// readTranscriptTail 讀檔尾的完整行（第一行可能被切掉一半，丟掉）；讀不到回空
func readTranscriptTail(path string, maxBytes int64) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	start := int64(0)
	if fi.Size() > maxBytes {
		start = fi.Size() - maxBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(string(b), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	out := lines[:0]
	for _, l := range lines {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func shortenGoal(s string) string {
	if r := []rune(s); len(r) > goalMaxCondition {
		return string(r[:goalMaxCondition]) + "…"
	}
	return s
}

// scheduleGoalCheck：一輪結束後在背景讀逐字稿；和目前的不同才更新標頭
func (h *Hub) scheduleGoalCheck(c *Conv) {
	if c.Meta.Provider != "Claude" || c.sess == nil {
		return
	}
	path := h.transcriptFor(c)
	if path == "" {
		return
	}
	since := time.UnixMilli(c.procStartedAt).Add(-goalStartSlack)
	sess, convID := c.sess, c.Meta.ID
	go func() {
		time.Sleep(goalCheckDelay)
		g := lastGoal(readTranscriptTail(path, goalTailBytes), since)
		if g == nil {
			return
		}
		cond := ""
		if *g != "" {
			cond = shortenGoal(*g)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if live := h.convs[convID]; live == nil || live.sess != sess || live.goal == cond {
			return
		}
		h.convs[convID].goal = cond
		h.convs[convID].dirtyHeader = true
	}()
}
