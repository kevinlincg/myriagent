package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCleanTitle(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "",
		"  \n```\nx":           "x",
		"標題：「修正報表日期」。":         "修正報表日期",
		"## **登入頁改用 Passkey**": "登入頁改用 Passkey",
		"- 最新任務是: 比較三家物流":      "比較三家物流",
		"第一行\n第二行":             "第一行",
		"a\tb  c":              "a b c",
		"修正報表匯出的日期格式，並且順便把所有欄位都換成新的命名方式": "修正報表匯出的日期格式",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("%q → %q，要 %q", in, got, want)
		}
	}
}

func TestIsFollowUp(t *testing.T) {
	for in, want := range map[string]bool{"繼續": true, "好，繼續！": true, "ok 👍": true, "go ahead": true, "1": true, "b": true, "100": false, "請幫我改登入頁": false, "": false, "ok then do the thing": false} {
		if got := isFollowUp(in); got != want {
			t.Errorf("%q → %v", in, got)
		}
	}
}

func TestTitleExcerptAndFallback(t *testing.T) {
	items := []*Item{
		{Kind: "User", Text: "舊事情"}, {Kind: "Assistant", Text: "舊回覆"}, {Kind: "Notice", NoticeKind: "clear"},
		{Kind: "User", Text: "把登入頁改用 Passkey"}, {Kind: "Assistant", Text: "好，先看現況"},
		{Kind: "Tool", ToolName: "Bash", Title: "ls"},
		{Kind: "Plan", Plan: []PlanStep{{Text: "改前端", Status: "inProgress"}, {Text: "測試", Status: "pending"}}},
		{Kind: "User", Text: "好"},
	}
	ex := buildTitleExcerpt(items, true)
	if !strings.HasPrefix(ex, "（代理正在執行這一輪）\n<conversation>\n") || !strings.HasSuffix(ex, atReminder) {
		t.Fatalf("格式：%s", ex)
	}
	if strings.Contains(ex, "舊事情") || strings.Contains(ex, "舊回覆") {
		t.Fatal("/clear 之前的不收")
	}
	// 「好」只是回應：最新任務是 Passkey 那則
	if !strings.Contains(ex, atLatestLabel+"把登入頁改用 Passkey") || !strings.Contains(ex, "【待辦】") || !strings.Contains(ex, "【代理】好，先看現況") {
		t.Fatalf("內容：%s", ex)
	}
	if strings.Index(ex, "【使用者・最新") > strings.Index(ex, "【使用者】好") {
		t.Fatal("要依時間順序")
	}
	// 退而求其次：最新任務之後進行中的步驟；沒有就用那則訊息的第一行
	if f := titleFallback(items); f != "改前端" {
		t.Fatalf("fallback：%q", f)
	}
	items = items[:5]
	if f := titleFallback(items); f != "把登入頁改用 Passkey" {
		t.Fatalf("fallback：%q", f)
	}
	if buildTitleExcerpt(nil, false) != "" || buildTitleExcerpt([]*Item{{Kind: "Tool", ToolName: "x"}}, false) != "" || titleFallback([]*Item{{Kind: "Assistant", Text: "x"}}) != "" {
		t.Fatal("沒有使用者訊息也沒有代理回覆時沒有節錄")
	}
}

func TestParseClaudeTitle(t *testing.T) {
	if r := parseClaudeTitle(0, `{"result":"「報表匯出」","is_error":false}`, "", false); r.title != "報表匯出" {
		t.Fatalf("%+v", r)
	}
	if r := parseClaudeTitle(0, `{"result":"  ","is_error":false}`, "", false); r.err != "模型沒有回標題" {
		t.Fatalf("%+v", r)
	}
	if r := parseClaudeTitle(1, `{"result":"Credit balance is too low\nx","is_error":true}`, "", false); r.err != "結束碼 1：Credit balance is too low" {
		t.Fatalf("%+v", r)
	}
	if r := parseClaudeTitle(2, `not json`, "boom\nmore", false); r.err != "結束碼 2：boom" {
		t.Fatalf("%+v", r)
	}
	if r := parseClaudeTitle(-1, "", "", true); r.err != "執行逾時" {
		t.Fatalf("%+v", r)
	}
}

func TestAutoTitleLiveProcessAndFallbacks(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "修正報表匯出的日期")
	// 程序還開著：用 generate_session_title（不另開 CLI）
	var called atomic.Int32
	autoTitleRun = func(context.Context, autoTitleRequest) autoTitleResult {
		called.Add(1)
		return autoTitleResult{title: "不該用到"}
	}
	defer func() { autoTitleRun = runTitleRequest }()
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	opsWait(t, "改名", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].Meta.Title == "修正報表日期" })
	opsWait(t, "titling 結束", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.convs[id].titling })
	if called.Load() != 0 {
		t.Fatal("程序開著時不另開 CLI")
	}
	// 同一個程序第二次回一樣的標題＝沒有新的：改用 claude -p
	h.mu.Lock()
	h.convs[id].Meta.Title = "手動的名字"
	h.account(h.convs[id].Meta.AccountID).status = "ready"
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	opsWait(t, "改用 claude -p", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return called.Load() == 1 && h.convs[id].Meta.Title == "不該用到"
	})
}

func TestAutoTitleFailureUsesFallbackAndRespectsManualRename(t *testing.T) {
	t.Setenv("MYRIAGENT_FAKE_NOTITLE", "1")
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "修正報表匯出的日期")
	h.mu.Lock()
	h.closeSession(h.convs[id])
	h.account(h.convs[id].Meta.AccountID).status = "ready"
	h.mu.Unlock()
	autoTitleRun = func(context.Context, autoTitleRequest) autoTitleResult {
		return autoTitleResult{err: "結束碼 1：額度用完"}
	}
	defer func() { autoTitleRun = runTitleRequest }()
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	tv.wait("說明原因", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "沒能用 AI 產生標題（結束碼 1：額度用完），已改用最近的訊息命名")
	})
	h.mu.Lock()
	title := h.convs[id].Meta.Title
	h.mu.Unlock()
	if title != "修正報表匯出的日期" {
		t.Fatalf("標題：%q", title)
	}

	// 產生期間標題被改過：不蓋掉
	release := make(chan struct{})
	autoTitleRun = func(context.Context, autoTitleRequest) autoTitleResult {
		<-release
		return autoTitleResult{title: "AI 的標題"}
	}
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	tv.wait("titling", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "header" && hd["titling"] == true
	})
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id}) // 轉圈中再按：略過
	tv.send(map[string]any{"cmd": "rename", "conversationId": id, "title": "我自己取的"})
	opsWait(t, "手動改名", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].Meta.Title == "我自己取的" })
	close(release)
	opsWait(t, "titling 結束", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.convs[id].titling })
	h.mu.Lock()
	title = h.convs[id].Meta.Title
	h.mu.Unlock()
	if title != "我自己取的" {
		t.Fatalf("手動改過不能被蓋掉：%q", title)
	}
}

func TestAutoTitleDraftAndNoModelAccounts(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id}) // 草稿：什麼都不做
	sendAndWait(t, h, tv, id, "整理客戶名單")
	h.mu.Lock()
	h.closeSession(h.convs[id])
	h.clis["Claude"].path = "" // 找不到 CLI：不能呼叫模型
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	opsWait(t, "直接用最後一則訊息", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.convs[id].Meta.Title == "整理客戶名單" })
}
