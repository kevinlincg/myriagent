package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// 程序的生命週期（C# AgentHub.RunMaintenance、AgentHub.InterruptedTurns.cs、AgentHub.OverloadRetry.cs、AgentHub.QuotaWait.cs）：
//   - 閒置回收：閒置 15 分鐘、沒在等使用者、沒有背景工作的程序關掉（下一則訊息以 --resume 續接）
//   - app 重開後接續：一輪開始時寫 running.json、結束時刪掉；啟動時還在的＝上次結束（或當掉）時這一輪還在執行，
//     1 小時內、連續自動接續不到 3 次的以 --resume 開程序、隱藏送出接續訊息，其他加提示說明沒有自動接續
//   - CLI 續接不到（No conversation found）：改開新的工作階段，下一則訊息附前文節錄
//   - API 過載（529）：CLI 自己重試幾次還是過載才以錯誤結束；這時等 60 秒隱藏送出接續訊息，連續最多 3 次
//   - 額度用完：提示重置時間；開了「額度重置後自動接著做」（autoResumeAfterQuota）就等重置後（最多 12 小時）隱藏送出接續訊息。
//     額度用完時以 accountQuotaExhausted（accountmgr.go）立即重查用量。
//     TODO（第 4 工作還沒有換帳戶的介面）：額度用完時自動換到還有額度的帳戶接手（autoSwitchAccount、C# AccountSwitchRules／AgentHub.AccountSwitch.cs）

const (
	idleProcessTimeout = 15 * time.Minute
	resumeMaxAge       = time.Hour
	maxAutoResumes     = 3
	overloadMaxRetries = 3
	quotaMaxWait       = 12 * time.Hour
	quotaMaxAttempts   = 3
)

// 可在測試換掉
var (
	overloadRetryDelay = newDurVar(60 * time.Second)
	maintenanceEvery   = newDurVar(30 * time.Second)
	quotaGrace         = newDurVar(time.Minute)
	retrySeq           atomic.Int64
)

// durVar：測試可以換的時間長度（背景的 goroutine 也會讀，所以用 atomic）
type durVar struct{ v atomic.Int64 }

func newDurVar(d time.Duration) *durVar {
	x := &durVar{}
	x.v.Store(int64(d))
	return x
}

func (d *durVar) get() time.Duration  { return time.Duration(d.v.Load()) }
func (d *durVar) set(x time.Duration) { d.v.Store(int64(x)) }

// runningRecord：conversations/{id}/running.json（這一輪還在執行；結束時刪掉）
type runningRecord struct {
	StartedAt   int64 `json:"startedAt"`
	SeenAt      int64 `json:"seenAt"`
	ClosedByApp bool  `json:"closedByApp,omitempty"`
	AutoResumes int   `json:"autoResumes,omitempty"`
}

func (h *Hub) runningFile(id string) string { return filepath.Join(h.convDir(id), "running.json") }

func (h *Hub) writeRunning(c *Conv, r runningRecord) {
	if c.Meta.IsDraft || c.Meta.Ephemeral {
		return
	}
	writeJSON(h.runningFile(c.Meta.ID), r)
}

// ---- 提示文字 ----

func overloadScheduledNotice(attempt int, delay time.Duration) string {
	return fmt.Sprintf("API 伺服器過載（529 Overloaded），%s後自動重試（第 %d 次，最多 %d 次）；在這之前送出訊息就改送你的訊息", formatDelay(delay), attempt, overloadMaxRetries)
}

const overloadGaveUpNotice = "API 伺服器持續過載，已連續自動重試 3 次都失敗，不再自動重試；稍後再送出訊息試試"

func overloadContinuation(attempt int, delay time.Duration) string {
	return fmt.Sprintf("（系統通知：上一輪呼叫 API 時伺服器過載（529 Overloaded），重試幾次仍失敗，這一輪中斷了；Clode Myriagent 等了 %s後自動重試（第 %d 次），這不是使用者中斷。使用者沒有傳送新訊息；請從中斷處接著做原本的工作，已經完成的步驟不要重做。）", formatDelay(delay), attempt)
}

func formatDelay(d time.Duration) string {
	s := max(1, int(d.Round(time.Second).Seconds()))
	if s >= 120 && s%60 == 0 {
		return fmt.Sprintf("%d 分鐘", s/60)
	}
	return fmt.Sprintf("%d 秒", s)
}

const appResumeContinuation = "（系統通知：Clode Myriagent 上次結束時這一輪還在執行、被中斷了，這不是使用者中斷。使用者沒有傳送新訊息；" +
	"請先確認目前的實際狀態（例如相關檔案、git 狀態），再從中斷處接著做原本的工作，已經完成的步驟不要重做。）"

func interruptedPrefix(r runningRecord) string {
	if r.ClosedByApp {
		return "Clode Myriagent 上次結束時這個對話還在執行"
	}
	return "Clode Myriagent 上次沒有正常結束（當掉、被強制結束或斷電），這個對話被中斷"
}

func quotaWhen(ms int64) string {
	t := time.UnixMilli(ms)
	if dayKey(t) == dayKey(time.Now()) {
		return t.Format("15:04")
	}
	return t.Format("1/2 15:04")
}

const quotaContinuation = "（系統通知：這個帳戶的訂閱額度剛才用完，這一輪在中途停下；額度已重置，Clode Myriagent 自動接著做，這不是使用者中斷。\n" +
	"已完成的步驟不要重做；先確認目前的實際狀態（例如相關檔案、git 狀態），再從中斷處繼續原本的工作。\n" +
	"使用者沒有另外傳送新訊息；請繼續原本的工作並回報。）"

// isOverloadedAPIError（ClaudeStreamRules.IsOverloadedApiError）：CLI 合成的「API Error: 529 Overloaded」或 result 帶 529
func isOverloadedAPIError(msg map[string]any) bool {
	if num(msg["api_error_status"]) == 529 || num(msg["apiErrorStatus"]) == 529 || str(msg, "error") == "overloaded" {
		return true
	}
	text := ""
	if str(msg, "type") == "result" {
		if e, _ := msg["is_error"].(bool); !e {
			return false
		}
		text = str(msg, "result")
	} else {
		a1, _ := msg["is_api_error_message"].(bool)
		a2, _ := msg["isApiErrorMessage"].(bool)
		if !a1 && !a2 {
			return false
		}
		m, _ := msg["message"].(map[string]any)
		content, _ := m["content"].([]any)
		for _, b := range content {
			bm, _ := b.(map[string]any)
			if t := str(bm, "text"); strings.TrimSpace(t) != "" {
				text = t
				break
			}
		}
	}
	return strings.HasPrefix(text, "API Error: 529") || strings.Contains(text, "Repeated 529 Overloaded errors")
}

// quotaRejection：rate_limit_event 的 rate_limit_info 是訂閱額度被拒（帶類型或重置時間；只有 rejected 沒帶的是暫時性的 429）
func quotaRejection(info map[string]any) (bool, int64) {
	if !strings.EqualFold(str(info, "status"), "rejected") {
		return false, 0
	}
	resets := num(info["resetsAt"]) * 1000
	return strings.TrimSpace(str(info, "rateLimitType")) != "" || resets > 0, resets
}

// isUsageLimitMessage：CLI 合成的「You've hit your session limit」（error rate_limit、api_error usage_limit_reached）
func isUsageLimitMessage(msg map[string]any) bool {
	if str(msg, "error") != "rate_limit" {
		return false
	}
	if t, _ := msg["apiErrorIsTransient"].(bool); t {
		return false
	}
	if e := firstNonBlank(str(msg, "api_error"), str(msg, "apiError")); e != "" {
		return e == "usage_limit_reached"
	}
	return true
}

func init() {
	// 一輪的界線：寫 running.json、清掉排定的重試
	registerTurnBeginHook(func(h *Hub, c *Conv, user *Item) {
		auto := 0
		if c.x.hiddenTurn {
			auto = c.x.autoResumes
		} else {
			c.x.retryAttempt, c.x.quotaAttempts, c.x.autoResumes = 0, 0, 0
		}
		c.x.retryTicket, c.x.overloaded, c.x.quotaExhausted, c.x.quotaWaitUntil = 0, false, false, 0
		h.writeRunning(c, runningRecord{StartedAt: nowMs(), SeenAt: nowMs(), AutoResumes: auto})
	})
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		_ = os.Remove(h.runningFile(c.Meta.ID))
		c.x.autoResumes = 0
		c.x.hiddenTurn = false
	})
	registerClaudeObserver(func(h *Hub, c *Conv, msg map[string]any) {
		switch str(msg, "type") {
		case "assistant":
			if isSubagent(msg) {
				return
			}
			if isOverloadedAPIError(msg) {
				c.x.overloaded = true
			}
			if isUsageLimitMessage(msg) && !c.x.quotaExhausted {
				c.x.quotaExhausted = true
				if info, ok := msg["api_error_params"].(map[string]any); ok {
					if rl, ok := info["rate_limit_info"].(map[string]any); ok {
						if r := num(rl["resetsAt"]); r > 0 {
							c.x.quotaResetsAt = r * 1000
						}
					}
				}
			}
		case "rate_limit_event":
			info, _ := msg["rate_limit_info"].(map[string]any)
			if rejected, resets := quotaRejection(info); rejected {
				if resets > 0 {
					c.x.quotaResetsAt = resets
				}
				text := "Claude 訂閱額度已用完；可以把這個對話換到其他帳戶繼續"
				if resets > 0 {
					text = "Claude 訂閱額度已用完，" + time.UnixMilli(resets).Format("1/2 15:04") + " 重置；可以把這個對話換到其他帳戶繼續"
				}
				c.errorItem(text)
				c.x.quotaExhausted = true
				h.accountQuotaExhausted(c.Meta.AccountID) // 立即重查用量，側欄的圓環跟著更新
			}
		case "result":
			if isOverloadedAPIError(msg) {
				c.x.overloaded = true
			}
			if e, _ := msg["is_error"].(bool); e && firstNonBlank(str(msg, "api_error"), str(msg, "apiError")) == "usage_limit_reached" {
				c.x.quotaExhausted = true
			}
		}
	})
	// 一輪失敗：過載就排定自動重試、額度用完就等重置（在 finishTurn 之前決定，佇列不暫停）
	registerClaudeResultHandler(func(h *Hub, c *Conv, msg map[string]any, outcome string) {
		c.x.retryScheduled = false
		if outcome != outcomeFailed || c.stopping {
			c.x.retryAttempt = 0
			return
		}
		switch {
		case c.x.overloaded:
			if c.x.retryAttempt >= overloadMaxRetries {
				c.notice(h, "", overloadGaveUpNotice)
				c.x.retryAttempt = 0
				return
			}
			c.x.retryAttempt++
			c.x.retryScheduled = true
			c.notice(h, "overloadRetry", overloadScheduledNotice(c.x.retryAttempt, overloadRetryDelay.get()))
		case c.x.quotaExhausted:
			auto, _ := h.setting("autoResumeAfterQuota").(bool)
			reset := c.x.quotaResetsAt
			if !auto || reset <= 0 || c.x.quotaAttempts >= quotaMaxAttempts || time.Until(time.UnixMilli(reset)) > quotaMaxWait {
				return
			}
			until := max(reset, nowMs()) + quotaGrace.get().Milliseconds()
			c.x.quotaWaitUntil = until
			c.x.quotaAttempts++
			c.x.retryScheduled = true
			label := "這個帳戶"
			if a := h.account(c.Meta.AccountID); a != nil {
				label = "「" + a.Label + "」"
			}
			c.notice(h, "", "額度用完了，也沒有能接手的帳戶：等"+label+"在 "+quotaWhen(reset)+" 重置後自動接著做（輸入框上方可以取消；你自己送出訊息也會取消等待）。")
		}
	})
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		if !c.x.retryScheduled || c.x.quotaWaitUntil > 0 {
			return
		}
		ticket := retrySeq.Add(1)
		c.x.retryTicket = ticket
		attempt, convID := c.x.retryAttempt, c.Meta.ID
		delay := overloadRetryDelay.get()
		time.AfterFunc(delay, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			defer h.kick()
			c := h.convs[convID]
			// 等待期間開始了別的一輪（使用者送出、CLI 自己開一輪）就不再重試
			if c == nil || c.x.retryTicket != ticket || c.running || h.x.closed {
				return
			}
			c.x.retryTicket = 0
			h.startHiddenTurn(c, overloadContinuation(attempt, delay), fmt.Sprintf("API 過載後自動重試（第 %d 次）", attempt), "")
		})
	})
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if c.x.quotaWaitUntil > 0 && !c.running {
			label := ""
			if a := h.account(c.Meta.AccountID); a != nil {
				label = a.Label
			}
			hd.QuotaWait = map[string]any{"until": c.x.quotaWaitUntil, "account": label}
		}
	})
	registerCommand("quotaWaitCancel", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil || c.x.quotaWaitUntil == 0 {
			return
		}
		c.x.quotaWaitUntil = 0
		c.notice(h, "", "已取消等額度重置；額度恢復後可以按送出繼續。")
		c.changed()
	})
	// CLI 續接不到：改開新的工作階段（下一則訊息附前文節錄）
	claudeExitHandlers = append(claudeExitHandlers, func(h *Hub, c *Conv, stderr string) {
		if !c.Meta.SessionStarted || !strings.Contains(stderr, "No conversation found") {
			return
		}
		c.Meta.HistoryRecap = forkHistoryRecap(c.Items, forkMaxRecapChars, "（系統說明：先前的對話紀錄找不到了，以下是畫面上的對話節錄，供你了解前情；請直接回應最後這則新訊息。）\n")
		c.Meta.SessionID, c.Meta.SessionStarted, c.Meta.ResumeAt, c.Meta.ForkSource = newUUID(), false, "", ""
		c.notice(h, "", "找不到 Claude 的對話紀錄（可能被刪除或搬走），已改開新的工作階段：再送一次訊息，會附上前文節錄")
		c.needSave = true
	})
	registerStartHook(func(h *Hub) { h.resumeInterruptedTurns() })
	registerStartHook(func(h *Hub) { h.maintenanceLoop() })
	// app 結束時還在執行的一輪：記下是正常結束（持有 h.mu 時呼叫）
	registerShutdownHook(func(h *Hub) {
		for _, c := range h.convs {
			if c.running {
				h.writeRunning(c, runningRecord{StartedAt: c.startedAt, SeenAt: nowMs(), ClosedByApp: true, AutoResumes: c.x.autoResumes})
			}
		}
	})
}

// maintain：每 30 秒：執行中的更新 running.json 的時間、閒置太久的程序關掉、額度重置的時間到了就接著做（持有 h.mu）
func (h *Hub) maintain(now time.Time) {
	for _, c := range h.convs {
		if c.running {
			h.writeRunning(c, runningRecord{StartedAt: c.startedAt, SeenAt: now.UnixMilli(), AutoResumes: c.x.autoResumes})
			continue
		}
		if c.x.quotaWaitUntil > 0 && now.UnixMilli() >= c.x.quotaWaitUntil {
			c.x.quotaWaitUntil = 0
			label := "這個帳戶"
			if a := h.account(c.Meta.AccountID); a != nil {
				label = "「" + a.Label + "」"
			}
			h.startHiddenTurn(c, quotaContinuation, label+"的額度已重置，自動接著做", "")
			continue
		}
		// 有存活的背景工作不回收（背景工作撐不過程序重開）；等使用者回應的不回收
		if h.alive(c) && !c.waiting() && c.x.bg.count() == 0 && now.Sub(time.UnixMilli(c.x.lastActivity)) >= idleProcessTimeout {
			h.closeSession(c)
		}
	}
}

// resumeInterruptedTurns：app 啟動時：上次結束（或當掉）時還在執行的一輪，可以接續的以 --resume 開程序、隱藏送出接續訊息
func (h *Hub) resumeInterruptedTurns() {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	for _, c := range h.convs {
		b, err := os.ReadFile(h.runningFile(c.Meta.ID))
		if err != nil {
			continue
		}
		_ = os.Remove(h.runningFile(c.Meta.ID))
		var r runningRecord
		if json.Unmarshal(b, &r) != nil || c.Meta.IsDraft || c.Meta.Ephemeral {
			continue
		}
		at := max(r.StartedAt, r.SeenAt)
		why := ""
		switch {
		case at <= 0 || time.Since(time.UnixMilli(at)) > resumeMaxAge:
			why = "中斷超過 1 小時，情況可能已經不一樣了，請確認狀況後送出新訊息"
		case r.AutoResumes >= maxAutoResumes:
			why = fmt.Sprintf("已連續自動接續 %d 次都在完成前被中斷，請確認狀況後送出新訊息", r.AutoResumes)
		case h.provider(c) == nil || h.account(c.Meta.AccountID) == nil:
			why = "這個對話的帳戶已經移除"
		}
		if why != "" {
			c.notice(h, "appUpdate", interruptedPrefix(r)+"，這個對話沒有自動接續："+why)
			c.changed()
			continue
		}
		c.x.autoResumes = r.AutoResumes + 1
		h.startHiddenTurn(c, appResumeContinuation, interruptedPrefix(r)+"，重新開啟後已請代理從中斷處繼續", "appUpdate")
	}
}

// maintenanceLoop：每 30 秒的維護（maintain）；中樞關閉就結束
func (h *Hub) maintenanceLoop() {
	t := time.NewTicker(maintenanceEvery.get())
	defer t.Stop()
	for range t.C {
		h.mu.Lock()
		if h.x.closed {
			h.mu.Unlock()
			return
		}
		h.maintain(time.Now())
		h.kick()
		h.mu.Unlock()
	}
}
