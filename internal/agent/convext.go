package agent

// 這個檔放對話「基本迴圈以外」的狀態與掛鉤（第 1 工作：附件、插入、子代理、背景工作、上下文用量、token…）。
// 欄位集中在 convExt（Conv.x），標頭與輸入區要多帶的欄位以 decorator 加上，一輪開始、結束要做的事以 hook 登記，
// 不必一直改 conv.go／provider.go。

// convExt：Conv 裡第 1 工作的狀態（都在 h.mu 底下改）
type convExt struct {
	// 輸入區的附件（還沒送出）、正在匯入的數量與說明
	atts      []Attachment
	importing int
	busyText  string
	// 送出這一輪時的原始附件（startTurnWith 呼叫 Send 期間；要自己處理附件的代理用）
	sendAttachments []Attachment
	// 送出這一輪的訊息 uuid（使用者項目的 CliUUID；Send 期間）
	sendUUID string

	// 最近插進這一輪、還可以試著取消的那則（steer.go）
	steered *steerTarget

	// Claude 一輪的狀態（claudeturn.go）
	claude claudeTurn

	// 子代理的即時用量：Agent 工具卡的項目 id → 用量（subagents.go）
	subagents map[string]*subagentUsage
	sub       subagentState
	// 背景工作（background.go）
	bg backgroundState
	// 上下文用量（context.go）
	ctx contextUsage
	// 這一輪到目前為止即時記到的 token（tokens.go）與這個程序的用量記帳（context.go）
	turnTokens tokenCount
	usage      claudeUsage
	// 閒置的開始時間（最後一輪結束；0＝不明或執行中）
	idleSince int64

	// 這一輪結束後重開程序（換了主代理、輸出風格改回照設定）；這個程序啟動的時間（/goal 只看之後寫的）
	restartAfterTurn bool
	procStarted      int64
	// 正在回溯、正在延伸（同時只做一次）
	rewinding, forking bool

	// /goal 進行中的條件（goal.go；空＝沒有）
	goal string
	// 正在產生標題、送出還沒回送的工作階段名稱（titles.go）
	titling       bool
	pendingTitles map[string]bool
	// 這一輪是隱藏送出的（系統的接續訊息）；app 重開後連續自動接續了幾次
	hiddenTurn  bool
	autoResumes int
	// API 過載、排定了自動重試（lifecycle.go）：連續重試的次數、排定的那一張（0＝沒有）、這一輪碰到過載
	retryScheduled bool
	retryAttempt   int
	retryTicket    int64
	overloaded     bool
	// 額度用完（lifecycle.go）：這一輪碰到額度用完、重置的時間（毫秒）、等重置後自動接著做的時間與重來的次數
	quotaExhausted bool
	quotaResetsAt  int64
	quotaWaitUntil int64
	quotaAttempts  int
	// 程序最後一次有動靜的時間（閒置回收）
	lastActivity int64
}

// hubExt：Hub 裡第 1 工作的狀態
type hubExt struct {
	tokens *tokenTally
	closed bool
	// 各帳戶的 CLI 在 initialize 回報的自訂代理與輸出風格（customize.go）
	claudeCaps map[string]*claudeCaps
}

// headerDecorators：組標頭時各功能加上的欄位（呼叫時持有 h.mu）
var headerDecorators []func(h *Hub, c *Conv, hd *Header)

func registerHeaderDecorator(f func(h *Hub, c *Conv, hd *Header)) {
	headerDecorators = append(headerDecorators, f)
}

// composerDecorators：組輸入區時各功能加上的欄位（呼叫時持有 h.mu）
var composerDecorators []func(c *Conv, comp *Composer)

func registerComposerDecorator(f func(c *Conv, comp *Composer)) {
	composerDecorators = append(composerDecorators, f)
}

// turnStartHooks：一輪開始（使用者項目已加好、Send 之前）
var turnStartHooks []func(h *Hub, c *Conv, user *Item)

func registerTurnStartHook(f func(h *Hub, c *Conv, user *Item)) {
	turnStartHooks = append(turnStartHooks, f)
}

// turnEndHooks：一輪結束（running 已改回 false、接著送佇列之前）；outcome 是 outcomeCompleted／Interrupted／Failed
var turnEndHooks []func(h *Hub, c *Conv, outcome string)

func registerTurnEndHook(f func(h *Hub, c *Conv, outcome string)) {
	turnEndHooks = append(turnEndHooks, f)
}

// removeItem 從對話拿掉一筆，並通知開著的 view（removeItem）
func (h *Hub) removeItem(c *Conv, id string) {
	for i, it := range c.Items {
		if it.ID == id {
			c.Items = append(c.Items[:i:i], c.Items[i+1:]...)
			delete(c.dirtyItems, id)
			c.needSave = true
			h.sendToOpen(c.Meta.ID, map[string]any{"type": "removeItem", "conversationId": c.Meta.ID, "id": id})
			return
		}
	}
}

func init() {
	registerComposerDecorator(func(c *Conv, comp *Composer) {
		comp.Attachments = append(comp.Attachments, c.x.atts...)
		if c.x.importing > 0 {
			comp.Busy = true
			t := orDefault(c.x.busyText, "正在處理附件…")
			comp.BusyText = &t
		}
	})
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		hd.Ephemeral = c.Meta.Ephemeral
		if c.Meta.Ephemeral && c.Meta.IsDraft {
			hd.Title = "臨時對話"
		}
		// Claude 的提示快取從什麼時候開始閒置（送出前的提醒，網頁 claudeoptrules.cacheResumeWarning）
		if !c.running && c.x.idleSince > 0 && c.Meta.Provider == "Claude" && !c.Meta.IsDraft {
			s := c.x.idleSince
			hd.IdleSince = &s
		}
	})
	registerTurnStartHook(func(h *Hub, c *Conv, user *Item) {
		c.x.idleSince = 0
		c.x.lastActivity = nowMs()
	})
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		c.x.idleSince = nowMs()
		c.x.lastActivity = nowMs()
	})
}
