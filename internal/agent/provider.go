package agent

import (
	"fmt"
	"github.com/kevinlincg/myriagent/internal/render"
	"time"
)

// Provider 是一種代理 CLI 的接法（Claude、Codex、Antigravity、Grok 各一個）。
// 中樞的共用流程（送出、佇列、停止、卡片回應、換選項）只透過這個介面碰 CLI；各家的程序與串流解讀放在各自的檔案。
// 所有方法都在持有 h.mu 時呼叫；要等 I/O 的事放到 goroutine，回來時自己拿鎖。
type Provider interface {
	// Send 送出一則使用者訊息、開始一輪（必要時先啟動程序）。使用者項目已經由中樞加好；失敗回錯誤（中樞會加錯誤提示、結束這一輪）
	Send(h *Hub, c *Conv, text string, images [][2]string) error
	// Stop 停止這一輪（程序留著）
	Stop(h *Hub, c *Conv)
	// Approve／Answer／ApprovePlan 回應等使用者的卡片（c.pending 裡的請求已由中樞取出，卡片狀態由各家更新）
	Approve(h *Hub, c *Conv, it *Item, p *pendingRequest, choice, message string)
	Answer(h *Hub, c *Conv, it *Item, p *pendingRequest, answers map[string][]string, skip bool)
	ApprovePlan(h *Hub, c *Conv, it *Item, p *pendingRequest, choice, message string)
	// SetOption 換模型、推理強度或權限模式之後呼叫（Meta 已經改好）；回 false＝這一家要下一則訊息重開程序才生效
	SetOption(h *Hub, c *Conv, key, value string) bool
	// Alive 這個對話的程序還在
	Alive(c *Conv) bool
	// Close 結束這個對話的程序（不等它結束）
	Close(c *Conv)
	// RefreshAccount 讀帳戶的登入狀態（同步、要快；要跑 CLI 的放 goroutine）
	RefreshAccount(h *Hub, a *Account)
	// Steer 執行中送出的訊息能直接插進這一輪
	Steer() bool
}

var providers = map[string]Provider{}

func registerProvider(name string, p Provider) { providers[name] = p }

func (h *Hub) provider(c *Conv) Provider { return providers[c.Meta.Provider] }

// startTurn 送出一則訊息、開始一輪（呼叫時持有 h.mu）
func (h *Hub) startTurn(c *Conv, text string) { h.startTurnWith(c, text, nil) }

// startTurnWith 送出一則帶附件的訊息。附件的說明（路徑、影片畫面）接在文字後面，圖片以 base64 交給 Send；
// 原始的附件放在 c.x.sendAttachments，要自己處理附件的代理（例如只收文字的）可以改用它
func (h *Hub) startTurnWith(c *Conv, text string, atts []Attachment) {
	h.beginTurn(c, text, atts, "", "")
}

// startHiddenTurn：隱藏送出（系統的接續訊息：API 過載後重試、app 重開後接續、額度重置後接著做）：不建使用者項目，改加一則提示
func (h *Hub) startHiddenTurn(c *Conv, text, notice, noticeKind string) {
	h.beginTurn(c, text, nil, notice, noticeKind)
}

func (h *Hub) beginTurn(c *Conv, text string, atts []Attachment, notice, noticeKind string) {
	p := h.provider(c)
	if p == nil {
		c.errorItem(fmt.Sprintf("這一版還不支援 %s 的對話", c.Meta.Provider))
		c.changed()
		return
	}
	var user *Item
	if notice == "" {
		user = c.addItem("User")
		user.Text = text
		user.HTML = renderUserText(text)
		user.Attachments = atts
	} else {
		c.notice(h, noticeKind, notice)
	}
	c.x.hiddenTurn = notice != ""
	c.running, c.stopping = true, false
	c.startedAt = nowMs()
	c.status = "思考中…"
	c.Meta.UpdatedAt = nowMs()
	for _, f := range turnBeginHooks {
		f(h, c, user)
	}
	c.changed()
	for _, f := range turnStartHooks {
		f(h, c)
	}
	c.dirtyComp = true
	full, images := attachmentPayload(text, atts)
	uuid := newUUID()
	if user != nil {
		user.CliUUID = uuid
	}
	c.x.sendAttachments, c.x.sendUUID = atts, uuid
	err := p.Send(h, c, full, images)
	c.x.sendAttachments, c.x.sendUUID = nil, ""
	if err != nil {
		c.running = false
		c.status = ""
		c.errorItem("沒辦法開始這一輪：" + err.Error())
	}
	h.kick()
}

// 一輪的結果（finishTurn；同 turnhooks.go 的 turnCompleted…）
const (
	outcomeCompleted   = turnCompleted
	outcomeInterrupted = turnInterrupted
	outcomeFailed      = turnFailed
)

// endTurn 是各家在一輪結束時呼叫的共用收尾（結果照 turnOutcome：按了停止是 interrupted，這一輪有錯誤項目是 failed）。
// 佇列照舊一律接著送（其他代理的既有行為）；Claude 走 finishTurn，照 C# 被停止或失敗時佇列暫停
func (h *Hub) endTurn(c *Conv) { h.closeTurn(c, turnOutcome(c), false) }

// finishTurn：一輪結束的收尾，只有正常結束時接著送佇列（C# CompleteTurn：被停止或失敗時佇列暫停並加提示，
// 按送出〔空白送出〕才從第一則接著送）
func (h *Hub) finishTurn(c *Conv, outcome string) { h.closeTurn(c, outcome, true) }

func (h *Hub) closeTurn(c *Conv, outcome string, pauseQueue bool) {
	c.running, c.stopping = false, false
	c.status = ""
	c.Meta.UpdatedAt = nowMs()
	if !h.viewing(c.Meta.ID) {
		c.unread = true
		if len(c.queue) == 0 {
			h.notify(c, "代理已回覆")
		}
	}
	switch {
	case !pauseQueue:
	case outcome == outcomeFailed:
		if len(c.queue) > 0 && !c.x.retryScheduled {
			c.notice(h, "", "排隊的訊息已暫停，按送出繼續")
		}
	case outcome == outcomeInterrupted:
		c.notice(h, "", stoppedTurnNotice(len(c.queue) > 0, c.x.bg.count()))
	}
	for _, f := range turnEndHooks {
		f(h, c, outcome)
	}
	c.changed()
	c.dirtyComp = true
	h.fireConvEvent(convTurnEnded, nil, c)
	if (outcome == outcomeCompleted || !pauseQueue) && len(c.queue) > 0 && !c.running {
		next := c.queue[0]
		c.queue = c.queue[1:]
		h.startTurnWith(c, next.Text, next.Attachments)
	}
}

// stoppedTurnNotice：按了停止之後的說明（BackgroundWorkRules.StoppedTurnNotice）。Claude 按停止不砍背景工作：還有背景工作在跑時說明它們繼續執行
func stoppedTurnNotice(queuePaused bool, backgroundLeft int) string {
	head := "已停止這一輪"
	if queuePaused {
		head = "已停止這一輪（排隊的訊息暫停，按送出繼續）"
	}
	if backgroundLeft <= 0 {
		return head
	}
	what := "背景工作"
	if backgroundLeft > 1 {
		what = fmt.Sprintf("%d 個背景工作", backgroundLeft)
	}
	return head + "。" + what + "繼續執行，完成時 Claude 會收到通知並接著處理；要停下按狀態列的「停止」。"
}

// closeSession 結束程序（下一則訊息以新的設定重開）
func (h *Hub) closeSession(c *Conv) {
	if p := h.provider(c); p != nil {
		p.Close(c)
	}
}

func (h *Hub) alive(c *Conv) bool {
	p := h.provider(c)
	return p != nil && p.Alive(c)
}

var _ = time.Second

// respondCard：approve／approvePlan／answer／skipQuestion 共用的前半段（找卡片、取出等待中的請求）
func (h *Hub) respondCard(c *Conv, cmd string, msg map[string]any) {
	itemID := str(msg, "itemId")
	pr := c.pending[itemID]
	it := c.item(itemID)
	p := h.provider(c)
	if pr == nil || it == nil || p == nil {
		return
	}
	delete(c.pending, itemID)
	switch cmd {
	case "approve":
		p.Approve(h, c, it, pr, str(msg, "choice"), str(msg, "message"))
	case "approvePlan":
		p.ApprovePlan(h, c, it, pr, str(msg, "choice"), str(msg, "message"))
	case "answer":
		p.Answer(h, c, it, pr, toAnswers(msg["answers"]), false)
	case "skipQuestion":
		p.Answer(h, c, it, pr, nil, true)
	}
	if c.running {
		c.status = "思考中…"
	}
	c.touch(it)
	c.changed()
}

func renderUserText(s string) string { return render.Text(s) }

// notify 發系統通知（設定 notifications 關掉時不發）：只送給一個 view，多個視窗不會重複跳
func (h *Hub) notify(c *Conv, body string) {
	if !h.settingBool("notifications") {
		return
	}
	for v := range h.views {
		if v.ready && v.mode == "main" {
			h.sendTo(v, map[string]any{"type": "nativeNotify", "title": c.Meta.Title, "body": body, "conversationId": c.Meta.ID})
			return
		}
	}
}
