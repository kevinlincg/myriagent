package agent

import (
	"fmt"
	"strings"
	"sync"
)

// CLI 熱更新（精簡版；C# 的 AgentHub.Restart.cs、CliRestartRules.cs、ContinuationRules.cs）。
//
// C# 那一整套更新屏障（排空、波次、屏障期間暫存送出、安全點重開、continue.json）是為了 Windows 設計的：
// npm 換檔時執行中的 .exe 被占用（EBUSY）。macOS 與 Linux 上執行中的程序握著原本的 inode，更新可以和對話同時進行，
// 所以這裡只留政策表的精簡版：
//   - 沒有程序：什麼都不用做；
//   - 閒置：立刻關掉程序，下一則訊息自然用新版（redetectCLI 已做）；
//   - 這一輪還在跑（含等你回應的卡片）：記一筆「還在跑舊版」，等這一輪結束時（turnhooks.go 的結束回呼）才關掉程序；
//   - 「立即套用」（cliApplyNow）：停下、關掉、隱藏送出接續訊息；
//   - 「繼續」（cliContinue）：沒有自動接續的對話由使用者按下去接續。
// cliCancelUpdate：Unix 上沒有「排空中」階段（CliView.update.phase 恆不是 draining），沒有東西可取消，所以只是認得指令。

// 換版狀態（HeaderRestart.state 的子集）
const (
	restartWaitingUser = "waitingUser" // 等你回應（核准、問卷、計畫確認）
	restartWaitingTurn = "waitingTurn" // 這一輪結束後切換
	restartContinued   = "continued"   // 已用新版自動接續，這一輪還在跑
	restartNotCont     = "notContinued"
)

// HeaderRestart 照 web-protocol 的 HeaderRestart
type HeaderRestart struct {
	State       string  `json:"state"`
	From        *string `json:"from"`
	To          *string `json:"to"`
	Detail      string  `json:"detail"`
	CanApplyNow bool    `json:"canApplyNow"`
	CanContinue bool    `json:"canContinue"`
	Since       *int64  `json:"since"`
}

// hotMark：這個對話的程序是換版之前啟動的（from）、要換到 to
type hotMark struct {
	from, to string
	since    int64
	state    string // continued、notContinued 以外的狀態在顯示時才依卡片即時決定
	// 還在跑舊版、等這一輪結束就關掉程序（state 為空）；continued／notContinued 是立即套用之後的結果
}

var (
	hotMu    sync.Mutex
	hotMarks = map[*Conv]*hotMark{}
)

func hotGet(c *Conv) *hotMark {
	hotMu.Lock()
	defer hotMu.Unlock()
	return hotMarks[c]
}

func hotSet(c *Conv, m *hotMark) {
	hotMu.Lock()
	defer hotMu.Unlock()
	hotMarks[c] = m
}

func hotClear(c *Conv) {
	hotMu.Lock()
	defer hotMu.Unlock()
	delete(hotMarks, c)
}

// markConvsOnOldVersion：版本換了：這種 CLI 還在跑的對話記下「程序是舊版」，這一輪結束才換（閒置的 redetectCLI 已經關掉）。
// 呼叫時持有 h.mu
func (h *Hub) markConvsOnOldVersion(p, from, to string) {
	for _, c := range h.convs {
		if c.Meta.Provider != p || !c.running || !h.alive(c) {
			continue
		}
		if m := hotGet(c); m != nil {
			// 連續換兩次版：原本的 from 保留，to 更新
			m.to = to
			c.dirtyHeader = true
			continue
		}
		hotSet(c, &hotMark{from: from, to: to, since: nowMs()})
		c.dirtyHeader = true
	}
	h.pushCLI()
}

func init() {
	// 一輪結束：還在跑舊版的關掉程序（接著送佇列時，下一則訊息就以新版重開）；立即套用後接續的這一輪結束，狀態清掉
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		m := hotGet(c)
		if m == nil || m.state == restartNotCont {
			return
		}
		if m.state == "" {
			h.closeSession(c)
		}
		hotClear(c)
		c.dirtyHeader = true
		h.pushCLI()
	})
	registerCommand("cliApplyNow", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if id := str(msg, "conversationId"); id != "" {
			if c != nil {
				h.applyRestartNow(c)
			}
			return
		}
		p := str(msg, "provider")
		if providerNames[p] == "" {
			return
		}
		for _, x := range h.convs {
			if x.Meta.Provider == p {
				h.applyRestartNow(x)
			}
		}
	})
	registerCommand("cliContinue", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		m := hotGet(c)
		if m == nil || m.state != restartNotCont || c.running {
			return // 不在可繼續的狀態：忽略
		}
		hotClear(c)
		c.notice(h, "cliUpdate", "已按「繼續」，以 "+cliProduct(c.Meta.Provider)+" 接續上一輪的工作")
		h.pushCLI()
		h.startHiddenTurn(c, buildContinuation(contCtx{provider: c.Meta.Provider, from: m.from, to: m.to, userRequested: true}))
	})
	// 沒有排空中的更新：Unix 上不會有 draining 階段，沒有可取消的
	registerCommand("cliCancelUpdate", func(h *Hub, v *View, c *Conv, msg map[string]any) {})
}

// applyRestartNow：立即套用：停下這一輪、關掉程序、隱藏送出接續訊息。沒有排定換版的對話忽略。呼叫時持有 h.mu
func (h *Hub) applyRestartNow(c *Conv) {
	m := hotGet(c)
	if m == nil || m.state != "" {
		return
	}
	ctx := contCtx{provider: c.Meta.Provider, from: m.from, to: m.to}
	now := nowMs()
	for _, it := range c.Items {
		switch {
		case it.Kind == "Tool" && it.Status == "Running":
			ctx.tools = append(ctx.tools, interruptedTool{name: it.ToolName, title: it.Title, elapsedMs: now - it.Time})
		case it.Status == "Waiting" && (it.Kind == "Approval" || it.Kind == "Question" || it.Kind == "PlanApproval"):
			ctx.pending = append(ctx.pending, describePending(it))
		}
	}
	userStopped := c.stopping
	p := h.provider(c)
	if p != nil {
		p.Stop(h, c)
	}
	h.closeSession(c)
	// 被打斷的工具與待回應的卡片作廢：代理接續後會以新的請求重提
	for _, it := range c.Items {
		if it.Status == "Running" || (it.Status == "Waiting" && (it.Kind == "Approval" || it.Kind == "Question" || it.Kind == "PlanApproval")) {
			it.Status = "Cancelled"
			c.touch(it)
		}
	}
	c.pending = map[string]*pendingRequest{}
	c.running, c.stopping = false, false
	c.status = ""
	switch {
	case userStopped || h.account(c.Meta.AccountID) == nil:
		// 使用者剛按了停止、或帳戶不在了：不替他接續，留「繼續」按鈕
		m.state = restartNotCont
		c.notice(h, "cliUpdate", restartHead(c.Meta.Provider, m.from, m.to, false)+"，這一輪沒有自動接續")
		c.changed()
		h.pushCLI()
		return
	}
	hotClear(c)
	hotSet(c, &hotMark{from: m.from, to: m.to, since: m.since, state: restartContinued})
	c.notice(h, "cliUpdate", continuedNotice(ctx))
	h.pushCLI()
	h.startHiddenTurn(c, buildContinuation(ctx))
}

// renderRestart：標頭的 restart（header() 呼叫；持有 h.mu）。沒有換版要處理回 nil
func (h *Hub) renderRestart(c *Conv) any {
	m := hotGet(c)
	if m == nil {
		return nil
	}
	r := &HeaderRestart{From: strOrNil(m.from), To: strOrNil(m.to)}
	if sameVersion(m.from, m.to) {
		r.From, r.To = nil, nil
	}
	switch m.state {
	case restartContinued:
		r.State, r.Detail = restartContinued, restartHead(c.Meta.Provider, m.from, m.to, true)
	case restartNotCont:
		r.State, r.Detail, r.CanContinue = restartNotCont, restartHead(c.Meta.Provider, m.from, m.to, false)+"，這一輪沒有自動接續", true
	default:
		s := m.since
		r.Since, r.CanApplyNow = &s, true
		if c.waiting() {
			r.State, r.Detail = restartWaitingUser, updatedTo(m.to)+"，等你回應後切換"
		} else {
			r.State, r.Detail = restartWaitingTurn, updatedTo(m.to)+"，這一輪結束後切換"
		}
	}
	return r
}

// fillCliHot：CLI 卡的換版彙總（cliViews 呼叫；持有 h.mu）
func (h *Hub) fillCliHot(p string, v *CliView) {
	n := 0
	for _, c := range h.convs {
		if c.Meta.Provider != p {
			continue
		}
		if m := hotGet(c); m != nil && m.state == "" && h.alive(c) {
			n++
		}
	}
	v.RunningOnOldVersion, v.RestartPending = n, n
}

// ---- 文字（CliRestartRules）----

func cliProduct(p string) string {
	if n := providerNames[p]; n != "" {
		return n
	}
	return p
}

func strOrNil(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

func sameVersion(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && b != "" && a == b
}

func updatedTo(v string) string {
	if v = strings.TrimSpace(v); v == "" {
		return "CLI 已更新"
	}
	return "CLI 已更新到 " + v
}

func withProduct(verb, p, v string) string {
	if v = strings.TrimSpace(v); v == "" {
		return verb + "新版 " + cliProduct(p)
	}
	return verb + " " + cliProduct(p) + " " + v
}

// restartHead：自動接續的開頭「已用 Claude Code 2.1.297 自動接續」；沒有自動接續的開頭「已換成 Claude Code 2.1.297」
func restartHead(p, from, to string, continued bool) string {
	if sameVersion(from, to) {
		s := cliProduct(p) + " 沒有換版（仍是 " + strings.TrimSpace(to) + "）"
		if continued {
			s += "，已自動接續"
		}
		return s
	}
	if continued {
		return withProduct("已用", p, to) + " 自動接續"
	}
	return withProduct("已換成", p, to)
}

// formatElapsed：42 秒、3 分 5 秒、1 小時 2 分
func formatElapsed(ms int64) string {
	sec := ms / 1000
	if sec < 0 {
		sec = 0
	}
	switch {
	case sec < 60:
		return fmt.Sprintf("%d 秒", sec)
	case sec < 3600:
		if sec%60 == 0 {
			return fmt.Sprintf("%d 分", sec/60)
		}
		return fmt.Sprintf("%d 分 %d 秒", sec/60, sec%60)
	}
	if min := sec / 60 % 60; min != 0 {
		return fmt.Sprintf("%d 小時 %d 分", sec/3600, min)
	}
	return fmt.Sprintf("%d 小時", sec/3600)
}

func continuedNotice(c contCtx) string {
	head := restartHead(c.provider, c.from, c.to, true)
	if len(c.tools) == 0 {
		return head + "（重啟時沒有工具在執行）"
	}
	var parts []string
	for _, t := range c.tools {
		parts = append(parts, describeOperation(t.name, t.title)+"，已執行 "+formatElapsed(t.elapsedMs))
	}
	return head + "（中斷時正在執行：" + strings.Join(parts, "、") + "）"
}

func describeOperation(name, title string) string {
	if l := firstLine(title); l != "" {
		return l
	}
	if strings.TrimSpace(name) == "" {
		return "工具"
	}
	return strings.TrimSpace(name)
}

func describePending(it *Item) string {
	switch it.Kind {
	case "Question":
		if l := firstLine(it.Title); l != "" {
			return "問題：" + l
		}
		return "問題"
	case "PlanApproval":
		return "計畫確認"
	}
	return "執行指令：" + describeOperation(it.ToolName, it.Title)
}

// ---- 接續訊息（ContinuationRules.Build 的精簡版：沒有 app 更新、背景工作的情況）----

type interruptedTool struct {
	name, title string
	elapsedMs   int64
}

type contCtx struct {
	provider, from, to string
	tools              []interruptedTool
	pending            []string
	userRequested      bool
}

const maxOperationRunes = 160

func shortenOp(s string) string {
	l := firstLine(s)
	if r := []rune(l); len(r) > maxOperationRunes {
		return string(r[:maxOperationRunes]) + "…"
	}
	return l
}

func toolLabel(t interruptedTool) string {
	name := strings.TrimSpace(t.name)
	if name == "" {
		name = "工具"
	}
	if l := firstLine(t.title); l != "" {
		return shortenOp(name + "：" + l)
	}
	return shortenOp(name)
}

// buildContinuation：CLI 熱更新後給代理的接續訊息（不顯示成使用者訊息）：誰為什麼重開（不是使用者拒絕）、重開時在做什麼與結果未知、
// 已完成的步驟不要重做、使用者還沒送新訊息
func buildContinuation(c contCtx) string {
	product := cliProduct(c.provider)
	from, to := strings.TrimSpace(c.from), strings.TrimSpace(c.to)
	var first string
	switch {
	case to != "" && from != "" && from != to:
		first = "Clode Myriagent 已把 " + product + " 由 " + from + " 更新為 " + to + " 並重新啟動"
	case to != "" && from == "":
		first = "Clode Myriagent 已把 " + product + " 更新為 " + to + " 並重新啟動"
	default:
		first = "Clode Myriagent 為了更新 " + product + " 而重新啟動了它"
	}
	lines := []string{"（系統通知：" + first + "，這不是使用者拒絕或中斷。"}
	if len(c.tools) > 0 {
		var running string
		if len(c.tools) == 1 {
			running = "〈" + toolLabel(c.tools[0]) + "〉，已執行 " + formatElapsed(c.tools[0].elapsedMs)
		} else {
			var ps []string
			for _, t := range c.tools {
				ps = append(ps, "〈"+toolLabel(t)+"〉（已執行 "+formatElapsed(t.elapsedMs)+"）")
			}
			running = strings.Join(ps, "、")
		}
		lines = append(lines, "重啟時你正在執行"+running+"，結果未知；請先確認它是否已生效（例如檢查相關檔案、git 狀態或程序），可安全重跑才重跑。已完成的步驟不要重做。")
	}
	var pend []string
	for _, p := range c.pending {
		if strings.TrimSpace(p) != "" {
			pend = append(pend, "〈"+shortenOp(p)+"〉")
		}
	}
	if len(pend) > 0 {
		lines = append(lines, "重啟時你正在等使用者回應"+strings.Join(pend, "、")+"，使用者還沒有回覆，等核准的操作也都還沒有執行；如果仍然需要，請重新提出（會再詢問使用者）。")
	}
	if len(c.tools) == 0 && len(pend) == 0 {
		lines = append(lines, "重啟時你正在產生回覆，沒有任何工具在執行；請從中斷處繼續，不要重做已完成的工具步驟。")
	}
	if c.userRequested {
		lines = append(lines, "使用者看過狀況後按了「繼續」，沒有另外傳送新訊息；請從中斷處繼續原本的工作並回報。）")
	} else {
		lines = append(lines, "使用者在重啟後尚未傳送新訊息；請繼續原本的工作並回報。）")
	}
	return strings.Join(lines, "\n")
}
