package agent

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Codex 對話的控制（C# 的 AgentHub.CodexControls.cs、CodexAgentSession.Controls.cs；web-protocol 的 codexControl 與 Header.codex）：
// 規劃模式、持續目標（thread goal）、指定技能、速度模式，以及 /compact、/review 的專用 RPC。
// 規劃模式、速度、技能存在對話的 meta（下一輪的 turn/start 才帶）；持續目標是 Codex 那一端 thread 的狀態，宿主只在記憶體留最近的樣子。
// 還沒移植：持續目標進行中 Codex 自己接著開下一輪時的「自動接續」顯示（C# 的 AutoTurn；Go 版照一般的 turn/started 處理）。

// codexCtlState 是一個 Codex 對話的控制狀態（只在記憶體）
type codexCtlState struct {
	busy    bool
	goal    map[string]any // 最近一次知道的持續目標；nil＝沒有
	hasGoal bool           // 查過或收到過（沒有目標也算）
}

var (
	codexCtlMu  sync.Mutex
	codexCtlAll = map[*Hub]map[string]*codexCtlState{}
)

// codexCtlOf 取出（必要時建立）這個對話的控制狀態；呼叫時持有 h.mu
func codexCtlOf(h *Hub, convID string) *codexCtlState {
	codexCtlMu.Lock()
	defer codexCtlMu.Unlock()
	m := codexCtlAll[h]
	if m == nil {
		m = map[string]*codexCtlState{}
		codexCtlAll[h] = m
	}
	s := m[convID]
	if s == nil {
		s = &codexCtlState{}
		m[convID] = s
	}
	return s
}

func init() {
	registerCommand("codexControl", cmdCodexControl)
	registerShutdownHook(func(h *Hub) {
		codexCtlMu.Lock()
		delete(codexCtlAll, h)
		codexCtlMu.Unlock()
	})
}

// codexHeader：標頭的 sessionStarted 與 codex（只有 Codex 對話）
func (h *Hub) codexHeader(c *Conv, hd *Header) {
	if c.Meta.Provider != "Codex" {
		return
	}
	st := codexCtlOf(h, c.Meta.ID)
	started := c.Meta.SessionStarted
	hd.SessionStarted = &started
	hasPlan := false
	for _, it := range c.Items {
		if it.Kind == "Tool" && it.ToolKind == "plan" && it.Status == "Done" && strings.TrimSpace(it.Text) != "" {
			hasPlan = true
			break
		}
	}
	skills := []map[string]any{}
	for _, s := range c.Meta.CodexSkills {
		skills = append(skills, map[string]any{"name": s.Name, "path": s.Path})
	}
	var goal, tier, mode any
	if st.goal != nil {
		goal = st.goal
	}
	if c.Meta.CodexServiceTier != "" {
		tier = c.Meta.CodexServiceTier
	}
	if c.Meta.CodexMode != "" {
		mode = c.Meta.CodexMode
	}
	hd.Codex = map[string]any{"goal": goal, "busy": st.busy, "serviceTier": tier, "mode": mode, "hasPlan": hasPlan, "selectedSkills": skills, "summary": c.Meta.CodexSummary, "runtimeVersion": codexRuntimeVersion(c)}
}

// codexGoalEvent：thread/goal/updated、thread/goal/cleared（呼叫時持有 h.mu）
func (h *Hub) codexGoalEvent(c *Conv, method string, params map[string]any) {
	st := codexCtlOf(h, c.Meta.ID)
	st.hasGoal = true
	if method == "thread/goal/cleared" {
		st.goal = nil
	} else {
		st.goal, _ = params["goal"].(map[string]any)
	}
	c.dirtyHeader = true
}

func cmdCodexControl(h *Hub, v *View, c *Conv, msg map[string]any) {
	reply := map[string]any{"type": "codexControl", "requestId": msg["requestId"]}
	if c != nil {
		reply["conversationId"] = c.Meta.ID
	} else {
		reply["conversationId"] = nil
	}
	if c == nil || c.Meta.Provider != "Codex" {
		reply["error"] = "請在這台電腦的 Codex 對話操作"
		h.sendTo(v, reply)
		return
	}
	if h.codexLocalControl(v, c, msg, reply) {
		return
	}
	if h.closing || contextHandoffActive(c) || contextSwitchWaiting(c) {
		reply["error"] = "正在交接或等待換帳戶，請稍後再使用 Codex 工具"
		h.sendTo(v, reply)
		return
	}
	st := codexCtlOf(h, c.Meta.ID)
	if st.busy {
		reply["error"] = "上一個 Codex 操作還在處理，請稍候"
		h.sendTo(v, reply)
		return
	}
	st.busy = true
	c.dirtyHeader = true
	action := str(msg, "action")
	snap := h.codexControlSnapshot(c)
	go func() {
		result, err := h.codexControlRun(c, action, msg, snap)
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		st.busy = false
		c.dirtyHeader = true
		if err == nil {
			err = h.codexControlApply(c, action, result, snap)
		}
		if err != nil {
			reply["error"] = err.Error()
		} else {
			reply["result"] = result
		}
		h.sendTo(v, reply)
	}()
}

// codexControlSnap：控制當下的對話設定（goroutine 不持有鎖，先抄一份）
type codexControlSnap struct {
	accountID, wd, convDir, model, effort, permission, tier, mode, thread, summary string
	sessionStarted, running, draft                                                 bool
}

func (h *Hub) codexControlSnapshot(c *Conv) codexControlSnap {
	s := codexControlSnap{
		accountID: c.Meta.AccountID, wd: c.workDir(h), convDir: h.convDir(c.Meta.ID), model: codexOptionValue(c.Meta.Model),
		effort: codexOptionValue(c.Meta.Effort), permission: c.Meta.Permission, tier: c.Meta.CodexServiceTier, mode: c.Meta.CodexMode,
		sessionStarted: c.Meta.SessionStarted, running: c.running,
		draft: c.Meta.IsDraft, summary: c.Meta.CodexSummary,
	}
	if c.Meta.SessionStarted {
		s.thread = c.Meta.SessionID
	}
	return s
}

// codexControlApply：控制成功後把結果記回對話（確認對話還在、帳戶與資料夾沒變）
func (h *Hub) codexControlApply(c *Conv, action string, result map[string]any, snap codexControlSnap) error {
	if h.convs[c.Meta.ID] != c || c.Meta.AccountID != snap.accountID || c.workDir(h) != snap.wd {
		return errors.New("對話的帳戶或工作資料夾已變更，請重新開啟 Codex 工具")
	}
	st := codexCtlOf(h, c.Meta.ID)
	switch action {
	case "skillSelect":
		c.Meta.CodexSkills = nil
		for _, s := range anyList(result["selectedSkills"]) {
			sm, _ := s.(map[string]any)
			c.Meta.CodexSkills = append(c.Meta.CodexSkills, CodexSkill{Name: str(sm, "name"), Path: str(sm, "path")})
		}
	case "speed":
		c.Meta.CodexServiceTier = str(result, "serviceTier")
	case "mode":
		c.Meta.CodexMode = str(result, "mode")
	}
	switch action {
	case "goalSet", "goalPause", "goalResume":
		st.goal, _ = result["goal"].(map[string]any)
		st.hasGoal = true
	case "inspect":
		if _, ok := result["goal"]; ok {
			st.goal, _ = result["goal"].(map[string]any)
			st.hasGoal = true
		}
	case "goalClear":
		st.goal, st.hasGoal = nil, true
	}
	if !c.Meta.IsDraft && (action == "skillSelect" || action == "speed" || action == "mode") {
		c.needSave = true
	}
	return nil
}

// codexControlProc：這個對話的 Codex 程序（沒有就啟動，不送訊息）；呼叫時持有 h.mu
func (h *Hub) codexControlProc(c *Conv) (*codexProc, error) {
	if h.closing || c == nil || h.convs[c.Meta.ID] != c || c.Meta.Provider != "Codex" || contextHandoffActive(c) || contextSwitchWaiting(c) {
		return nil, errors.New("對話已變更或正在交接，尚未啟動 Codex 工具")
	}
	a := h.account(c.Meta.AccountID)
	if a == nil {
		return nil, errors.New("這個對話的帳戶已經移除，請先換一個帳戶")
	}
	cli := h.clis["Codex"]
	if cli == nil || cli.path == "" {
		return nil, errors.New("這台電腦沒有安裝 Codex CLI（codex）")
	}
	wd := c.workDir(h)
	if !c.Meta.CustomFolder {
		if err := os.MkdirAll(wd, 0o755); err != nil {
			return nil, err
		}
	} else if fi, err := os.Stat(wd); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("工作資料夾不存在：%s", wd)
	}
	sig := a.ID + "|" + a.ConfigDir + "|" + cli.path
	p := codexOf(c)
	if p != nil && (!p.cl.Alive() || p.signature != sig) {
		if c.running {
			return nil, errors.New("設定正在更換，請等這一輪結束後再操作")
		}
		codexProvider{}.Close(c)
		p = nil
	}
	if p == nil {
		var err error
		if p, err = h.startCodex(c, a, cli.path, wd, sig); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// codexCall：送一個 RPC；這個 CLI 版本沒有的方法回比較好懂的說明
func codexCall(p *codexProc, method string, params map[string]any) (map[string]any, error) {
	res, err := p.cl.CallTimeout(method, params, codexRequestTimeout)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "method not found") {
			return nil, errors.New("這個 Codex CLI 版本尚不支援此功能，請先更新 CLI")
		}
		return nil, err
	}
	if res == nil {
		res = map[string]any{}
	}
	return res, nil
}

// codexModelsAll：model/list 所有頁
func codexModelsAll(p *codexProc) (map[string]any, error) {
	var all []any
	cursor := ""
	seen := map[string]bool{}
	for {
		params := map[string]any{"cursor": nil}
		if cursor != "" {
			params["cursor"] = cursor
		}
		page, err := codexCall(p, "model/list", params)
		if err != nil {
			return nil, err
		}
		all = append(all, anyList(page["data"])...)
		cursor = str(page, "nextCursor")
		if cursor == "" || seen[cursor] {
			return map[string]any{"data": all}, nil
		}
		seen[cursor] = true
	}
}

func codexSkillsFor(p *codexProc, wd string) (map[string]any, error) {
	return codexCall(p, "skills/list", map[string]any{"cwds": []any{wd}, "forceReload": true})
}

// codexValidateMode：Codex CLI 有回報這個模式才算
func codexValidateMode(p *codexProc, mode string) error {
	if mode != "plan" && mode != "default" {
		return errors.New("不支援的規劃模式")
	}
	modes, err := codexCall(p, "collaborationMode/list", map[string]any{})
	if err != nil {
		return err
	}
	for _, m := range anyList(modes["data"]) {
		if mm, _ := m.(map[string]any); str(mm, "mode") == mode {
			return nil
		}
	}
	return errors.New("這個 Codex CLI 沒有回報所選模式，請更新 CLI 或改回一般執行")
}

func codexValidateTier(p *codexProc, model, tier string) error {
	if tier == "" || tier == "default" {
		return nil
	}
	models, err := codexModelsAll(p)
	if err != nil {
		return err
	}
	if !codexAllowsTier(codexSpeedTiers(models, model), tier) {
		return errors.New("目前模型不支援已選的速度模式，請在 Codex 工具改回標準或重新選擇")
	}
	return nil
}

// codexApplyMode：把規劃模式放進 target（turn/start 或 thread/settings/update 的參數）；需要模型：對話設定的、主對話目前用的、CLI 的預設
func codexApplyMode(p *codexProc, target map[string]any, mode, model, effort string, mainModel string) error {
	if mode == "" {
		return nil
	}
	if err := codexValidateMode(p, mode); err != nil {
		return err
	}
	m := model
	if m == "" {
		m = mainModel
	}
	if strings.TrimSpace(m) == "" {
		models, err := codexModelsAll(p)
		if err != nil {
			return err
		}
		for _, x := range anyList(models["data"]) {
			if mm, _ := x.(map[string]any); mm["isDefault"] == true {
				m = str(mm, "model")
			}
		}
	}
	if strings.TrimSpace(m) == "" {
		return errors.New("無法確認規劃模式使用的模型，請先選擇模型")
	}
	cm, err := codexCollaborationMode(mode, m, effort)
	if err != nil {
		return err
	}
	target["collaborationMode"] = cm
	return nil
}

// codexApplyControlSettings：thread/settings/update：權限、資料夾、模型、強度、速度、規劃模式全部套用到 thread
func codexApplyControlSettings(p *codexProc, thread string, s codexControlSnap, mainModel string) error {
	if err := codexValidateTier(p, s.model, s.tier); err != nil {
		return err
	}
	pol := codexPolicyFor(s.permission)
	params := map[string]any{
		"threadId": thread, "cwd": s.wd, "approvalPolicy": pol.approval,
		"sandboxPolicy": codexSandboxPolicy(pol.sandbox, []string{s.convDir}),
	}
	if s.model != "" {
		params["model"] = s.model
	}
	if s.effort != "" {
		params["effort"] = s.effort
	}
	if s.summary != "" {
		params["summary"] = s.summary
	}
	if s.tier != "" {
		params["serviceTier"] = s.tier
	}
	if err := codexApplyMode(p, params, s.mode, s.model, s.effort, mainModel); err != nil {
		return err
	}
	_, err := codexCall(p, "thread/settings/update", params)
	return err
}

// codexControlRun：做一個控制動作（不持有鎖）
func (h *Hub) codexControlRun(c *Conv, action string, msg map[string]any, s codexControlSnap) (map[string]any, error) {
	if !codexKnownAction(action) {
		return nil, errors.New("不支援的 Codex 操作")
	}
	if strings.HasPrefix(action, "goal") && (s.draft || !s.sessionStarted) {
		return nil, errors.New("請先送出第一則訊息，再設定持續目標")
	}
	if (action == "goalSet" || action == "goalResume") && s.running {
		return nil, errors.New("請先停止這一輪，再設定或繼續持續目標")
	}
	if action == "mode" && s.running {
		return nil, errors.New("請等這一輪結束後再切換規劃模式")
	}
	h.mu.Lock()
	if h.convs[c.Meta.ID] != c || c.Meta.Provider != "Codex" || c.Meta.AccountID != s.accountID || c.workDir(h) != s.wd || c.Meta.SessionID != s.thread {
		h.mu.Unlock()
		return nil, errors.New("對話已變更，尚未啟動先前排程的 Codex 工具")
	}
	p, err := h.codexControlProc(c)
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-p.readyCh:
	case <-time.After(codexRequestTimeout):
		return nil, errors.New("Codex 啟動逾時")
	}
	if p.initErr != nil {
		return nil, p.initErr
	}
	h.mu.Lock()
	thread, mainModel := p.threadID, p.mainModel
	h.mu.Unlock()
	if thread == "" {
		thread = s.thread
	}

	switch action {
	case "inspect":
		result := map[string]any{}
		// 個別查詢失敗仍顯示其他功能；讀取持久目標不用 resume，避免只是開面板就讓目標開始執行
		if models, err := codexModelsAll(p); err == nil {
			result["tiers"] = codexSpeedTiers(models, s.model)
		} else {
			result["tiersError"] = err.Error()
		}
		if listed, err := codexSkillsFor(p, s.wd); err == nil {
			result["skills"] = codexSkillList(listed)
			errs := []any{}
			for _, e := range anyList(listed["data"]) {
				em, _ := e.(map[string]any)
				for _, x := range anyList(em["errors"]) {
					xm, _ := x.(map[string]any)
					errs = append(errs, str(xm, "message"))
				}
			}
			result["skillErrors"] = errs
		} else {
			result["skillsError"] = err.Error()
		}
		if modes, err := codexCall(p, "collaborationMode/list", map[string]any{}); err == nil {
			result["modes"] = modes["data"]
		} else {
			result["modesError"] = err.Error()
		}
		if thread != "" {
			if g, err := codexCall(p, "thread/goal/get", map[string]any{"threadId": thread}); err == nil {
				result["goal"] = g["goal"]
			} else {
				result["goalError"] = err.Error()
			}
		}
		return result, nil
	case "skillSelect":
		paths := map[string]bool{}
		for _, x := range anyList(msg["paths"]) {
			if sp, ok := x.(string); ok {
				paths[sp] = true
			}
		}
		if len(paths) > 12 {
			return nil, errors.New("一次最多指定 12 個技能")
		}
		listed, err := codexSkillsFor(p, s.wd)
		if err != nil {
			return nil, err
		}
		selected := []any{}
		for _, sk := range codexSkillList(listed) {
			if paths[sk["path"].(string)] {
				if sk["enabled"] != true {
					return nil, errors.New("選取的技能已停用或不在目前工作資料夾的清單中，請重新整理")
				}
				selected = append(selected, sk)
			}
		}
		if len(selected) != len(paths) {
			return nil, errors.New("選取的技能已停用或不在目前工作資料夾的清單中，請重新整理")
		}
		return map[string]any{"selectedSkills": selected}, nil
	case "mode":
		mode := orDefault(str(msg, "mode"), "default")
		if err := codexValidateMode(p, mode); err != nil {
			return nil, err
		}
		if mode == "plan" && thread != "" {
			g, err := codexCall(p, "thread/goal/get", map[string]any{"threadId": thread})
			if err != nil {
				return nil, err
			}
			if codexGoalActive(g["goal"]) {
				return nil, errors.New("請先暫停持續目標，再切換成先規劃")
			}
		}
		return map[string]any{"mode": mode}, nil
	case "speed":
		tier := orDefault(str(msg, "serviceTier"), "default")
		models, err := codexModelsAll(p)
		if err != nil {
			return nil, err
		}
		tiers := codexSpeedTiers(models, s.model)
		if !codexAllowsTier(tiers, tier) {
			return nil, errors.New("目前模型沒有回報這個速度模式，請重新整理")
		}
		if thread != "" {
			if _, err := codexCall(p, "thread/settings/update", map[string]any{"threadId": thread, "serviceTier": tier}); err != nil {
				return nil, err
			}
		}
		return map[string]any{"serviceTier": tier, "tiers": tiers}, nil
	}

	// 持續目標
	if thread == "" {
		return nil, errors.New("請先送出第一則訊息，再設定這個對話的持續目標")
	}
	if s.mode == "plan" && (action == "goalSet" || action == "goalResume") {
		return nil, errors.New("請先切回一般執行，再開始持續目標")
	}
	if action == "goalClear" {
		res, err := codexCall(p, "thread/goal/clear", map[string]any{"threadId": thread})
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		st := codexCtlOf(h, c.Meta.ID)
		st.goal, st.hasGoal = nil, true
		h.mu.Unlock()
		return res, nil
	}
	goalParams, err := codexGoalParams(thread, action, msg)
	if err != nil {
		return nil, err
	}
	if action != "goalPause" {
		if err := codexValidateTier(p, s.model, s.tier); err != nil {
			return nil, err
		}
		// 先暫停原有目標再載入，讓權限、資料夾與模型全部套用後才開始自動執行
		prev, err := codexCall(p, "thread/goal/get", map[string]any{"threadId": thread})
		if err != nil {
			return nil, err
		}
		if prev["goal"] != nil {
			pause, _ := codexGoalParams(thread, "goalPause", map[string]any{})
			if _, err := codexCall(p, "thread/goal/set", pause); err != nil {
				return nil, err
			}
		}
		if p.threadID == "" {
			// 程序重開過：先 thread/resume 才能套用設定
			pol := codexPolicyFor(s.permission)
			res, err := p.cl.CallTimeout("thread/resume", codexThreadResumeParams(thread, s.wd, s.model, pol), codexRequestTimeout)
			if err != nil {
				return nil, errors.New("原對話無法續接，請先送出訊息確認前文後再設定目標")
			}
			h.codexRememberThread(c.Meta.ID, p, 0, thread, res)
		}
		if err := codexApplyControlSettings(p, thread, s, mainModel); err != nil {
			return nil, err
		}
	}
	changed, err := codexCall(p, "thread/goal/set", goalParams)
	if err != nil {
		return nil, err
	}
	if action == "goalPause" {
		// 暫停目標：目前這一輪也停下
		h.mu.Lock()
		if h.convs[c.Meta.ID] == c && c.running {
			if pp := codexOf(c); pp != nil {
				h.codexInterrupt(c, pp)
			}
		}
		h.mu.Unlock()
	}
	return changed, nil
}

// ---- 送出時套用（codexRunTurn 呼叫）----

// codexTurnSettings：這一輪送出當下的 Codex 控制設定（存在對話 meta 的）
type codexTurnSettings struct {
	tier, mode, summary string
	skills              []CodexSkill
}

func codexTurnSettingsOf(c *Conv) codexTurnSettings {
	return codexTurnSettings{tier: c.Meta.CodexServiceTier, mode: c.Meta.CodexMode, summary: c.Meta.CodexSummary, skills: append([]CodexSkill(nil), c.Meta.CodexSkills...)}
}

// codexPrepareTurn：turn/start 的參數加上速度、規劃模式、指定的技能；/compact、/review 改成專用 RPC（先把設定套用到 thread）。
// 回傳要呼叫的方法與參數（不持有鎖）
func (h *Hub) codexPrepareTurn(p *codexProc, snap codexSnapshot, thread, text string, params map[string]any) (string, map[string]any, error) {
	ts := snap.ctl
	special, sp, isSpecial, err := codexSpecialTurn(text, thread)
	if err != nil {
		return "", nil, err
	}
	cs := codexControlSnap{wd: snap.cwd, convDir: snap.convDir, model: snap.model, effort: snap.effort, permission: snap.permission, tier: ts.tier, mode: ts.mode, summary: ts.summary}
	if isSpecial {
		if snap.started && snap.sessionID != "" {
			g, err := codexCall(p, "thread/goal/get", map[string]any{"threadId": snap.sessionID})
			if err != nil {
				return "", nil, err
			}
			if codexGoalActive(g["goal"]) {
				return "", nil, errors.New("請先暫停持續目標，再執行審查或手動壓縮")
			}
		}
		h.mu.Lock()
		mainModel := p.mainModel
		h.mu.Unlock()
		if err := codexApplyControlSettings(p, thread, cs, mainModel); err != nil {
			return "", nil, err
		}
		return special, sp, nil
	}
	if err := codexValidateTier(p, snap.model, ts.tier); err != nil {
		return "", nil, err
	}
	h.mu.Lock()
	mainModel := p.mainModel
	h.mu.Unlock()
	if err := codexApplyMode(p, params, ts.mode, snap.model, snap.effort, mainModel); err != nil {
		return "", nil, err
	}
	if ts.summary != "" {
		params["summary"] = ts.summary
	}
	if ts.tier != "" {
		params["serviceTier"] = ts.tier
	}
	if len(ts.skills) > 0 {
		listed, err := codexSkillsFor(p, snap.cwd)
		if err != nil {
			return "", nil, err
		}
		avail := codexSkillList(listed)
		input, _ := params["input"].([]any)
		for _, sk := range ts.skills {
			ok := false
			for _, a := range avail {
				ok = ok || (a["path"] == sk.Path && a["name"] == sk.Name && a["enabled"] == true)
			}
			if !ok {
				return "", nil, fmt.Errorf("指定的技能「%s」已停用或不在目前的技能清單，請重新選擇", sk.Name)
			}
			input = append(input, map[string]any{"type": "skill", "name": sk.Name, "path": sk.Path})
		}
		params["input"] = input
	}
	return "turn/start", params, nil
}
