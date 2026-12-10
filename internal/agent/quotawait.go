package agent

import (
	"log"
	"strings"
	"sync"
	"time"
)

// 額度全用完時等重置後自動接著做（web-protocol 的 Header.quotaWait、quotaWaitCancel、設定 autoResumeAfterQuota；
// C# AgentHub.QuotaWait.cs、QuotaWaitRules.cs）：額度用完、又挑不到能接手的帳戶時，記下「等這個帳戶在重置之後接著做」（meta 的 QuotaWait），
// 維護每 30 秒看一次，時間到了就以同一個帳戶隱藏送出接續訊息。只等 quotaMaxWait 以內的；接著做又馬上用完時最多重來 quotaMaxAttempts 次。
// 依賴：「額度用完」的偵測與「有沒有別的帳戶能接手」是自動換帳戶那一塊（AgentQuotaExhaustedEvent、AccountSwitch），這裡只提供
// 它要呼叫的 planQuotaWait／scheduleQuotaWait；等待期間別的帳戶恢復就換過去也在那一塊

const (
	quotaMaxWait     = 12 * time.Hour  // 重置時間超過這麼久就不等
	quotaGrace       = 1 * time.Minute // 重置之後多等一下才接著做
	quotaMaxAttempts = 3               // 一次「使用者送出」之後，自動接著做又馬上用完最多重來幾次
	quotaMaxSteps    = 12
	quotaMaxStepRune = 160
)

var quotaStop sync.Map // *Hub → chan struct{}

func init() {
	registerCommand("quotaWaitCancel", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.cancelQuotaWait(c)
		}
	})
	// 開始任何一輪（使用者送出、接續）就不等了
	registerTurnHook(func(h *Hub, c *Conv) {
		h.forgetQuotaWait(c)
		if !c.hiddenTurn {
			c.quotaAttempts = 0 // 使用者送出：重來的次數歸零
		}
	}, nil)
	registerStartHook(func(h *Hub) {
		stop := make(chan struct{})
		quotaStop.Store(h, stop)
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					h.mu.Lock()
					h.tickQuotaWait(time.Now())
					h.mu.Unlock()
					h.kick()
				}
			}
		}()
	})
	registerShutdownHook(func(h *Hub) {
		if v, ok := quotaStop.LoadAndDelete(h); ok {
			close(v.(chan struct{}))
		}
	})
}

// planQuotaWait：要等到什麼時候；重置時間不明、太久、已經重來太多次、設定關著、草稿回 nil（不等）
func (h *Hub) planQuotaWait(c *Conv, resetsAt *time.Time, now time.Time) *time.Time {
	if !h.settingBool("autoResumeAfterQuota") || c.Meta.IsDraft {
		return nil
	}
	if resetsAt == nil || c.quotaAttempts >= quotaMaxAttempts || resetsAt.Sub(now) > quotaMaxWait {
		return nil
	}
	at := *resetsAt
	if at.Before(now) {
		at = now
	}
	at = at.Add(quotaGrace)
	return &at
}

// scheduleQuotaWait：記下等待並加一則提示（一輪因為額度用完結束、沒有帳戶可以接手時呼叫；項目順序在錯誤與提示之後）
func (h *Hub) scheduleQuotaWait(c *Conv, until time.Time, now time.Time) {
	c.Meta.QuotaWait = &QuotaWait{AccountID: c.Meta.AccountID, Until: until.UnixMilli()}
	log.Printf("對話 %s 額度用完、沒有帳戶可以接手：等到 %s 自動接著做（第 %d 次）", c.Meta.ID, until.Format(time.RFC3339), c.quotaAttempts+1)
	label := ""
	if a := h.account(c.Meta.AccountID); a != nil {
		label = a.Label
	}
	c.notice(h, "accountSwitch", quotaScheduledNotice(label, until, now))
	c.changed()
}

func (h *Hub) forgetQuotaWait(c *Conv) {
	if c.Meta.QuotaWait == nil {
		return
	}
	c.Meta.QuotaWait = nil
	c.dirtyHeader, c.needSave = true, true
}

// cancelQuotaWait（quotaWaitCancel）
func (h *Hub) cancelQuotaWait(c *Conv) {
	if c.Meta.QuotaWait == nil {
		return
	}
	h.forgetQuotaWait(c)
	c.notice(h, "accountSwitch", "已取消等額度重置；額度恢復後可以按送出繼續。")
	c.changed()
}

// renderQuotaWait：標頭的 quotaWait：{until, account}；沒有等待是 nil
func (h *Hub) renderQuotaWait(c *Conv) any {
	w := c.Meta.QuotaWait
	if w == nil {
		return nil
	}
	var label any
	if a := h.account(w.AccountID); a != nil {
		label = a.Label
	}
	return map[string]any{"until": w.Until, "account": label}
}

// tickQuotaWait（維護，每 30 秒）：等著額度重置的閒置對話。設定關了、帳戶換了就不等；
// 時間到了就以同一個帳戶隱藏送出接續訊息（等你回應時下次再看）。呼叫時持有 h.mu
func (h *Hub) tickQuotaWait(now time.Time) {
	convs := make([]*Conv, 0, len(h.convs))
	for _, c := range h.convs {
		convs = append(convs, c)
	}
	for _, c := range convs {
		if h.convs[c.Meta.ID] != c || contextHandoffActive(c) || contextSwitchWaiting(c) {
			continue
		}
		w := c.Meta.QuotaWait
		if w == nil {
			continue
		}
		if !h.settingBool("autoResumeAfterQuota") || h.account(w.AccountID) == nil || c.Meta.AccountID != w.AccountID {
			h.forgetQuotaWait(c)
			continue
		}
		if c.running || c.waiting() {
			continue
		}
		// 等待期間別的帳戶恢復了：照自動換帳戶換過去（換過去就是一輪新的開始，轉開始掛鉤清掉等待；accountswitch.go）
		if now.UnixMilli() < w.Until {
			h.switchIdle(c, w, now)
			continue
		}
		h.forgetQuotaWait(c)
		c.quotaAttempts++
		label := ""
		if a := h.account(c.Meta.AccountID); a != nil {
			label = a.Label
		}
		log.Printf("對話 %s 的帳戶額度已重置：自動接著做（第 %d 次）", c.Meta.ID, c.quotaAttempts)
		c.notice(h, "accountSwitch", quotaLabel(label)+"的額度已重置，自動接著做")
		h.startHiddenTurn(c, quotaContinuation(quotaRecentSteps(c.Items)))
	}
}

// startHiddenTurn：不留使用者項目的一輪（自動接續）：和 startTurn 一樣開始一輪，但送給代理的訊息不畫在對話裡
func (h *Hub) startHiddenTurn(c *Conv, text string) {
	if h.closing || contextSwitchWaiting(c) {
		return
	}
	p := h.provider(c)
	if p == nil {
		return
	}
	c.turnStartIndex, c.turnBounded = len(c.Items), true
	c.handoffDelivered = false
	c.running, c.stopping = true, false
	c.startedAt = nowMs()
	c.status = "思考中…"
	c.Meta.UpdatedAt = nowMs()
	c.changed()
	c.hiddenTurn = true
	for _, f := range turnStartHooks {
		f(h, c)
	}
	c.hiddenTurn = false
	text, contextErr := h.withConversationHandoff(c, text)
	if contextErr != nil {
		c.running, c.status = false, ""
		c.errorItem(contextErr.Error())
		return
	}
	if err := p.Send(h, c, text, nil); err != nil {
		c.running = false
		c.status = ""
		c.errorItem("沒辦法開始這一輪：" + err.Error())
	}
}

func quotaLabel(label string) string {
	if strings.TrimSpace(label) == "" {
		return "這個帳戶"
	}
	return "「" + strings.TrimSpace(label) + "」"
}

// quotaWhen：重置時間：今天的只寫時:分，其他寫月/日 時:分（本機時區）
func quotaWhen(at, now time.Time) string {
	l, n := at.Local(), now.Local()
	if l.Year() == n.Year() && l.YearDay() == n.YearDay() {
		return l.Format("15:04")
	}
	return l.Format("1/2 15:04")
}

func quotaScheduledNotice(label string, until, now time.Time) string {
	return "額度用完了，也沒有能接手的帳戶：等" + quotaLabel(label) + "在 " + quotaWhen(until, now) + " 重置後自動接著做（輸入框上方可以取消；你自己送出訊息也會取消等待）。"
}

// quotaRecentSteps：中斷前做過的步驟：最後一則使用者訊息之後的工具（名稱：摘要的第一行，由舊到新，最多 12 個最新的）；被停止或失敗的標「（未完成）」
func quotaRecentSteps(items []*Item) []string {
	var steps []string
	for i := len(items) - 1; i >= 0 && len(steps) < quotaMaxSteps; i-- {
		it := items[i]
		if it.Kind == "User" || (it.Kind == "Notice" && it.NoticeKind == "clear") {
			break
		}
		if it.Kind != "Tool" {
			continue
		}
		name := strings.TrimSpace(it.ToolName)
		if name == "" {
			name = "工具"
		}
		step := name
		if t := strings.TrimSpace(strings.SplitN(strings.TrimSpace(it.Title), "\n", 2)[0]); t != "" {
			step = name + "：" + t
		}
		if r := []rune(step); len(r) > quotaMaxStepRune {
			step = string(r[:quotaMaxStepRune]) + "…"
		}
		if it.Status == "Cancelled" || it.Status == "Failed" || it.Status == "Declined" {
			step += "（未完成）"
		}
		steps = append(steps, step)
	}
	for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
		steps[i], steps[j] = steps[j], steps[i]
	}
	return steps
}

// quotaContinuation：給代理的接續訊息（同一個帳戶、同一個對話：先前的工具結果代理都看得到）
func quotaContinuation(steps []string) string {
	lines := []string{"（系統通知：這個帳戶的訂閱額度剛才用完，這一輪在中途停下；額度已重置，Clode Myriagent 自動接著做，這不是使用者中斷。"}
	var kept []string
	for _, s := range steps {
		if strings.TrimSpace(s) != "" {
			kept = append(kept, "〈"+s+"〉")
		}
	}
	if len(kept) > 0 {
		lines = append(lines, "使用者最後一則訊息之後已經做過的步驟（由舊到新）："+strings.Join(kept, "、")+"。")
	}
	lines = append(lines, "已完成的步驟不要重做；先確認目前的實際狀態（例如相關檔案、git 狀態），再從中斷處繼續原本的工作。",
		"使用者沒有另外傳送新訊息；請繼續原本的工作並回報。）")
	return strings.Join(lines, "\n")
}
