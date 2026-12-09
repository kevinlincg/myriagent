package agent

import (
	"fmt"
	"strings"
)

// Codex 的背景指令（C# CodexAgentSession.turnCommands／backgroundCommands、AgentHub.Background.cs 的 ContinueAfterBackground）：
// 一輪正常結束時還在跑的主對話指令（unified_exec 的長時間指令）就是背景指令：卡片留在執行中（codexFinishTurn 已做）、
// 標頭有 background；它跑完時 Codex 不會自己開一輪（item/completed 在沒有一輪進行時送來），所以由中樞隱藏送出接續訊息，
// 最多連續 10 次（使用者送出訊息就歸零）。
// 還沒移植：這一輪中途讓出給模型的指令（thread/tokenUsage/updated 判斷）、停止與移到背景的操作、換版／放開程序時的接回

const maxAutoContinues = 10

// codexBGFinished：一個跑完的背景指令
type codexBGFinished struct {
	Title    string
	Status   string // Done、Failed、Declined
	ExitCode *int
	Duration int64 // 毫秒
}

// codexBG：這個 Codex 程序的背景指令登記
type codexBG struct {
	ids       []string // 背景指令的工具卡 id（加入的順序）
	finished  []codexBGFinished
	continues int
}

func (b *codexBG) has(id string) bool {
	for _, x := range b.ids {
		if x == id {
			return true
		}
	}
	return false
}

func (b *codexBG) add(id string) {
	if !b.has(id) {
		b.ids = append(b.ids, id)
	}
}

func (b *codexBG) remove(id string) bool {
	for i, x := range b.ids {
		if x == id {
			b.ids = append(b.ids[:i:i], b.ids[i+1:]...)
			return true
		}
	}
	return false
}

// codexBGTools：存活的背景指令對到的工具卡（還在執行中的）
func (p *codexProc) bgTools() (tools []bgTool, starts []int64) {
	for _, id := range p.bg.ids {
		if it := p.tools[id]; it != nil && it.Status == "Running" {
			tools = append(tools, bgTool{ToolName: it.ToolName, ToolKind: it.ToolKind, Title: it.Title, Detail: it.Detail})
			starts = append(starts, it.Time)
		}
	}
	return
}

// codexBGCompleted：背景指令跑完（codexItemCompleted 在卡片結束後呼叫）。使用者停止的不接續；閒置時馬上接續，
// 執行中的等這一輪正常結束（turn end hook）
func (h *Hub) codexBGCompleted(c *Conv, p *codexProc, id string, item map[string]any, status string) {
	if !p.bg.remove(id) {
		return
	}
	c.dirtyHeader, c.dirtyList = true, true
	if c.Meta.IsDraft {
		return
	}
	f := codexBGFinished{Title: "", Status: status}
	if it := p.tools[id]; it != nil {
		f.Title = it.Title
	}
	if v, ok := item["exitCode"].(float64); ok {
		n := int(v)
		f.ExitCode = &n
	}
	if v, ok := item["durationMs"].(float64); ok && v > 0 {
		f.Duration = int64(v)
	}
	p.bg.finished = append(p.bg.finished, f)
	if !c.running {
		h.codexContinueAfterBackground(c, p)
	}
}

func bgDescribeFinished(f codexBGFinished) string {
	title := "背景指令"
	if strings.TrimSpace(f.Title) != "" {
		title = "`" + firstLine(f.Title) + "`"
	}
	var parts []string
	switch {
	case f.Status == "Declined":
		parts = append(parts, "沒有執行")
	case f.ExitCode != nil:
		parts = append(parts, fmt.Sprintf("結束碼 %d", *f.ExitCode))
	case f.Status == "Failed":
		parts = append(parts, "失敗")
	default:
		parts = append(parts, "已結束")
	}
	if f.Duration > 0 {
		parts = append(parts, "執行了 "+bgDurationText(f.Duration))
	}
	return title + "（" + strings.Join(parts, "，") + "）"
}

func bgDurationText(ms int64) string {
	s := ms / 1000
	switch {
	case s >= 3600:
		return fmt.Sprintf("%d 小時 %d 分", s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
	}
	if s < 1 {
		s = 1
	}
	return fmt.Sprintf("%d 秒", s)
}

func bgDescribeAll(list []codexBGFinished) string {
	parts := make([]string, len(list))
	for i, f := range list {
		parts[i] = bgDescribeFinished(f)
	}
	return strings.Join(parts, "、")
}

// bgContinuationText：給代理的接續訊息（隱藏送出）
func bgContinuationText(finished []codexBGFinished, stillRunning []bgTool) string {
	lines := []string{
		"（系統通知：你先前放到背景執行的指令已經結束，這不是使用者送的訊息。）",
		"已結束：" + bgDescribeAll(finished) + "。",
	}
	var running []string
	for _, t := range stillRunning {
		if l := firstLine(t.Title); l != "" {
			running = append(running, "`"+l+"`")
		}
	}
	if len(running) > 0 {
		lines = append(lines, "還在背景執行："+strings.Join(running, "、")+"（結束時會再通知你，不必等它）。")
	}
	lines = append(lines, "請查看已結束的指令的輸出與結果，接著完成原本的工作；如果不需要再做什麼，簡短說明結果即可。")
	return strings.Join(lines, "\n")
}

// codexContinueAfterBackground：有跑完、還沒接續的背景指令就隱藏送出接續訊息；排隊的訊息暫停中或已連續接續 10 次只加提示
func (h *Hub) codexContinueAfterBackground(c *Conv, p *codexProc) bool {
	if len(p.bg.finished) == 0 || c.running {
		return false
	}
	// 為了等提問的回答而停下、使用者還沒回答：先不接續
	if p.pausedQuestion != nil && p.pausedQuestion.Status == "Waiting" {
		return false
	}
	finished := p.bg.finished
	p.bg.finished = nil
	queuePaused := len(c.queue) > 0
	if queuePaused || p.bg.continues >= maxAutoContinues {
		note := "背景指令已結束：" + bgDescribeAll(finished) + "。"
		if queuePaused {
			note += "排隊的訊息暫停中，這次沒有讓代理自動接著處理，按送出繼續。"
		} else {
			note += fmt.Sprintf("代理已連續自動接著處理 %d 次，這次沒有自動接續；要它處理就送一則訊息。", maxAutoContinues)
		}
		c.notice(h, "backgroundTask", note)
		c.changed()
		h.kick()
		return false
	}
	p.bg.continues++
	still, _ := p.bgTools()
	c.notice(h, "backgroundTask", "背景指令已結束："+bgDescribeAll(finished)+"，代理接著處理。")
	h.startHiddenTurn(c, bgContinuationText(finished, still))
	h.kick()
	return true
}

func init() {
	registerTurnHook(func(h *Hub, c *Conv) {
		// 使用者送出的訊息：自動接續的計數歸零
		if p := codexOf(c); p != nil && !c.hiddenTurn {
			p.bg.continues = 0
		}
	}, nil)
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		// 一輪正常結束：這一輪裡跑完的背景指令接著處理（有排隊的訊息就讓佇列先送，下一輪結束再處理）
		if p := codexOf(c); p != nil && outcome == turnCompleted && len(c.queue) == 0 {
			h.codexContinueAfterBackground(c, p)
		}
	})
}
