package agent

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// ---- /goal ----

func TestGoalShownFromTranscriptAndCleared(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	h.mu.Lock()
	path := h.transcriptFor(h.convs[id])
	h.mu.Unlock()
	appendLine := func(met bool, cond string) {
		b, _ := json.Marshal(map[string]any{"type": "attachment", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"attachment": map[string]any{"type": "goal_status", "met": met, "condition": cond}})
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		f.Write(append(b, '\n'))
		f.Close()
	}
	appendLine(false, "所有測試都要通過")
	sendAndWait(t, h, tv, id, "第二則")
	tv.wait("標頭帶目標", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		g, _ := hd["goal"].(map[string]any)
		return m["type"] == "header" && g["condition"] == "所有測試都要通過"
	})

	// 清除目標＝送出 /goal clear
	tv.send(map[string]any{"cmd": "goalClear", "conversationId": id})
	tv.wait("送出 /goal clear", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User" && strings.Contains(x["html"].(string), "/goal clear")
	})
	opsWait(t, "一輪結束", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.convs[id].running })
	appendLine(true, "所有測試都要通過") // 達成或清除之後 CLI 記一筆 met
	sendAndWait(t, h, tv, id, "第三則")
	opsWait(t, "目標清掉", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].goal == "" })
}

func TestGoalClearIgnoredWithoutGoalAndWhileRunning(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	tv.send(map[string]any{"cmd": "goalClear", "conversationId": id}) // 沒有目標：什麼都不做
	h.mu.Lock()
	n := len(h.convs[id].Items)
	h.convs[id].goal = "目標"
	h.convs[id].running = true
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "goalClear", "conversationId": id})
	tv.wait("執行中要先停止", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "先按停止，再清除目標")
	})
	h.mu.Lock()
	h.convs[id].running = false
	same := len(h.convs[id].Items) == n
	h.mu.Unlock()
	if !same {
		t.Fatal("不該送出任何訊息")
	}
}

func TestLastGoalRules(t *testing.T) {
	now := time.Now()
	line := func(met, failed bool, cond string, at time.Time) string {
		b, _ := json.Marshal(map[string]any{"timestamp": at.UTC().Format(time.RFC3339Nano), "attachment": map[string]any{"type": "goal_status", "met": met, "failed": failed, "condition": cond}})
		return string(b)
	}
	since := now.Add(-time.Minute)
	if g := lastGoal(nil, since); g != nil {
		t.Fatal("沒有任何一筆是 nil（沿用之前的判斷）")
	}
	if g := lastGoal([]string{line(false, false, "A", now)}, since); g == nil || *g != "A" {
		t.Fatalf("進行中：%v", g)
	}
	if g := lastGoal([]string{line(false, false, "A", now), line(true, false, "A", now)}, since); g == nil || *g != "" {
		t.Fatalf("達成：%v", g)
	}
	if g := lastGoal([]string{line(false, true, "A", now)}, since); g == nil || *g != "" {
		t.Fatalf("失敗：%v", g)
	}
	if g := lastGoal([]string{line(false, false, "舊的", now.Add(-time.Hour))}, since); g != nil {
		t.Fatalf("程序啟動之前寫的不算：%v", g)
	}
	if g := lastGoal([]string{"壞掉的 \"goal_status\" 行", line(false, false, "  ", now)}, since); g == nil || *g != "" {
		t.Fatalf("空的條件算沒有目標：%v", g)
	}
}

// ---- 主代理與輸出風格 ----

func TestSetAgentAndOutputStyle(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	// initialize 回報的清單：內建的 claude 與不合格的名稱不列
	tv.wait("標頭有代理與風格清單", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		agents, _ := hd["agents"].([]any)
		styles, _ := hd["outputStyles"].([]any)
		return m["type"] == "header" && len(agents) == 2 && len(styles) == 2
	})
	h.mu.Lock()
	hd := h.header(h.convs[id])
	h.mu.Unlock()
	b, _ := json.Marshal(hd)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	agents := raw["agents"].([]any)
	if raw["agent"] != "default" || agents[0].(map[string]any)["value"] != "default" || agents[1].(map[string]any)["value"] != "reviewer" ||
		agents[1].(map[string]any)["description"] != "審查 程式" {
		t.Fatalf("標頭：%v", raw)
	}

	// 主代理：閒置時換，程序重開，下一則訊息以 --agent 續接同一個 session
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "reviewer"})
	opsWait(t, "程序關掉", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.convs[id].sess == nil && h.convs[id].Meta.Agent == "reviewer"
	})
	sendAndWait(t, h, tv, id, "第二則")
	l := opsLaunches(log)
	last := l[len(l)-1]
	if !opsHasArg(last, "--agent") || !opsHasArg(last, "reviewer") || !opsHasArg(last, "--resume") {
		t.Fatalf("啟動參數：%v", last)
	}
	// 沒有這個代理、名稱不合格：不換
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "ghost"})
	tv.wait("沒有這個代理", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "沒有「ghost」")
	})
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "a b"})
	// 回到預設
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "default"})
	h.mu.Lock()
	agent := h.convs[id].Meta.Agent
	h.mu.Unlock()
	if agent != "" {
		t.Fatalf("回到預設：%q", agent)
	}

	// 輸出風格：活著的程序立即套用 apply_flag_settings
	sendAndWait(t, h, tv, id, "第三則")
	tv.send(map[string]any{"cmd": "setOutputStyle", "conversationId": id, "style": "Explanatory"})
	opsWait(t, "apply_flag_settings", func() bool {
		for _, c := range opsControls(log, "apply_flag_settings") {
			if s, _ := c["settings"].(map[string]any); s["outputStyle"] == "Explanatory" {
				return true
			}
		}
		return false
	})
	tv.send(map[string]any{"cmd": "setOutputStyle", "conversationId": id, "style": "Nope"})
	tv.wait("沒有這個風格", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "沒有「Nope」這個輸出風格")
	})
	// 程序重開時帶在 --settings
	h.mu.Lock()
	h.closeSession(h.convs[id])
	h.mu.Unlock()
	sendAndWait(t, h, tv, id, "第四則")
	l = opsLaunches(log)
	joined := ""
	for _, a := range l[len(l)-1] {
		joined += a.(string) + " "
	}
	if !strings.Contains(joined, `"outputStyle":"Explanatory"`) {
		t.Fatalf("啟動參數沒帶輸出風格：%s", joined)
	}
}

func TestSetAgentWhileRunningTakesEffectAfterTurn(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢一點"})
	opsWait(t, "執行中", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].running })
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "reviewer"})
	tv.wait("下一則起生效", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "從下一則訊息起生效")
	})
	h.mu.Lock()
	alive := h.convs[id].sess != nil
	h.mu.Unlock()
	if !alive {
		t.Fatal("執行中不能把程序關掉")
	}
	tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	opsWait(t, "這一輪結束後程序重開", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return !h.convs[id].running && h.convs[id].sess == nil
	})
}

func TestAgentAndStyleLaunchRules(t *testing.T) {
	known := []namedOption{{"reviewer", ""}}
	if agentForLaunch("reviewer", known) != "reviewer" || agentForLaunch("ghost", known) != "" || agentForLaunch("ghost", nil) != "ghost" ||
		agentForLaunch("claude", known) != "" || agentForLaunch("default", nil) != "" || agentForLaunch("a b", nil) != "" {
		t.Fatal("agentForLaunch")
	}
	if styleForLaunch("X", []string{"X"}) != "X" || styleForLaunch("Y", []string{"X"}) != "" || styleForLaunch("Y", nil) != "Y" || styleForLaunch(strings.Repeat("a", 101), nil) != "" {
		t.Fatal("styleForLaunch")
	}
	if !validAgentName("autopilot:debugger") || validAgentName("a/b") || validAgentName("") {
		t.Fatal("validAgentName")
	}
}

// ---- 安全機制換模型 ----

func TestModelRefusalSwitchAndBack(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請攔我"})
	tv.wait("標頭有 modelSwitch", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		ms, _ := hd["modelSwitch"].(map[string]any)
		return m["type"] == "header" && ms["from"] == "Fable 5.2" && ms["to"] == "Opus 4.8"
	})
	opsWait(t, "一輪結束", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.convs[id].running })
	h.mu.Lock()
	var texts []string
	for _, it := range h.convs[id].Items {
		texts = append(texts, it.Kind+":"+it.Text)
	}
	h.mu.Unlock()
	joined := strings.Join(texts, "|")
	if strings.Contains(joined, "原回覆") || !strings.Contains(joined, "接手回覆") {
		t.Fatalf("被撤回的回覆要拿掉、接手的留著：%s", joined)
	}
	notice := ""
	for _, tx := range texts {
		if strings.HasPrefix(tx, "Notice:") {
			notice = tx
		}
	}
	h.mu.Lock()
	for _, it := range h.convs[id].Items {
		if it.Kind == "Notice" {
			notice = it.HTML
		}
	}
	h.mu.Unlock()
	if !strings.Contains(notice, "安全機制攔下了這次回覆（類別：資安）") || !strings.Contains(notice, "Opus 4.8") {
		t.Fatalf("提示：%s", notice)
	}
	tv.wait("撤回的項目 removeItem", func(m map[string]any) bool { return m["type"] == "removeItem" })

	// 換回：set_model（對話設定是預設＝null）
	tv.send(map[string]any{"cmd": "modelSwitchBack", "conversationId": id})
	opsWait(t, "set_model", func() bool { return len(opsControls(log, "set_model")) == 1 })
	if c := opsControls(log, "set_model")[0]; c["model"] != nil {
		t.Fatalf("對話設定是預設，換回要送 null：%v", c)
	}
	opsWait(t, "標頭的 modelSwitch 拿掉", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].modelSwitch == nil })
}

func TestModelSwitchClearedByReplyOrPick(t *testing.T) {
	h, _ := newTestHub(t)
	c := &Conv{Meta: ConvMeta{ID: "c1", Provider: "Claude"}}
	c.init()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.convs["c1"] = c
	c.modelSwitch = &modelSwitchState{original: "claude-fable-5-2", fallback: "claude-opus-4-8"}
	// 還是接手的模型（含視窗後綴）：照舊
	h.observeModelEvents(c, map[string]any{"type": "assistant", "message": map[string]any{"id": "m", "model": "claude-opus-4-8[1m]"}})
	if c.modelSwitch == nil {
		t.Fatal("同一個模型不該清掉")
	}
	// 實際的回覆又是原本的模型：換回來了
	h.observeModelEvents(c, map[string]any{"type": "assistant", "message": map[string]any{"id": "m2", "model": "claude-fable-5-2"}})
	if c.modelSwitch != nil {
		t.Fatal("換回原本的模型要清掉")
	}
	// 接手的模型又被攔、再換一個：「換回」仍是最早的那個
	h.observeModelEvents(c, map[string]any{"type": "system", "subtype": "model_refusal_fallback", "original_model": "claude-fable-5-2", "fallback_model": "claude-opus-4-8"})
	h.observeModelEvents(c, map[string]any{"type": "system", "subtype": "model_refusal_fallback", "original_model": "claude-opus-4-8", "fallback_model": "claude-sonnet-4-9"})
	if c.modelSwitch == nil || c.modelSwitch.original != "claude-fable-5-2" || c.modelSwitch.fallback != "claude-sonnet-4-9" {
		t.Fatalf("%+v", c.modelSwitch)
	}
	// 只有子代理被攔（scope local）：對話沒換
	c.modelSwitch = nil
	h.observeModelEvents(c, map[string]any{"type": "system", "subtype": "model_refusal_fallback", "original_model": "claude-fable-5-2", "fallback_model": "claude-opus-4-8", "scope": "local"})
	if c.modelSwitch != nil {
		t.Fatal("local 不算整個對話換過去")
	}
	// revert
	c.modelSwitch = &modelSwitchState{original: "a", fallback: "b"}
	h.observeModelEvents(c, map[string]any{"type": "system", "subtype": "model_refusal_fallback", "original_model": "a", "fallback_model": "b", "direction": "revert"})
	if c.modelSwitch != nil {
		t.Fatal("revert 要清掉")
	}
	// 沒有程序就不顯示
	c.modelSwitch = &modelSwitchState{original: "a", fallback: "b"}
	if c.renderModelSwitch() != nil {
		t.Fatal("程序換了就不算數")
	}
}

func TestModelLabel(t *testing.T) {
	for in, want := range map[string]string{"claude-fable-5-2": "Fable 5.2", "claude-opus-4-8-20260101": "Opus 4.8", "claude-sonnet-5[1m]": "Sonnet 5", "": "原本的模型", "gpt-x": "gpt-x"} {
		if got := modelLabel(in); got != want {
			t.Errorf("%q → %q，要 %q", in, got, want)
		}
	}
	if !sameModel("claude-opus-4-8[1m]", "CLAUDE-OPUS-4-8") || sameModel("a", "b") {
		t.Fatal("sameModel")
	}
}

// ---- 等額度重置 ----

func TestQuotaWaitScheduleCancelAndResume(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	h.mu.Lock()
	h.settings.Values["autoResumeAfterQuota"] = true
	h.mu.Unlock()
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	now := time.Now()

	// 規劃：重置時間太久、不明、重來太多次、設定關著都不等
	h.mu.Lock()
	c := h.convs[id]
	soon := now.Add(10 * time.Minute)
	far := now.Add(13 * time.Hour)
	if at := h.planQuotaWait(c, &soon, now); at == nil || !at.Equal(soon.Add(quotaGrace)) {
		t.Fatalf("要等到重置後多等 1 分鐘：%v", at)
	}
	past := now.Add(-time.Hour)
	if at := h.planQuotaWait(c, &past, now); at == nil || !at.Equal(now.Add(quotaGrace)) {
		t.Fatalf("重置時間已過：%v", at)
	}
	if h.planQuotaWait(c, &far, now) != nil || h.planQuotaWait(c, nil, now) != nil {
		t.Fatal("太久與不明不等")
	}
	c.quotaAttempts = quotaMaxAttempts
	if h.planQuotaWait(c, &soon, now) != nil {
		t.Fatal("重來太多次不等")
	}
	c.quotaAttempts = 0
	h.settings.Values["autoResumeAfterQuota"] = false
	if h.planQuotaWait(c, &soon, now) != nil {
		t.Fatal("設定關著不等")
	}
	h.settings.Values["autoResumeAfterQuota"] = true
	h.scheduleQuotaWait(c, soon, now)
	h.mu.Unlock()
	tv.wait("標頭 quotaWait", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		qw, _ := hd["quotaWait"].(map[string]any)
		return m["type"] == "header" && qw["until"] == float64(soon.UnixMilli()) && qw["account"] != nil
	})

	// 取消
	tv.send(map[string]any{"cmd": "quotaWaitCancel", "conversationId": id})
	opsWait(t, "取消", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].Meta.QuotaWait == nil })
	tv.wait("取消的提示", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Notice" && strings.Contains(x["html"].(string), "已取消等額度重置")
	})

	// 時間到：隱藏送出接續訊息（不畫使用者項目），加一則提示
	h.mu.Lock()
	h.scheduleQuotaWait(h.convs[id], now.Add(-time.Second), now)
	userBefore := 0
	for _, it := range h.convs[id].Items {
		if it.Kind == "User" {
			userBefore++
		}
	}
	h.tickQuotaWait(now)
	attempts := h.convs[id].quotaAttempts
	h.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("接著做的次數：%d", attempts)
	}
	tv.wait("接續訊息送到代理", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Assistant" && strings.Contains(x["html"].(string), "額度已重置")
	})
	opsWait(t, "一輪結束", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.convs[id].running })
	h.mu.Lock()
	userAfter := 0
	resumed := false
	for _, it := range h.convs[id].Items {
		if it.Kind == "User" {
			userAfter++
		}
		if it.Kind == "Notice" && strings.Contains(it.HTML, "的額度已重置，自動接著做") {
			resumed = true
		}
	}
	h.mu.Unlock()
	if userAfter != userBefore || !resumed {
		t.Fatalf("接續訊息不該畫成使用者訊息：%d→%d、提示 %v", userBefore, userAfter, resumed)
	}
	// 使用者自己送出：重來的次數歸零
	sendAndWait(t, h, tv, id, "我自己送")
	h.mu.Lock()
	attempts = h.convs[id].quotaAttempts
	h.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("使用者送出要歸零：%d", attempts)
	}
}

func TestQuotaWaitTickDropsStaleAndWaits(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	// 設定關了：不再等
	h.settings.Values["autoResumeAfterQuota"] = false
	h.scheduleQuotaWait(c, now.Add(-time.Second), now)
	h.tickQuotaWait(now)
	if c.Meta.QuotaWait != nil || c.running {
		t.Fatal("設定關了要清掉等待、不送")
	}
	// 還沒到時間：留著
	h.settings.Values["autoResumeAfterQuota"] = true
	h.scheduleQuotaWait(c, now.Add(time.Hour), now)
	h.tickQuotaWait(now)
	if c.Meta.QuotaWait == nil || c.running {
		t.Fatal("還沒到時間要留著")
	}
	// 帳戶換了：不再等
	c.Meta.QuotaWait.AccountID = "別的帳戶"
	h.tickQuotaWait(now)
	if c.Meta.QuotaWait != nil {
		t.Fatal("帳戶不同要清掉")
	}
}

func TestQuotaNoticeAndSteps(t *testing.T) {
	at := time.Date(2026, 12, 9, 14, 5, 0, 0, time.Local)
	today := time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local)
	if got := quotaScheduledNotice("工作用 Max", at, today); !strings.Contains(got, "「工作用 Max」在 14:05 重置後") {
		t.Fatal(got)
	}
	if got := quotaScheduledNotice("", at.Add(24*time.Hour), today); !strings.Contains(got, "這個帳戶在 12/10 14:05") {
		t.Fatal(got)
	}
	items := []*Item{
		{Kind: "User"}, {Kind: "Tool", ToolName: "Bash", Title: "ls\nmore", Status: "Done"},
		{Kind: "Assistant"}, {Kind: "Tool", ToolName: "", Title: "", Status: "Failed"},
	}
	steps := quotaRecentSteps(items)
	if len(steps) != 2 || steps[0] != "Bash：ls" || steps[1] != "工具（未完成）" {
		t.Fatalf("%v", steps)
	}
	if got := quotaContinuation(steps); !strings.Contains(got, "〈Bash：ls〉、〈工具（未完成）〉") || !strings.Contains(got, "這不是使用者中斷") {
		t.Fatal(got)
	}
}

// ---- 臨時對話 ----

func traceExists(tr *cliTrace) bool {
	for _, f := range tr.claudeProjectFolders {
		if _, err := os.Stat(f); err == nil {
			return true
		}
	}
	return false
}

func TestQuickChatLifecycle(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	quickChatTraceDelays = []time.Duration{0}
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	tv.send(map[string]any{"cmd": "quickChat", "accountId": nil, "paneId": "qc"})
	m := tv.wait("臨時對話草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "qc" })
	id := m["conversationId"].(string)
	if hd := m["header"].(map[string]any); hd["title"] != "臨時對話" || hd["isDraft"] != true {
		t.Fatalf("標頭：%v", hd)
	}
	h.mu.Lock()
	h.settings.LastAccount = "不變"
	eph := h.convs[id].Meta.Ephemeral
	h.mu.Unlock()
	if !eph {
		t.Fatal("要標成臨時對話")
	}
	sendAndWait(t, h, tv, id, "問個日常問題")
	h.mu.Lock()
	last := h.settings.LastAccount
	listed := false
	for _, s := range h.conversationList() {
		listed = listed || s.ID == id
	}
	trace := h.cliTraceOf(h.convs[id].Meta)
	h.mu.Unlock()
	if last != "不變" || listed {
		t.Fatalf("臨時對話不改預設帳戶（%q）也不列在清單（%v）", last, listed)
	}
	if trace == nil || len(trace.claudeProjectFolders) == 0 {
		t.Fatal("Claude 的臨時對話要找得到 CLI 的專案資料夾")
	}
	if !traceExists(trace) {
		t.Fatal("CLI 該留了逐字稿")
	}
	convDir := h.convDir(id)

	tv.send(map[string]any{"cmd": "quickChatEnd", "conversationId": id})
	tv.wait("對話關閉", func(m map[string]any) bool { return m["type"] == "conversationClosed" && m["conversationId"] == id })
	if _, err := os.Stat(convDir); err != nil || !traceExists(trace) {
		t.Fatal("關面板後要保留對話與 CLI 紀錄")
	}
	tv.send(map[string]any{"cmd": "quickChat", "conversationId": id, "paneId": "qc"})
	tv.wait("開回歷史", func(m map[string]any) bool { return m["type"] == "conversation" && m["conversationId"] == id })
	tv.send(map[string]any{"cmd": "quickChatDelete", "conversationId": id})
	tv.wait("刪掉歷史", func(m map[string]any) bool { return m["type"] == "conversationClosed" && m["conversationId"] == id })
	opsWait(t, "對話資料夾與 CLI 紀錄都刪掉", func() bool {
		_, e1 := os.Stat(convDir)
		return os.IsNotExist(e1) && !traceExists(trace)
	})
}

func TestQuickChatEndOnlyAffectsEphemeralAndDrafts(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft() // 一般對話
	tv.send(map[string]any{"cmd": "quickChatEnd", "conversationId": id})
	tv.send(map[string]any{"cmd": "quickChat", "paneId": "qc"})
	m := tv.wait("草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "qc" })
	qid := m["conversationId"].(string)
	tv.send(map[string]any{"cmd": "quickChatEnd", "conversationId": qid}) // 還沒送出的草稿直接丟掉
	opsWait(t, "草稿丟掉", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[qid] == nil })
	h.mu.Lock()
	still := h.convs[id] != nil
	h.mu.Unlock()
	if !still {
		t.Fatal("一般對話不該被 quickChatEnd 刪掉")
	}
}

func TestEphemeralRetainedOnStartup(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	tv.send(map[string]any{"cmd": "quickChat", "paneId": "qc"})
	m := tv.wait("草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "qc" })
	id := m["conversationId"].(string)
	sendAndWait(t, h, tv, id, "問")
	h.mu.Lock()
	h.convs[id].save(h)
	trace := h.cliTraceOf(h.convs[id].Meta)
	root := h.root
	h.mu.Unlock()
	// 「當掉」：不經 quickChatEnd，重開後仍能回顧、接著問
	h2 := &Hub{root: root, convs: map[string]*Conv{}, clis: map[string]*cliInfo{}}
	h2.settings = loadSettings(root)
	h2.loadAccounts()
	h2.loadConversations()
	if h2.convs[id] == nil || !h2.convs[id].Meta.Ephemeral || !traceExists(trace) {
		t.Fatal("重開後要保留臨時對話與 CLI 紀錄")
	}
}

// ---- 歷史指令 ----

func TestPromptHistory(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "把報表改成月結")
	sendAndWait(t, h, tv, id, "再改一次")
	sendAndWait(t, h, tv, id, "把報表改成月結") // 內容和較新的一則相同的略過是「較新的留著」
	h.mu.Lock()
	c := h.convs[id]
	voice := c.addItem("User")
	voice.Text, voice.Attachments = "語音訊息（0:12）", []Attachment{{ID: "a"}}
	attach := c.addItem("User")
	attach.Text, attach.Attachments = "  ", []Attachment{{ID: "b"}}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "promptHistory", "conversationId": id, "requestId": "ph1"})
	m := tv.wait("promptHistory", func(m map[string]any) bool { return m["type"] == "promptHistory" && m["requestId"] == "ph1" })
	list, _ := m["prompts"].([]any)
	var texts []string
	for _, x := range list {
		texts = append(texts, x.(map[string]any)["text"].(string))
	}
	if strings.Join(texts, "|") != "把報表改成月結|再改一次" {
		t.Fatalf("歷史指令（新到舊、去重、不含語音與空白）：%v", texts)
	}
	first := list[0].(map[string]any)
	if first["id"] == "" || first["seq"] == nil || first["time"] == nil || first["attachments"] != float64(0) {
		t.Fatalf("欄位：%v", first)
	}
	// 上限與長度
	var many []*Item
	for i := 0; i < 60; i++ {
		many = append(many, &Item{Kind: "User", Text: strings.Repeat("字", i+1)})
	}
	many = append(many, &Item{Kind: "User", Text: strings.Repeat("長", promptHistoryMaxChars+1)})
	if got := recentPrompts(many, promptHistoryLimit); len(got) != 50 || len([]rune(got[0].Text)) != 60 {
		t.Fatalf("最多 50 則、太長的不列：%d", len(got))
	}
}

// ---- 輸入框草稿 ----

func addTestView(t *testing.T, h *Hub) *testView {
	t.Helper()
	tv := &testView{t: t, h: h}
	tv.v = h.addView(func(b []byte) error {
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		tv.mu.Lock()
		tv.msgs = append(tv.msgs, m)
		tv.mu.Unlock()
		return nil
	})
	return tv
}

func TestComposerDraftRelayedToOtherViews(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	tv2 := addTestView(t, h)
	tv2.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv2.wait("init", func(m map[string]any) bool { return m["type"] == "init" })

	var sunk []string
	composerDraftSink = func(h *Hub, convID, text string) { sunk = append(sunk, convID+"="+text) }
	defer func() { composerDraftSink = nil }()

	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": id, "text": "打到一半"})
	m := tv2.wait("另一個視窗收到草稿", func(m map[string]any) bool { return m["type"] == "composerDrafts" })
	d := m["drafts"].([]any)[0].(map[string]any)
	if m["full"] != false || d["conversationId"] != id || d["text"] != "打到一半" || d["rev"] != float64(0) || d["from"] != nil {
		t.Fatalf("composerDrafts：%v", m)
	}
	time.Sleep(100 * time.Millisecond)
	tv.mu.Lock()
	for _, x := range tv.msgs {
		if x["type"] == "composerDrafts" {
			t.Fatal("送來的那個視窗不該收到自己的草稿")
		}
	}
	tv.mu.Unlock()
	h.mu.Lock()
	if len(sunk) != 1 || sunk[0] != id+"=打到一半" {
		t.Fatalf("要交給同步：%v", sunk)
	}
	h.mu.Unlock()

	// 一樣的字不重送；空白＝清掉
	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": id, "text": "打到一半"})
	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": id, "text": "  "})
	cleared := tv2.wait("清掉", func(m map[string]any) bool {
		if m["type"] != "composerDrafts" {
			return false
		}
		return m["drafts"].([]any)[0].(map[string]any)["text"] == ""
	})
	_ = cleared
	count := 0
	tv2.mu.Lock()
	for _, x := range tv2.msgs {
		if x["type"] == "composerDrafts" {
			count++
		}
	}
	tv2.mu.Unlock()
	if count != 2 {
		t.Fatalf("composerDrafts 的則數：%d", count)
	}
	// 沒有這個對話、太長的略過；再清一次什麼都不做
	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": "沒有", "text": "x"})
	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": id, "text": strings.Repeat("字", composerDraftMaxChars+1)})
	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": id, "text": ""})
	h.mu.Lock()
	n := len(h.draftsOf())
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("記得的草稿：%d", n)
	}

	// 新開的視窗在 init 之後收到整份
	tv.send(map[string]any{"cmd": "composerDraft", "conversationId": id, "text": "再打一點"})
	tv3 := addTestView(t, h)
	tv3.send(map[string]any{"cmd": "ready", "mode": "main"})
	full := tv3.wait("整份草稿", func(m map[string]any) bool { return m["type"] == "composerDrafts" && m["full"] == true })
	if full["drafts"].([]any)[0].(map[string]any)["text"] != "再打一點" {
		t.Fatalf("整份：%v", full)
	}
	tv3.mu.Lock()
	order := []string{}
	for _, x := range tv3.msgs {
		order = append(order, x["type"].(string))
	}
	tv3.mu.Unlock()
	if order[0] != "init" {
		t.Fatalf("整份要排在 init 之後：%v", order)
	}
}

func TestApplyComposerDraftsFromServer(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	from := "辦公室桌機"
	apply := func(full bool, pending map[string]bool, ds ...*composerDraftView) {
		h.mu.Lock()
		h.applyComposerDrafts(ds, full, pending)
		h.mu.Unlock()
	}
	apply(false, nil, &composerDraftView{convID: "c1", text: "A", rev: 5, at: 1, from: &from})
	m := tv.wait("伺服器的草稿", func(m map[string]any) bool { return m["type"] == "composerDrafts" })
	if d := m["drafts"].([]any)[0].(map[string]any); d["text"] != "A" || d["rev"] != float64(5) || d["from"] != "辦公室桌機" {
		t.Fatalf("%v", m)
	}
	count := func() int {
		tv.mu.Lock()
		defer tv.mu.Unlock()
		n := 0
		for _, x := range tv.msgs {
			if x["type"] == "composerDrafts" {
				n++
			}
		}
		return n
	}
	flush := func() { tv.send(map[string]any{"cmd": "ping"}); time.Sleep(60 * time.Millisecond) }
	apply(false, nil, &composerDraftView{convID: "c1", text: "舊的", rev: 4}) // 比記得的舊：不要
	apply(false, nil, &composerDraftView{convID: "c1", text: "A", rev: 5})  // 一樣：不重送
	apply(false, map[string]bool{"c1": true}, &composerDraftView{convID: "c1", text: "B", rev: 9})
	flush()
	if count() != 1 {
		t.Fatalf("這三種都不該轉給視窗：%d", count())
	}
	apply(false, nil, &composerDraftView{convID: "c1", text: "", rev: 6}) // 清掉
	tv.wait("清掉", func(m map[string]any) bool {
		return m["type"] == "composerDrafts" && m["drafts"].([]any)[0].(map[string]any)["text"] == ""
	})
	// 整份的沒列出、伺服器給過的當成清掉了
	apply(false, nil, &composerDraftView{convID: "c2", text: "C", rev: 7})
	apply(true, nil) // 整份：空
	tv.wait("c2 被清掉", func(m map[string]any) bool {
		if m["type"] != "composerDrafts" {
			return false
		}
		d := m["drafts"].([]any)[0].(map[string]any)
		return d["conversationId"] == "c2" && d["text"] == ""
	})
}
