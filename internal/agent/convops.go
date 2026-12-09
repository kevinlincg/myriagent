package agent

import "github.com/kevinlincg/myriagent/internal/claude"

// 對話操作（回溯、取消插入、延伸、目標、輸出風格與主代理、額度等待、臨時對話、自動標題…）共用的狀態與接線。
// 各功能放自己的檔案（rewind.go、steer.go、goal.go…）；Conv／ConvMeta 只各多嵌入一個型別，標頭與輸入區的欄位由 fillConvOps 補上。

// convOpsMeta 是 meta.json 裡這一組功能的欄位（嵌入 ConvMeta，JSON 攤平）
type convOpsMeta struct {
	// ResumeAt：回溯對話的分支點（前一輪最後一則 assistant 的 uuid）；下一次啟動以 --resume-session-at 那則 --fork-session，新 session 開始後清掉
	ResumeAt string `json:"resumeAt,omitempty"`
	// Agent、OutputStyle：Claude 的主代理與輸出風格（空＝預設／照帳戶）
	Agent       string `json:"agent,omitempty"`
	OutputStyle string `json:"outputStyle,omitempty"`
	// Ephemeral：臨時對話（quickChat）：不列在清單與搜尋、關掉面板就刪
	Ephemeral bool `json:"ephemeral,omitempty"`
	// QuotaWait：額度用完、等重置後自動接著做
	QuotaWait *QuotaWait `json:"quotaWait,omitempty"`
	// 延伸出來的對話：Claude 逐字稿的副本（第一次啟動以它 --fork-session 分支）、來源對話
	ForkSourceTranscript string `json:"forkSourceTranscript,omitempty"`
	ForkedFrom           string `json:"forkedFrom,omitempty"`
	ForkedFromTitle      string `json:"forkedFromTitle,omitempty"`
}

// QuotaWait：等額度重置（Until 是毫秒時間）
type QuotaWait struct {
	AccountID string `json:"accountId"`
	Until     int64  `json:"until"`
}

// convOpsState 是 Conv 裡這一組功能的執行中狀態（只在記憶體）
type convOpsState struct {
	rewinding bool // 正在回溯或預覽（同時只做一次）
	forking   bool // 正在延伸成新對話
	titling   bool // 正在產生標題

	// /goal：進行中的目標（Stop hook；只在程序活著時有意義）、程序啟動時間
	goal          string
	procStartedAt int64

	// 插入（steer）：這一輪最近送出的訊息 uuid、CLI 是否已開始處理、看過的其他指令
	turnUuid    string
	turnStarted bool
	otherCmds   map[string]bool
	steered     *steerTarget // 最近插進這一輪、還可以試著取消的那則

	// 安全機制換過的模型
	modelSwitch   *modelSwitchState
	switchingBack bool

	quotaAttempts int // 額度重置後自動接著做的次數（使用者送出時歸零）

	hiddenTurn bool // 正在開始自動接續的一輪（不算使用者送出）

	agentDirty bool // 換了主代理但這一輪還在執行：結束後重開程序

	// 撤回回覆用：訊息 id → 它畫出來的回覆與思考項目 id；assistant 訊息的 uuid → 訊息 id（一輪結束清掉）
	msgItems map[string][]string
	uuidMsg  map[string]string
}

// fillConvOps 把這一組功能的標頭欄位補進去（header() 呼叫；持有 h.mu）
func (h *Hub) fillConvOps(c *Conv, hd *Header) {
	hd.Titling = c.titling
	if c.Meta.Provider == "Antigravity" {
		h.fillAgyHeader(c, hd) // agyworkspace_hub.go
	}
	if c.Meta.IsDraft && c.Meta.Provider != "Claude" {
		return
	}
	if c.Meta.Provider == "Claude" {
		hd.Goal = renderGoal(c)
		h.fillClaudeCustomizations(c, hd)
		hd.ModelSwitch = c.renderModelSwitch()
	}
	hd.QuotaWait = h.renderQuotaWait(c)
}

// composerSteered：composer.steered（最近插進這一輪、還可以取消的那則）
func (c *Conv) composerSteered() any {
	if s := c.steered; s != nil && c.running {
		return map[string]any{"id": s.itemID, "text": textFirstLine(s.text)}
	}
	return nil
}

// observeClaude 在每則 Claude 訊息交給共用流程之前看一眼（onClaudeMessage 呼叫；持有 h.mu）。回 true＝這則不要交出去
// （別的一輪的 result：插入的訊息排在後面時，CLI 先送前一則的 result）
func (h *Hub) observeClaude(c *Conv, msg map[string]any) bool {
	h.observeModelEvents(c, msg)
	switch str(msg, "type") {
	case "user":
		// --replay-user-messages 回送的使用者訊息：CLI 開始處理它了
		if u := str(msg, "uuid"); u != "" {
			h.steerObserved(c, u, true)
		}
	case "system":
		switch str(msg, "subtype") {
		case "command_lifecycle":
			if str(msg, "state") == "started" {
				h.steerObserved(c, str(msg, "command_uuid"), true)
			}
		case "init":
			c.procStartedAt = nowMs()
			// 回溯（--resume-session-at＋--fork-session）分支出新的 session：之後的逐字稿寫在新的 id；改記新的 id、清掉分支點，下一則訊息才不會又重開
			if sid := str(msg, "session_id"); sid != "" && sid != c.Meta.SessionID && c.Meta.ResumeAt != "" {
				c.Meta.SessionID, c.Meta.ResumeAt = sid, ""
				c.needSave = true
			}
			// 延伸出來的對話分支好了：之後照常以自己的 session 續接，不再從副本分支
			if c.Meta.ForkSourceTranscript != "" {
				h.forgetForkSource(c)
			}
		}
	case "result":
		if c.running && isResultForOtherTurn(c.turnUuid, c.turnStarted, str(msg, "user_message_uuid"), c.otherCmds) {
			return true
		}
	}
	return false
}

// claudeProcessGone：程序結束或被關掉（持有 h.mu）：目標跟著程序沒了、插入的訊息不能再取消
func (c *Conv) claudeProcessGone() {
	c.goal = ""
	c.steered = nil
	c.modelSwitch = nil
	c.dirtyHeader, c.dirtyComp = true, true
}

// 讓編譯器確認 claude 套件的選項有被用到（claudeSessionOptions 在 ensureSession 呼叫）
var _ = claude.Options{}

// claudeSessionOptions 把這一組功能要帶給 claude 程序的選項補上（ensureSession 呼叫；持有 h.mu）
func (h *Hub) claudeSessionOptions(c *Conv, a *Account, o *claude.Options) {
	if c.Meta.Agent != "" && !a.SafeMode {
		o.Agent = agentForLaunch(c.Meta.Agent, h.claudeAgentNames(a.ID))
	}
	if c.Meta.OutputStyle != "" && !a.SafeMode {
		o.OutputStyle = styleForLaunch(c.Meta.OutputStyle, h.claudeOutputStyles(a.ID))
	}
	if c.Meta.SessionStarted {
		switch {
		case c.Meta.ForkSourceTranscript != "":
			// 延伸出來的對話第一次啟動：以逐字稿副本分支，分支的 id 事先決定
			o.ResumeTranscript = c.Meta.ForkSourceTranscript
			o.ForkSession = true
			o.ResumeAt = c.Meta.ResumeAt
		case c.Meta.ResumeAt != "":
			o.ResumeAt = c.Meta.ResumeAt
		}
	}
	c.procStartedAt = nowMs()
	c.goal = ""
}

// removeItem 把一個項目從對話移除，並以 removeItem 通知開著這個對話的 view（持有 h.mu）
func (h *Hub) removeItem(c *Conv, it *Item) {
	for i, x := range c.Items {
		if x == it {
			c.Items = append(c.Items[:i:i], c.Items[i+1:]...)
			break
		}
	}
	delete(c.dirtyItems, it.ID)
	delete(c.pending, it.ID)
	for k, x := range c.toolItems {
		if x == it {
			delete(c.toolItems, k)
		}
	}
	c.needSave = true
	h.sendToOpen(c.Meta.ID, map[string]any{"type": "removeItem", "conversationId": c.Meta.ID, "id": it.ID})
}

// restoreAttachments 把被移除的使用者項目的附件還回輸入區。
// 依賴：輸入區的附件（attach／addFiles／pasteImage，另一條工作線）還沒移植到這裡——Composer.Attachments 目前恆為空，沒有地方可還；
// 附件功能進來之後在這裡把 it.Attachments 併進輸入區（同一個 id 不重複加）
func (c *Conv) restoreAttachments(it *Item) {}
