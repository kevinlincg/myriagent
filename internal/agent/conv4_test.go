package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 第 1 工作的第二批：回溯、延伸、自動標題、改名、主代理與輸出風格、/goal、歷史指令、臨時對話、loadOlder

func (tv *testView) sendAndWait(id, text, reply string) {
	tv.t.Helper()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": text})
	tv.waitAssistant("回覆："+reply, reply)
	tv.waitIdleAfter(reply)
}

// waitIdleAfter：那則回覆之後標頭回到閒置
func (tv *testView) waitIdleAfter(reply string) {
	tv.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r := tv.index(func(m map[string]any) bool {
			x := itemOf(m)
			return x != nil && x["kind"] == "Assistant" && x["status"] == "Done" && strings.Contains(x["html"].(string), reply)
		})
		if r >= 0 && tv.indexAfter(r, func(m map[string]any) bool { hd := headerOf(m); return m["type"] == "header" && hd["running"] == false }) >= 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	tv.t.Fatalf("回覆「%s」之後沒有回到閒置", reply)
}

func userItemID(h *Hub, id, text string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, it := range h.convs[id].Items {
		if it.Kind == "User" && it.Text == text {
			return it.ID
		}
	}
	return ""
}

func TestRewindConversationAndFiles(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "第一則", "收到：第一則")
	tv.sendAndWait(id, "第二則", "收到：第二則")
	second := userItemID(h, id, "第二則")
	tv.send(map[string]any{"cmd": "rewindPreview", "conversationId": id, "itemId": second, "requestId": "r1"})
	p := tv.wait("預覽", func(m map[string]any) bool { return m["type"] == "rewindPreview" && m["requestId"] == "r1" })
	if p["error"] != nil || p["conversation"] != true || p["fileCount"] != float64(1) || p["insertions"] != float64(1) || p["deletions"] != float64(2) ||
		p["laterMessages"] != float64(1) || p["laterItems"] != float64(2) {
		t.Fatalf("預覽：%v", p)
	}
	if files := p["files"].([]any); len(files) != 1 || files[0] != "a.txt" {
		t.Fatalf("預覽的檔案（工作資料夾裡的顯示相對路徑）：%v", files)
	}
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": second, "conversation": true, "files": true})
	tv.wait("放回輸入框", func(m map[string]any) bool { return m["type"] == "rewound" && m["text"] == "第二則" })
	tv.wait("移除那則", func(m map[string]any) bool { return m["type"] == "removeItem" && m["id"] == second })
	tv.wait("提示", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Notice" && strings.Contains(x["html"].(string), "已回溯到「第二則」之前") && strings.Contains(x["html"].(string), "檔案也還原了")
	})
	h.mu.Lock()
	c := h.convs[id]
	resumeAt, oldSID, alive := c.Meta.ResumeAt, c.Meta.SessionID, h.alive(c)
	wd := c.workDir(h)
	h.mu.Unlock()
	if !strings.HasPrefix(resumeAt, "a-") || alive {
		t.Fatalf("分支點 %q、程序還在 %v", resumeAt, alive)
	}
	if b, _ := os.ReadFile(filepath.Join(wd, "a.txt")); string(b) != "還原了" {
		t.Fatal("檔案沒有還原（rewind_files 沒有實際做）")
	}
	// 下一則訊息以 --resume-session-at 分支：CLI 回報新的 session id，分支點用過就清掉
	tv.sendAndWait(id, "參數", "參數：")
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.Meta.ResumeAt != "" || c.Meta.SessionID == oldSID || !strings.HasPrefix(c.Meta.SessionID, "fork-") {
		t.Fatalf("分支後的 session：%q（原本 %q）、分支點 %q", c.Meta.SessionID, oldSID, c.Meta.ResumeAt)
	}
	for _, it := range c.Items {
		if it.Kind == "Assistant" && strings.Contains(it.Text, "參數：") && !strings.Contains(it.Text, "--resume-session-at "+resumeAt+" --fork-session") {
			t.Fatalf("沒有以分支點啟動：%s", it.Text)
		}
	}
}

func TestRewindFirstMessageStartsNewSession(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "唯一一則", "收到：唯一一則")
	h.mu.Lock()
	old := h.convs[id].Meta.SessionID
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": userItemID(h, id, "唯一一則"), "conversation": true, "files": false})
	tv.wait("放回輸入框", func(m map[string]any) bool { return m["type"] == "rewound" })
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	if c.Meta.SessionStarted || c.Meta.SessionID == old || c.Meta.ResumeAt != "" {
		t.Fatalf("第一則回溯要開新的 session：%+v", c.Meta)
	}
}

func TestRewindBlockedWhileRunning(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢一點"})
	tv.wait("執行中", func(m map[string]any) bool { hd := headerOf(m); return hd != nil && hd["running"] == true })
	tv.send(map[string]any{"cmd": "rewindPreview", "conversationId": id, "itemId": userItemID(h, id, "慢一點"), "requestId": "r2"})
	p := tv.wait("預覽", func(m map[string]any) bool { return m["type"] == "rewindPreview" && m["requestId"] == "r2" })
	if p["error"] != "這一輪還在執行：先按停止再回溯" {
		t.Fatalf("執行中不能回溯：%v", p)
	}
	tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	tv.waitIdleHeader("停止")
}

func TestForkConversationBranchesTranscript(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "原本的工作", "收到：原本的工作")
	tv.send(map[string]any{"cmd": "forkConversation", "conversationId": id, "paneId": "p9"})
	m := tv.wait("延伸出來的對話", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "p9" })
	hd := m["header"].(map[string]any)
	if hd["title"] != "原本的工作（延伸）" {
		t.Fatalf("標題：%v", hd["title"])
	}
	items := m["items"].([]any)
	last := items[len(items)-1].(map[string]any)
	if len(items) != 3 || last["noticeKind"] != "fork" || !strings.Contains(last["html"].(string), "新的代理帶著原對話的完整紀錄") {
		t.Fatalf("延伸的項目：%v", items)
	}
	fork := m["conversationId"].(string)
	h.mu.Lock()
	src := h.convs[fork].Meta.ForkSource
	sid := h.convs[fork].Meta.SessionID
	h.mu.Unlock()
	if _, err := os.Stat(src); err != nil || !strings.Contains(src, filepath.Join(fork, forkSourceFolder)) {
		t.Fatalf("逐字稿的副本：%q %v", src, err)
	}
	tv.sendAndWait(fork, "參數", "參數：")
	h.mu.Lock()
	c := h.convs[fork]
	var reply string
	for _, it := range c.Items {
		if it.Kind == "Assistant" && strings.HasPrefix(it.Text, "參數：") {
			reply = it.Text
		}
	}
	forkSource := c.Meta.ForkSource
	h.mu.Unlock()
	if !strings.Contains(reply, "--resume "+src+" --fork-session") || !strings.Contains(reply, "--session-id "+sid) {
		t.Fatalf("沒有以副本分支：%s", reply)
	}
	if forkSource != "" {
		t.Fatal("分支之後副本沒有清掉")
	}
	if forkTitle("甲（延伸）") != "甲（延伸 2）" || forkTitle("甲（延伸 2）") != "甲（延伸 3）" {
		t.Fatal("再延伸的標題")
	}
}

func TestAutoTitleRenamesFromModel(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "幫我看看登入頁為什麼壞了", "收到")
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	tv.wait("產生中", func(m map[string]any) bool { hd := headerOf(m); return hd != nil && hd["titling"] == true })
	tv.wait("新標題", func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && hd["title"] == "修正登入頁的錯誤" && hd["titling"] == false
	})
	_ = h
}

func TestAutoTitleFallsBackWhenModelFails(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "標題壞掉的對話\n第二行", "收到")
	tv.send(map[string]any{"cmd": "rename", "conversationId": id, "title": "舊的"})
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	tv.wait("改用訊息的第一行", func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && hd["title"] == "標題壞掉的對話"
	})
	tv.wait("說明原因", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(fmt.Sprint(m["text"]), "沒能用 AI 產生標題（結束碼 1：模型掛了）")
	})
}

func TestTitleRules(t *testing.T) {
	for in, want := range map[string]string{
		"「修正登入頁」。":          "修正登入頁",
		"標題：比較運費":           "比較運費",
		"## **加上深色模式**\n說明": "加上深色模式",
		"":                  "",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q)＝%q，要 %q", in, got, want)
		}
	}
	for in, want := range map[string]bool{"繼續": true, "好，繼續！": true, "1": true, "ok 👍": true, "先做 1、4": false, "修正登入頁": false} {
		if isFollowUp(in) != want {
			t.Errorf("isFollowUp(%q) 要 %v", in, want)
		}
	}
	items := []*Item{
		{Kind: "User", Text: "做登入頁"}, {Kind: "Assistant", Text: "做好了"},
		{Kind: "User", Text: "繼續"}, {Kind: "Assistant", Text: "又改了"},
	}
	ex := titleExcerpt(items, false)
	if !strings.Contains(ex, titleLatestLabel+"做登入頁") || !strings.Contains(ex, "【代理】又改了") {
		t.Fatalf("節錄要把「繼續」之前的要求標成最新：\n%s", ex)
	}
}

func TestRenameFollowsSessionTitleFromCLI(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "第一則", "收到：第一則")
	tv.send(map[string]any{"cmd": "rename", "conversationId": id, "title": "我取的名字"})
	tv.sendAndWait(id, "手機改名", "好")
	tv.wait("跟著 claude.ai 改的名稱", func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && hd["title"] == "從手機改的名字"
	})
}

func TestAgentAndOutputStyle(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "你好", "收到：你好")
	tv.wait("代理清單", func(m map[string]any) bool {
		hd := headerOf(m)
		a, _ := hd["agents"].([]any)
		s, _ := hd["outputStyles"].([]any)
		return len(a) == 2 && len(s) == 2
	})
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "nobody"})
	tv.wait("不認得的代理", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(fmt.Sprint(m["text"]), "沒有「nobody」")
	})
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "reviewer"})
	tv.send(map[string]any{"cmd": "setOutputStyle", "conversationId": id, "style": "Explanatory"})
	tv.wait("標頭", func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && hd["agent"] == "reviewer" && hd["outputStyle"] == "Explanatory"
	})
	tv.sendAndWait(id, "參數", "參數：")
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, it := range h.convs[id].Items {
		if it.Kind == "Assistant" && strings.HasPrefix(it.Text, "參數：") {
			if !strings.Contains(it.Text, "--agent reviewer") || !strings.Contains(it.Text, `"outputStyle":"Explanatory"`) {
				t.Fatalf("換了主代理要重開程序帶 --agent：%s", it.Text)
			}
			return
		}
	}
	t.Fatal("沒有參數的回覆")
}

func TestGoalShownAndCleared(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "/goal 測試全過", "收到")
	tv.wait("目標", func(m map[string]any) bool {
		hd := headerOf(m)
		g, _ := hd["goal"].(map[string]any)
		return g != nil && g["condition"] == "測試全過"
	})
	tv.send(map[string]any{"cmd": "goalClear", "conversationId": id})
	tv.wait("清除", func(m map[string]any) bool {
		hd := headerOf(m)
		return m["type"] == "header" && hd["goal"] == nil && hd["running"] == false && hd["lastPrompt"] != nil && hd["lastPrompt"].(map[string]any)["text"] == "/goal clear"
	})
}

func TestPromptHistory(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "甲", "收到：甲")
	tv.sendAndWait(id, "乙", "收到：乙")
	tv.sendAndWait(id, "甲", "收到：甲")
	tv.send(map[string]any{"cmd": "promptHistory", "conversationId": id, "requestId": "ph1"})
	m := tv.wait("歷史指令", func(m map[string]any) bool { return m["type"] == "promptHistory" && m["requestId"] == "ph1" })
	p := m["prompts"].([]any)
	if len(p) != 2 || p[0].(map[string]any)["text"] != "甲" || p[1].(map[string]any)["text"] != "乙" {
		t.Fatalf("最新的在前、相同的只留最新的：%v", p)
	}
}

func TestQuickChatIsEphemeral(t *testing.T) {
	h, tv := newTestHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.send(map[string]any{"cmd": "quickChat", "paneId": "q1"})
	m := tv.wait("臨時對話", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "q1" })
	hd := m["header"].(map[string]any)
	if hd["ephemeral"] != true || hd["title"] != "臨時對話" {
		t.Fatalf("標頭：%v", hd)
	}
	id := m["conversationId"].(string)
	tv.sendAndWait(id, "今天天氣", "收到：今天天氣")
	if tv.find(func(m map[string]any) bool {
		if m["type"] != "conversations" {
			return false
		}
		for _, x := range m["items"].([]any) {
			if x.(map[string]any)["id"] == id {
				return true
			}
		}
		return false
	}) != nil {
		t.Fatal("臨時對話不該列在清單")
	}
	tv.send(map[string]any{"cmd": "quickChatEnd", "conversationId": id})
	tv.wait("關掉", func(m map[string]any) bool { return m["type"] == "conversationClosed" && m["conversationId"] == id })
	if _, err := os.Stat(h.convDir(id)); !os.IsNotExist(err) {
		t.Fatal("臨時對話的資料夾沒刪")
	}
}

func TestLoadOlderPages(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	c := h.convs[id]
	c.Meta.IsDraft = false
	for i := 0; i < 100; i++ {
		c.addItem("Notice")
	}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "loadOlder", "conversationId": id, "beforeId": "i21"})
	m := tv.wait("較早的", func(m map[string]any) bool { return m["type"] == "olderItems" && m["beforeId"] == "i21" })
	if items := m["items"].([]any); len(items) != 20 || m["hasMore"] != false || items[19].(map[string]any)["id"] != "i20" {
		t.Fatalf("i21 之前的 20 筆：%d %v", len(items), m["hasMore"])
	}
	tv.send(map[string]any{"cmd": "loadOlder", "conversationId": id, "beforeId": "不存在"})
	m = tv.wait("找不到就回最後一頁", func(m map[string]any) bool { return m["type"] == "olderItems" && m["beforeId"] == "不存在" })
	if items := m["items"].([]any); len(items) != pageSize || m["hasMore"] != true {
		t.Fatalf("最後一頁：%d", len(items))
	}
}
