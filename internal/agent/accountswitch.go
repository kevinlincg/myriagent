package agent

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 額度用完（或登入失效）時自動換帳戶繼續（設定 autoSwitchAccount、autoSwitchCrossProvider；C# Hub/AgentHub.AccountSwitch.cs、AgentHub.QuotaWait.cs）：
// 各家的偵測（claudeconv.go、codexconv.go、acpconv.go 的小段）回報「這一輪因為訂閱額度用完而失敗」（switchOnQuota）或「登入失效」（switchOnLoginLost），
// 這一輪結束時（turn 結束掛鉤）改用同一種代理、同一個模型、還有額度、下一次重置最早的帳戶，隱藏送出接續訊息（前文節錄附在前面），
// 對話加一則 noticeKind accountSwitch 的提示。用完的帳戶記在記憶體到重置為止（不知道何時重置就 30 分鐘），這段時間不再被選，
// 同一個對話連續用完也不會在帳戶之間來回。挑不到接手的帳戶時交給 planQuotaWait／scheduleQuotaWait（quotawait.go）。
// 原帳戶恢復（登入失效的：重新登入、查得到用量）之後，閒置時換回去（維護每 30 秒）。
//
// 與 C# 的差異：Go 版還沒有執行中手動換帳戶／等背景工作結束才換／留守程序（Carried），所以這裡只做自動換與換回；
// 換回只在閒置的維護做（沒有「送出之前先換回」：Go 的送出流程沒有那個縫）；沒有 Remote Control 的閒置判斷。
// 換回之後的下一則訊息由 instructions 掛鉤附上前文節錄（新的 session 看不到先前的內容）。

// switchHub：中樞層級的狀態（只在記憶體）
type switchHub struct {
	exhausted map[string]time.Time // 帳戶 → 到什麼時候之前不當候選
	clock     func() time.Time     // 測試換成固定的
}

var switchHubs sync.Map // *Hub → *switchHub

// sw 取得中樞的換帳戶狀態（第一次用時建立）
func (h *Hub) sw() *switchHub {
	if v, ok := switchHubs.Load(h); ok {
		return v.(*switchHub)
	}
	v, _ := switchHubs.LoadOrStore(h, &switchHub{exhausted: map[string]time.Time{}, clock: time.Now})
	return v.(*switchHub)
}

func (h *Hub) switchNow() time.Time { return h.sw().clock() }

// switchConv：一個對話的換帳戶狀態（只在記憶體；home 另存 quotahome.json，重開之後仍會換回去）
type switchConv struct {
	quota *switchQuota // 這一輪收到的額度用完；這一輪結束時取用並清掉，新的一輪開始時也清掉
	login *switchLogin // 這一輪收到的登入失效
	// 登入失效、沒有換帳戶時已經提示過怎麼重新登入的帳戶：CLI 自己開的一輪會一輪接一輪失敗，同一個帳戶不重複提示；有一輪正常結束就清掉
	loginNoticeAccount string

	// Claude 這一輪的解析狀態（C# ClaudeStreamParser 的 rateLimitRejected 等）
	rateRejected    bool
	rateResets      *time.Time
	quotaReported   bool
	rateErrNotQuota bool
	loginReported   bool
	// Codex：這一輪 willRetry:false 的錯誤是額度用完（codexErrorInfo usageLimitExceeded），隨這一輪的結束回報
	codexUsageLimit bool

	home       *quotaHome
	homeLoaded bool
	recap      string // 換回原帳戶之後的第一個 session 要附的前文節錄（instructions 掛鉤）；這一輪結束清掉
}

type switchQuota struct{ resets *time.Time }
type switchLogin struct{ timeLimit bool }

var switchConvs sync.Map // *Conv → *switchConv

// swc 取得對話的換帳戶狀態（第一次用時建立並讀回記著的原帳戶；呼叫時持有 h.mu）
func (h *Hub) swc(c *Conv) *switchConv {
	var st *switchConv
	if v, ok := switchConvs.Load(c); ok {
		st = v.(*switchConv)
	} else {
		v, _ := switchConvs.LoadOrStore(c, &switchConv{})
		st = v.(*switchConv)
	}
	if !st.homeLoaded {
		st.homeLoaded = true
		if b, err := os.ReadFile(filepath.Join(h.convDir(c.Meta.ID), "quotahome.json")); err == nil {
			var home quotaHome
			if json.Unmarshal(b, &home) == nil && home.AccountID != "" {
				st.home = &home
			}
		}
	}
	return st
}

// setHome 記下（或清掉）原帳戶，並存檔
func (st *switchConv) setHome(h *Hub, c *Conv, home *quotaHome) {
	st.home, st.homeLoaded = home, true
	path := filepath.Join(h.convDir(c.Meta.ID), "quotahome.json")
	if home == nil {
		_ = os.Remove(path)
		return
	}
	if !c.Meta.IsDraft {
		writeJSON(path, home)
	}
}

func init() {
	// 新的一輪開始：上一輪沒用掉的額度用完、登入失效不再算
	registerTurnHook(func(h *Hub, c *Conv) {
		st := h.swc(c)
		st.quota, st.login = nil, nil
		st.codexUsageLimit = false
	}, nil)
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) { h.switchTurnEnd(c, outcome) })
	// 換回原帳戶之後的第一個 session 看不到先前的對話：前文節錄附在附加說明後面
	registerInstructions(func(h *Hub, c *Conv) string {
		if v, ok := switchConvs.Load(c); ok {
			return v.(*switchConv).recap
		}
		return ""
	})
	registerStartHook(func(h *Hub) {
		stop := make(chan struct{})
		switchStop.Store(h, stop)
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					h.mu.Lock()
					h.switchTickReturnHome(h.switchNow())
					h.mu.Unlock()
					h.kick()
				}
			}
		}()
	})
	registerShutdownHook(func(h *Hub) {
		if v, ok := switchStop.LoadAndDelete(h); ok {
			close(v.(chan struct{}))
		}
		switchHubs.Delete(h)
	})
}

var switchStop sync.Map // *Hub → chan struct{}

// ---- 偵測的入口（各家 CLI 的 conv 檔呼叫；持有 h.mu） ----

// switchOnQuota：會話回報這一輪因為訂閱額度用完而失敗：記下這個帳戶用完到何時、立即排一次用量重查；在執行中的一輪就記給這一輪結束時用。
// resets：CLI 回報的重置時間（沒有或已過就由用量快照推）
func (h *Hub) switchOnQuota(c *Conv, resets *time.Time) {
	now := h.switchNow()
	if resets == nil || !resets.After(now) {
		resets = nil
		if a := h.account(c.Meta.AccountID); a != nil && a.rt.usage != nil {
			resets = switchExhaustedResetsAt(a.rt.usage.Windows, c.Meta.Model, now)
		}
	}
	h.sw().exhausted[c.Meta.AccountID] = switchExhaustedUntil(resets, now)
	if resets != nil {
		log.Printf("對話 %s 的帳戶 %s 額度用完（%s）", c.Meta.ID, c.Meta.AccountID, resets.Format(time.RFC3339))
	} else {
		log.Printf("對話 %s 的帳戶 %s 額度用完（重置時間不明）", c.Meta.ID, c.Meta.AccountID)
	}
	h.accountQuotaExhausted(c.Meta.AccountID)
	if c.running {
		h.swc(c).quota = &switchQuota{resets: resets}
	}
}

// switchOnLoginLost：會話回報登入失效：這個帳戶 30 分鐘內不當換帳戶的候選（CLI 換發被拒時清空憑證檔，監看會把帳戶改判未登入；這段時間先擋著）
func (h *Hub) switchOnLoginLost(c *Conv, timeLimit bool) {
	h.sw().exhausted[c.Meta.AccountID] = switchExhaustedUntil(nil, h.switchNow())
	log.Printf("對話 %s 的帳戶 %s 登入失效（%s）", c.Meta.ID, c.Meta.AccountID, map[bool]string{true: "到了使用期限", false: "過期、被撤銷或已登出"}[timeLimit])
	if c.running {
		h.swc(c).login = &switchLogin{timeLimit: timeLimit}
	}
}

// switchObserveClaude：看一眼每則 Claude 訊息（onClaudeMessage 呼叫）。形狀照 C# ClaudeStreamParser：
//   - rate_limit_event：額度被拒（帶 rateLimitType 或 resetsAt；兩個都沒有的是暫時性的 429，不算）記成這一輪被拒，之後又回報可以用就不算
//   - 頂層 assistant 的合成訊息：error rate_limit ＋ api_error usage_limit_reached 等 → 額度用完；error authentication_failed ＋ 要重新登入的文字 → 登入失效
//   - 失敗的 result：沒看到合成訊息時，api_error usage_limit_reached 或這一輪額度被拒之後失敗也算；文字是要重新登入的幾句算登入失效
func (h *Hub) switchObserveClaude(c *Conv, msg map[string]any) {
	st := h.swc(c)
	switch str(msg, "type") {
	case "rate_limit_event":
		info, _ := msg["rate_limit_info"].(map[string]any)
		if isClaudeQuotaRejection(info) {
			st.rateRejected = true
			if t := claudeResetsAtOf(info); t != nil {
				st.rateResets = t
			}
		} else if !strings.EqualFold(jstr(info, "status"), "rejected") {
			st.rateRejected, st.rateResets = false, nil
		}
	case "assistant":
		if isSubagent(msg) {
			return
		}
		if !st.quotaReported && claudeIsUsageLimitMessage(msg, st.rateRejected) {
			st.quotaReported = true
			resets := claudeUsageLimitResetsAt(msg)
			if resets == nil {
				resets = st.rateResets
			}
			h.switchOnQuota(c, resets)
		} else if e, _ := msg["error"].(string); e == "rate_limit" {
			st.rateErrNotQuota = true
		}
		if !st.loginReported {
			if tl, ok := claudeLoginLostOf(msg); ok {
				st.loginReported = true
				h.switchOnLoginLost(c, tl)
			}
		}
	case "result":
		failed, _ := msg["is_error"].(bool)
		failed = failed && !c.stopping
		if !st.quotaReported && failed && (claudeIsUsageLimitResult(msg) || st.rateRejected && !st.rateErrNotQuota) {
			h.switchOnQuota(c, st.rateResets)
		}
		st.rateRejected, st.rateResets, st.quotaReported, st.rateErrNotQuota = false, nil, false, false
		if !st.loginReported && failed {
			if tl, ok := claudeLoginLostOf(msg); ok {
				h.switchOnLoginLost(c, tl)
			}
		}
		st.loginReported = false
	}
}

// switchCodexError：Codex 的 error 通知（willRetry:false 的最後一則）帶 usageLimitExceeded：記下，隨這一輪的結束回報
func (h *Hub) switchCodexError(c *Conv, e map[string]any) {
	if usageLimitError(e) {
		h.swc(c).codexUsageLimit = true
	}
}

// switchCodexTurnCompleted：Codex 的 turn/completed（codexFinishTurn 之前呼叫）：這一輪的 error 通知或 turn 的 error 帶 usageLimitExceeded，
// 而且不是被停止的，算額度用完
func (h *Hub) switchCodexTurnCompleted(c *Conv, turn map[string]any, status string) {
	st := h.swc(c)
	limit := st.codexUsageLimit
	st.codexUsageLimit = false
	if status == "interrupted" {
		return
	}
	if e, ok := turn["error"].(map[string]any); ok && usageLimitError(e) {
		limit = true
	}
	if limit {
		h.switchOnQuota(c, nil)
	}
}

// switchAcpPromptFailed：ACP（Antigravity）這一輪的 session/prompt 以錯誤回應：訂閱額度或點數耗盡的錯誤文字算額度用完
func (h *Hub) switchAcpPromptFailed(c *Conv, flavor, errText string) {
	if flavor == "Antigravity" && agyQuotaExhausted(errText) {
		h.switchOnQuota(c, nil)
	}
}

// switchGrokBilling：Grok 沒有帶內的額度錯誤：每一輪非中斷結束後查 _x.ai/billing，鎖定才算額度用完。查詢在鎖外跑（逾時 10 秒），
// 做完才結束這一輪（到達順序：先回報額度用完、再結束，這一輪結束的掛鉤才看得到）。只在開著自動換帳戶或等額度重置時查。
// 回 true＝這一輪的結束交給這裡（呼叫端不要再 endTurn）
func (h *Hub) switchGrokBilling(c *Conv, p *acpProc, interrupted bool) bool {
	if p.fl.key() != "Grok" || interrupted || p.conn == nil || !(h.settingBool("autoSwitchAccount") || h.settingBool("autoResumeAfterQuota")) {
		return false
	}
	conn, convID := p.conn, c.Meta.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, e := conn.Request(ctx, "_x.ai/billing", map[string]any{})
		cancel()
		locked, resets := false, (*time.Time)(nil)
		if e == nil {
			bm, _ := res.(map[string]any)
			if windows, _, ok := parseGrokBilling(bm); ok {
				for _, w := range windows {
					if w.Locked {
						locked = true
						if w.ResetsAt > 0 && resets == nil {
							t := time.UnixMilli(w.ResetsAt)
							resets = &t
						}
					}
				}
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if h.convs[convID] != c || !c.running {
			return
		}
		if locked {
			h.switchOnQuota(c, resets)
		}
		h.endTurn(c)
	}()
	return true
}

// ---- 這一輪結束時 ----

// switchPlan：這一輪結束時要不要換帳戶：account 不為 nil＝換到它；noCandidate 不為空＝換不了、要加的提示；waitUntil＝等這個時間後自動接著做
type switchPlan struct {
	account     *Account
	fromResets  *time.Time
	toResetsMs  int64
	noCandidate string
	waitUntil   *time.Time
	login       *switchLogin
}

// switchCandidates：換帳戶的候選（登入已經到了使用期限的照未登入算）
func (h *Hub) switchCandidates(now time.Time) []switchCandidate {
	var out []switchCandidate
	for i, a := range h.accounts {
		cand := switchCandidate{id: a.ID, provider: a.Provider, status: switchStatus(a.status, a.rt.loginExpiresAt, now), order: i}
		for _, m := range a.models {
			cand.models = append(cand.models, m.Value)
		}
		if a.rt.usage != nil {
			cand.windows = a.rt.usage.Windows
		}
		out = append(out, cand)
	}
	return out
}

func (h *Hub) switchHasOthers(c *Conv, cross bool) bool {
	for _, a := range h.accounts {
		if a.ID != c.Meta.AccountID && (cross || a.Provider == c.Meta.Provider) {
			return true
		}
	}
	return false
}

func (h *Hub) switchChooseFor(c *Conv, now time.Time, cross bool) *switchChoice {
	return switchChoose(c.Meta.Provider, c.Meta.AccountID, c.Meta.Model, h.switchCandidates(now), h.sw().exhausted, now, cross)
}

// switchPlanFor：取用並清掉這一輪的額度用完與登入失效，決定要不要換帳戶（C# PlanAccountSwitch）。設定關著、這一輪是被停止的、草稿、
// 這種代理不支援時不換；挑不到接手的帳戶時，有其他同種帳戶才給提示。只做決定，不改狀態（例外：登入失效記下提示過的帳戶）
func (h *Hub) switchPlanFor(c *Conv, outcome string) *switchPlan {
	st := h.swc(c)
	quota, login := st.quota, st.login
	st.quota, st.login = nil, nil
	if login != nil {
		return h.switchPlanLogin(c, st, login, outcome)
	}
	if quota == nil || outcome == turnInterrupted || c.Meta.IsDraft {
		return nil
	}
	now := h.switchNow()
	wait := h.planQuotaWait(c, quota.resets, now)
	if !h.settingBool("autoSwitchAccount") || !switchSupports(c.Meta.Provider) {
		if wait != nil {
			return &switchPlan{fromResets: quota.resets, waitUntil: wait}
		}
		return nil
	}
	cross := h.settingBool("autoSwitchCrossProvider")
	if ch := h.switchChooseFor(c, now, cross); ch != nil {
		if a := h.account(ch.id); a != nil {
			return &switchPlan{account: a, fromResets: quota.resets, toResetsMs: ch.resetsAt}
		}
	}
	others := h.switchHasOthers(c, cross)
	log.Printf("對話 %s 額度用完，沒有可以接手的帳戶（%s）", c.Meta.ID, map[bool]string{true: "其他帳戶都不合格", false: "沒有其他可選帳戶"}[others])
	if wait != nil {
		return &switchPlan{fromResets: quota.resets, waitUntil: wait}
	}
	if others {
		return &switchPlan{fromResets: quota.resets, noCandidate: switchNoCandidateNotice(c.Meta.Provider, cross)}
	}
	return nil
}

// switchPlanLogin：登入失效的這一輪結束時：照額度用完的挑法換到別的帳戶，不等重置（不知道什麼時候會重新登入）。換不了時提示在 app 裡怎麼重新登入；
// 同一個帳戶只提示一次（loginNoticeAccount）
func (h *Hub) switchPlanLogin(c *Conv, st *switchConv, login *switchLogin, outcome string) *switchPlan {
	if outcome != turnFailed || c.Meta.IsDraft {
		return nil
	}
	label := ""
	if a := h.account(c.Meta.AccountID); a != nil {
		label = a.Label
	}
	var notice string
	if h.settingBool("autoSwitchAccount") && switchSupports(c.Meta.Provider) {
		now := h.switchNow()
		cross := h.settingBool("autoSwitchCrossProvider")
		if ch := h.switchChooseFor(c, now, cross); ch != nil {
			if a := h.account(ch.id); a != nil {
				return &switchPlan{account: a, toResetsMs: ch.resetsAt, login: login}
			}
		}
		if h.switchHasOthers(c, cross) {
			notice = switchLoginLostNoCandidateNotice(label, login.timeLimit, c.Meta.Provider, cross)
		} else {
			notice = switchLoginLostHint(label, login.timeLimit)
		}
	} else {
		notice = switchLoginLostHint(label, login.timeLimit)
	}
	if st.loginNoticeAccount == c.Meta.AccountID {
		return nil
	}
	st.loginNoticeAccount = c.Meta.AccountID
	return &switchPlan{noCandidate: notice, login: login}
}

// switchTurnEnd：turn 結束掛鉤（endTurn 在接著送佇列之前呼叫；持有 h.mu）。錯誤項目已由各家加好，這裡接在後面加提示、換帳戶或排等待
func (h *Hub) switchTurnEnd(c *Conv, outcome string) {
	if h.finishRequestedContextSwitch(c) {
		return
	}
	st := h.swc(c)
	st.recap = ""
	plan := h.switchPlanFor(c, outcome)
	// 有一輪正常結束：之後再登入失效時重新提示怎麼重新登入
	if outcome == turnCompleted {
		st.loginNoticeAccount = ""
	}
	if plan == nil {
		return
	}
	now := h.switchNow()
	switch {
	case plan.account != nil:
		h.switchContinue(c, plan)
	default:
		if plan.noCandidate != "" {
			c.notice(h, "", plan.noCandidate)
		}
		// 額度用完、沒有帳戶可以接手：等重置後自動接著做（項目順序在錯誤與提示之後）
		if plan.waitUntil != nil {
			h.scheduleQuotaWait(c, *plan.waitUntil, now)
		}
		c.changed()
	}
}

// ---- 換帳戶 ----

// switchHasBackground：舊程序還有背景工作（換帳戶會關掉程序，背景工作跟著停）
func (h *Hub) switchHasBackground(c *Conv) bool {
	return h.bgWorkCount(c) > 0 || len(h.shownPrograms(c.Meta.ID)) > 0
}

// switchApplyAccountChange：換帳戶的核心（自動換與換回共用；呼叫端確認不在執行中）：關掉原本的程序、改由新帳戶開新 session
// （下一次送出附前文節錄）；換到另一家時模型、推理強度與權限模式照新對話的預設。不存檔、不加提示
func (h *Hub) switchApplyAccountChange(c *Conv, a *Account) (bool, error) {
	native, err := h.prepareContextAccountChange(c, a)
	if err != nil {
		return false, err
	}
	same := c.Meta.Provider == a.Provider
	c.Meta.AccountID, c.Meta.Provider = a.ID, a.Provider
	if !native {
		c.Meta.SessionID, c.Meta.SessionStarted = "", false
		c.Meta.ResumeAt, c.Meta.ForkSourceTranscript = "", ""
	}
	c.goal = ""
	setDefaults := func() {
		d := h.conversationDefault(a.Provider)
		model := "default"
		if d.Model != nil {
			model = *d.Model
		} else if m := h.settings.LastModel[a.ID]; m != "" {
			model = m
		}
		c.Meta.Model, c.Meta.Effort = model, "default"
	}
	if !same {
		setDefaults()
		c.Meta.Permission = h.conversationDefault(a.Provider).Permission
		c.Meta.Agent, c.Meta.OutputStyle = "", ""
		c.Meta.CodexServiceTier, c.Meta.CodexMode, c.Meta.CodexSkills = "", "", nil
	} else if !switchIsDefaultModel(c.Meta.Model) {
		// 同種代理換帳戶：新帳戶已知模型清單不含原本選的訂閱專屬模型就退回預設
		var values []string
		for _, m := range a.models {
			if m.Value != "default" {
				values = append(values, m.Value)
			}
		}
		if len(values) > 0 && !switchSupportsModel(values, c.Meta.Model) {
			setDefaults()
		}
	}
	c.changed()
	return native, nil
}

// switchPublish：換帳戶之後開著這個對話的畫面整份重送（標頭的帳戶與模型清單）、帳戶卡的執行數更新
func (h *Hub) switchPublish(c *Conv) {
	for v := range h.views {
		if v.open[c.Meta.ID] {
			h.sendTo(v, h.conversationMsg(c, nil))
		}
	}
	h.pushAccounts()
}

// switchRestoreHome：換回原帳戶之後還原換走之前的設定：模型與推理強度（原帳戶已知的模型清單沒有那個模型就不還原）；跨代理換回的另外還原權限模式、自訂代理與輸出風格
func (h *Hub) switchRestoreHome(c *Conv, home *quotaHome, cross bool, modelBefore, effortBefore string) {
	if switchRestoresHomeModel(home, cross, modelBefore, effortBefore) {
		var values []string
		if a := h.account(c.Meta.AccountID); a != nil {
			for _, m := range a.models {
				values = append(values, m.Value)
			}
		}
		if switchSupportsModel(values, home.Model) {
			c.Meta.Model, c.Meta.Effort = home.Model, home.Effort
		}
	}
	if cross {
		c.Meta.Permission = home.Permission
		c.Meta.Agent, c.Meta.OutputStyle = home.Agent, home.OutputStyle
	}
}

// switchContinue：換到接手的帳戶並隱藏送出接續訊息（這一輪已收尾、running 已是 false）：中斷前的步驟與背景工作要在關掉舊程序之前記下。
// 記下原帳戶（連續換了好幾個帳戶時一直是第一個），它的額度恢復（登入失效換走的：重新登入）後換回去；接手的就是原帳戶時當成換回
func (h *Hub) switchContinue(c *Conv, plan *switchPlan) bool {
	return h.queueContextAction(c, func() { h.switchContinueNow(c, plan) })
}

func (h *Hub) switchContinueNow(c *Conv, plan *switchPlan) bool {
	st := h.swc(c)
	account := plan.account
	previous := h.account(c.Meta.AccountID)
	fromProvider := c.Meta.Provider
	steps := quotaRecentSteps(c.Items)
	backgroundStopped := h.switchHasBackground(c)
	now := h.switchNow()
	log.Printf("對話 %s %s，自動由帳戶 %s 改用 %s 繼續", c.Meta.ID, map[bool]string{true: "的帳戶登入失效", false: "額度用完"}[plan.login != nil], c.Meta.AccountID, account.ID)

	home := st.home
	if home == nil {
		home = &quotaHome{AccountID: c.Meta.AccountID, ExhaustedAt: now.UnixMilli(), Model: c.Meta.Model, Effort: c.Meta.Effort,
			Permission: c.Meta.Permission, Agent: c.Meta.Agent, OutputStyle: c.Meta.OutputStyle, LoginLost: plan.login != nil}
		if plan.fromResets != nil {
			home.ResetsAt = plan.fromResets.UnixMilli()
		}
	}
	modelBefore, effortBefore := c.Meta.Model, c.Meta.Effort
	native, err := h.switchApplyAccountChange(c, account)
	if err != nil {
		c.notice(h, "accountSwitch", "自動交接尚未完成，原對話與帳戶已保留："+err.Error())
		c.changed()
		return false
	}
	backHome := account.ID == home.AccountID
	if backHome {
		h.switchRestoreHome(c, home, fromProvider != account.Provider, modelBefore, effortBefore)
		st.setHome(h, c, nil)
	} else {
		home.SwitchedModel, home.SwitchedEffort = c.Meta.Model, c.Meta.Effort
		st.setHome(h, c, home)
	}
	h.switchPublish(c)

	homeLabel := ""
	if !backHome {
		if a := h.account(home.AccountID); a != nil {
			homeLabel = a.Label
		}
	}
	prevLabel := ""
	if previous != nil {
		prevLabel = previous.Label
	}
	notice := switchNoticeText(prevLabel, plan.fromResets, account.Label, plan.toResetsMs, now, homeLabel, plan.login != nil, plan.login != nil && plan.login.timeLimit, home.LoginLost)
	c.notice(h, "accountSwitch", notice)
	if native {
		c.notice(h, "accountSwitch", "將嘗試續接原 session；完整交接資料亦已保存，CLI 無法續接時可改用。")
	}
	c.changed()
	text := switchContinuation(account.Provider, steps, backgroundStopped, fromProvider, plan.login != nil)
	h.startHiddenTurn(c, text)
	return true
}

// switchIdle：等額度重置期間（tickQuotaWait）有別的帳戶可以接手（同 switchPlanFor 的挑法）就換過去；換了回 true
func (h *Hub) switchIdle(c *Conv, w *QuotaWait, now time.Time) bool {
	if !h.settingBool("autoSwitchAccount") || !switchSupports(c.Meta.Provider) {
		return false
	}
	ch := h.switchChooseFor(c, now, h.settingBool("autoSwitchCrossProvider"))
	if ch == nil {
		return false
	}
	a := h.account(ch.id)
	if a == nil {
		return false
	}
	from := time.UnixMilli(w.Until).Add(-quotaGrace)
	return h.switchContinue(c, &switchPlan{account: a, fromResets: &from, toResetsMs: ch.resetsAt})
}

// ---- 換回原帳戶 ----

// switchTryReturnHome：額度用完自動換到別的帳戶之後，原帳戶的額度恢復了就換回去（登入失效換走的：重新登入、查得到用量之後）。只在安全的時候換：
// 不在執行中、沒有存活的背景工作、沒有等你回應的卡片、沒有回溯點、沒有進行中的 /goal 目標。設定關著時不換（記著的原帳戶留著）；原帳戶已移除時不再記著。
// 換回時關掉程序、下一則訊息附前文節錄，跨代理換回的另外還原換走之前的模型、推理強度、權限模式等，加一則提示。回 true＝換回去了
func (h *Hub) switchTryReturnHome(c *Conv, now time.Time) bool {
	st := h.swc(c)
	home := st.home
	if home == nil || !h.settingBool("autoSwitchAccount") || c.running || c.Meta.IsDraft {
		return false
	}
	account := h.account(home.AccountID)
	if account == nil || account.ID == c.Meta.AccountID {
		st.setHome(h, c, nil)
		return false
	}
	if h.switchHasBackground(c) || c.Meta.ResumeAt != "" || c.goal != "" || c.waiting() {
		return false
	}
	exhaustedUntil := h.sw().exhausted[account.ID]
	if !switchHomeRecovered(home, switchStatus(account.status, account.rt.loginExpiresAt, now), account.rt.usage, exhaustedUntil, now) {
		return false
	}
	previous := h.account(c.Meta.AccountID)
	fromProvider, modelBefore, effortBefore := c.Meta.Provider, c.Meta.Model, c.Meta.Effort
	log.Printf("對話 %s 的原帳戶 %s %s，由帳戶 %s 換回（閒置時）", c.Meta.ID, account.ID, map[bool]string{true: "已重新登入", false: "額度已恢復"}[home.LoginLost], c.Meta.AccountID)
	if _, err := h.switchApplyAccountChange(c, account); err != nil {
		c.notice(h, "accountSwitch", "完整交接未完成，暫不換回原帳戶："+err.Error())
		return false
	}
	st.setHome(h, c, nil)
	h.switchRestoreHome(c, home, fromProvider != account.Provider, modelBefore, effortBefore)
	prevLabel := ""
	if previous != nil {
		prevLabel = previous.Label
	}
	c.notice(h, "accountSwitch", switchReturnNotice(account.Label, prevLabel, home.LoginLost))
	st.recap = ""
	c.changed()
	h.switchPublish(c)
	return true
}

// switchTickReturnHome（維護，每 30 秒）：記著原帳戶的閒置對話，原帳戶的額度恢復了就換回去。呼叫時持有 h.mu
func (h *Hub) switchTickReturnHome(now time.Time) {
	// 原生 writer 收尾會暫時放鎖；不要跨放鎖區段持有 map iterator。
	convs := make([]*Conv, 0, len(h.convs))
	for _, c := range h.convs {
		convs = append(convs, c)
	}
	for _, c := range convs {
		if h.convs[c.Meta.ID] != c {
			continue
		}
		if h.finishRequestedContextSwitch(c) {
			continue
		}
		if v, ok := switchConvs.Load(c); ok && v.(*switchConv).home == nil && v.(*switchConv).homeLoaded {
			continue
		}
		h.switchTryReturnHome(c, now)
	}
}
