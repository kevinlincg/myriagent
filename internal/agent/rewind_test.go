package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 送一則訊息、等這一輪結束；回傳那則使用者項目
func sendAndWait(t *testing.T, h *Hub, tv *testView, id, text string) *Item {
	t.Helper()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": text})
	opsWait(t, "一輪結束："+text, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		c := h.convs[id]
		if c.running || len(c.Items) == 0 {
			return false
		}
		for i := len(c.Items) - 1; i >= 0; i-- {
			if c.Items[i].Kind == "User" && c.Items[i].Text == text {
				return i < len(c.Items)-1 && c.Items[len(c.Items)-1].Kind == "Assistant"
			}
		}
		return false
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	for i := len(c.Items) - 1; i >= 0; i-- {
		if c.Items[i].Kind == "User" && c.Items[i].Text == text {
			cp := *c.Items[i]
			return &cp
		}
	}
	return nil
}

func lastMsg(tv *testView, typ string) map[string]any {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	for i := len(tv.msgs) - 1; i >= 0; i-- {
		if tv.msgs[i]["type"] == typ {
			return tv.msgs[i]
		}
	}
	return nil
}

func TestRewindPreviewAndRewindConversationAndFiles(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := tv.newDraft()
	u1 := sendAndWait(t, h, tv, id, "第一則")
	u2 := sendAndWait(t, h, tv, id, "第二則")
	if u1.CliUuid == "" || u2.CliUuid == "" || u1.CliUuid == u2.CliUuid {
		t.Fatalf("使用者項目要記下各自的 uuid：%q %q", u1.CliUuid, u2.CliUuid)
	}

	// 預覽：這則與之後共 2 個項目、1 則使用者訊息；對話回得去；檔案 dry run（工作資料夾裡的顯示相對路徑）
	tv.send(map[string]any{"cmd": "rewindPreview", "conversationId": id, "itemId": u2.ID, "requestId": "rw1"})
	p := tv.wait("rewindPreview", func(m map[string]any) bool { return m["type"] == "rewindPreview" && m["requestId"] == "rw1" })
	if p["error"] != nil || p["laterItems"] != float64(2) || p["laterMessages"] != float64(1) || p["conversation"] != true || p["conversationError"] != nil {
		t.Fatalf("預覽：%v", p)
	}
	files, _ := p["files"].([]any)
	if len(files) != 2 || files[0] != "a.txt" || files[1] != "/elsewhere/b.txt" || p["fileCount"] != float64(2) || p["insertions"] != float64(4) || p["deletions"] != float64(1) || p["filesError"] != nil {
		t.Fatalf("預覽的檔案：%v", p)
	}
	if got := opsControls(log, "rewind_files"); len(got) != 1 || got[0]["dry_run"] != true || got[0]["user_message_id"] != u2.CliUuid {
		t.Fatalf("dry run：%v", got)
	}

	// 回溯（對話＋檔案）
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u2.ID, "files": true, "conversation": true})
	back := tv.wait("rewound", func(m map[string]any) bool { return m["type"] == "rewound" })
	if back["text"] != "第二則" {
		t.Fatalf("rewound：%v", back)
	}
	if got := opsControls(log, "rewind_files"); len(got) != 2 || got[1]["dry_run"] != false {
		t.Fatalf("實際還原：%v", got)
	}
	opsWait(t, "分支點記下、程序關掉", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.convs[id].Meta.ResumeAt != "" && h.convs[id].sess == nil
	})
	h.mu.Lock()
	c := h.convs[id]
	resumeAt := c.Meta.ResumeAt
	kinds := []string{}
	for _, it := range c.Items {
		kinds = append(kinds, it.Kind)
	}
	h.mu.Unlock()
	if resumeAt != "a-"+u1.CliUuid {
		t.Fatalf("分支點應是第一則的回覆：%s", resumeAt)
	}
	if strings.Join(kinds, ",") != "User,Assistant,Notice" {
		t.Fatalf("這則與之後的項目要移除、加一則提示：%v", kinds)
	}
	tv.wait("removeItem 給這則", func(m map[string]any) bool { return m["type"] == "removeItem" && m["id"] == u2.ID })

	// 下一則訊息從分支點開：--resume-session-at 那則 --fork-session；新 session 開始後記新的 id、清掉分支點
	sendAndWait(t, h, tv, id, "第三則")
	launches := opsLaunches(log)
	last := launches[len(launches)-1]
	if !opsHasArg(last, "--resume-session-at") || !opsHasArg(last, "--fork-session") || !opsHasArg(last, resumeAt) {
		t.Fatalf("啟動參數：%v", last)
	}
	opsWait(t, "新的 session id", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.convs[id].Meta.ResumeAt == "" && h.convs[id].Meta.SessionID == "11111111-2222-3333-4444-555555555555"
	})
}

func TestRewindFirstMessageStartsNewSession(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := tv.newDraft()
	u1 := sendAndWait(t, h, tv, id, "第一則")
	h.mu.Lock()
	oldSID := h.convs[id].Meta.SessionID
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u1.ID, "conversation": true})
	tv.wait("rewound", func(m map[string]any) bool { return m["type"] == "rewound" && m["text"] == "第一則" })
	opsWait(t, "回到全新的 session", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		m := h.convs[id].Meta
		return m.SessionID != oldSID && !m.SessionStarted && m.ResumeAt == ""
	})
	if got := opsControls(log, "rewind_files"); len(got) != 0 {
		t.Fatalf("只回溯對話不該動檔案：%v", got)
	}
}

func TestRewindFilesOnlyKeepsConversation(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	u1 := sendAndWait(t, h, tv, id, "第一則")
	sendAndWait(t, h, tv, id, "第二則")
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u1.ID, "files": true})
	tv.wait("只還原檔案的提示", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Notice" && strings.Contains(x["html"].(string), "已把檔案還原到")
	})
	h.mu.Lock()
	n, resume := len(h.convs[id].Items), h.convs[id].Meta.ResumeAt
	h.mu.Unlock()
	if n != 5 || resume != "" || lastMsg(tv, "rewound") != nil {
		t.Fatalf("對話不該動：%d 個項目、分支點 %q", n, resume)
	}
}

func TestRewindFilesFailureLeavesConversationUntouched(t *testing.T) {
	t.Setenv("MYRIAGENT_FAKE_NOCHECKPOINT", "1")
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	u2 := sendAndWait(t, h, tv, id, "第二則")
	tv.send(map[string]any{"cmd": "rewindPreview", "conversationId": id, "itemId": u2.ID, "requestId": "rw2"})
	p := tv.wait("預覽", func(m map[string]any) bool { return m["type"] == "rewindPreview" && m["requestId"] == "rw2" })
	if p["conversation"] != true || !strings.Contains(p["filesError"].(string), "沒有檔案還原點") {
		t.Fatalf("預覽：%v", p)
	}
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u2.ID, "files": true, "conversation": true})
	tv.wait("檔案沒有還原", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "檔案沒有還原") && strings.Contains(m["text"].(string), "對話也沒有回溯")
	})
	h.mu.Lock()
	n := len(h.convs[id].Items)
	h.mu.Unlock()
	if n != 4 || lastMsg(tv, "rewound") != nil {
		t.Fatalf("檔案失敗時對話不動：%d 個項目", n)
	}
}

func TestRewindBlockedCases(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	u1 := sendAndWait(t, h, tv, id, "第一則")
	// 助理的項目不是使用者訊息
	h.mu.Lock()
	var assistant string
	for _, it := range h.convs[id].Items {
		if it.Kind == "Assistant" {
			assistant = it.ID
		}
	}
	h.mu.Unlock()
	n := 0
	check := func(item, want string) {
		t.Helper()
		n++
		rid := "b-" + item + strings.Repeat("x", n)
		tv.send(map[string]any{"cmd": "rewindPreview", "conversationId": id, "itemId": item, "requestId": rid})
		p := tv.wait("預覽 "+item, func(m map[string]any) bool { return m["type"] == "rewindPreview" && m["requestId"] == rid })
		if e, _ := p["error"].(string); !strings.Contains(e, want) {
			t.Fatalf("%s：%v", item, p)
		}
	}
	check(assistant, "找不到這則訊息")
	// 舊訊息沒有 uuid
	h.mu.Lock()
	h.convs[id].item(u1.ID).CliUuid = ""
	h.mu.Unlock()
	check(u1.ID, "不能回溯")
	// 執行中
	h.mu.Lock()
	h.convs[id].item(u1.ID).CliUuid = u1.CliUuid
	h.convs[id].running = true
	h.mu.Unlock()
	check(u1.ID, "這一輪還在執行")
	h.mu.Lock()
	h.convs[id].running = false
	h.mu.Unlock()
	// 背景工作
	rewindBackgroundBusy = func(*Hub, *Conv) bool { return true }
	defer func() { rewindBackgroundBusy = nil }()
	check(u1.ID, "背景工作")
	// 沒有 uuid 的 rewind 指令也只是提示，不動對話
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u1.ID, "conversation": true})
	tv.wait("提示", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "背景工作")
	})
}

func TestRewindTranscriptMissingReportsConversationError(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	u2 := sendAndWait(t, h, tv, id, "第二則")
	h.mu.Lock()
	path := h.transcriptFor(h.convs[id])
	h.mu.Unlock()
	if path == "" {
		t.Fatal("假 CLI 該寫過逐字稿")
	}
	_ = os.Remove(path)
	tv.send(map[string]any{"cmd": "rewindPreview", "conversationId": id, "itemId": u2.ID, "requestId": "rw3"})
	p := tv.wait("預覽", func(m map[string]any) bool { return m["type"] == "rewindPreview" && m["requestId"] == "rw3" })
	if p["conversation"] != false || !strings.Contains(p["conversationError"].(string), "找不到這則之前的分支點") {
		t.Fatalf("預覽：%v", p)
	}
	tv.send(map[string]any{"cmd": "rewind", "conversationId": id, "itemId": u2.ID, "conversation": true})
	tv.wait("對話沒有回溯", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "對話沒有回溯")
	})
	h.mu.Lock()
	n := len(h.convs[id].Items)
	h.mu.Unlock()
	if n != 4 {
		t.Fatalf("找不到分支點時對話不動：%d", n)
	}
}

func TestFindRewindPoint(t *testing.T) {
	line := func(typ, uuid, parent, subtype string) string {
		p := "null"
		if parent != "" {
			p = `"` + parent + `"`
		}
		s := ""
		if subtype != "" {
			s = `,"subtype":"` + subtype + `"`
		}
		return `{"type":"` + typ + `","uuid":"` + uuid + `","parentUuid":` + p + s + `}`
	}
	lines := []string{
		line("user", "u1", "", ""),
		line("assistant", "a1", "u1", ""),
		line("attachment", "x1", "a1", ""), // 中間夾著不是 assistant 的紀錄：繼續往前找
		line("user", "u2", "x1", ""),
		line("system", "c1", "", "compact_boundary"),
		line("user", "u3", "c1", ""),
		"壞掉的一行",
	}
	cases := []struct {
		uuid string
		kind rewindKind
		at   string
	}{
		{"u1", rewindFirst, ""},
		{"u2", rewindAt, "a1"},
		{"u3", rewindNotFound, ""}, // 剛好在壓縮之後
		{"a1", rewindNotFound, ""}, // 不是使用者訊息
		{"nope", rewindNotFound, ""},
	}
	for _, c := range cases {
		p := findRewindPoint(lines, c.uuid)
		if p.kind != c.kind || p.assistantUuid != c.at {
			t.Errorf("%s → %+v", c.uuid, p)
		}
	}
	// 循環不會卡住
	if p := findRewindPoint([]string{line("user", "a", "b", ""), line("system", "b", "a", "")}, "a"); p.kind != rewindNotFound {
		t.Errorf("循環：%+v", p)
	}
}

func TestProjectFolderNameAndTranscriptLookup(t *testing.T) {
	if got := projectFolderName("/Users/me/my proj/"); got != "-Users-me-my-proj" {
		t.Fatalf("專案資料夾名稱：%s", got)
	}
	if got := projectFolderName(`C:\repo\proj`); got != "C--repo-proj" {
		t.Fatalf("專案資料夾名稱：%s", got)
	}
	cfg := t.TempDir()
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	p := claudeTranscriptPath(cfg, sid, "/w/a")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("{}\n"), 0o644)
	if findClaudeTranscript(cfg, sid, "/w/a") != p {
		t.Fatal("找得到推算位置的逐字稿")
	}
	if findClaudeTranscript(cfg, sid, "/w/b") != "" {
		t.Fatal("別的資料夾沒有")
	}
	// 換過工作資料夾：在原來的專案資料夾找到
	if findClaudeTranscriptElsewhere(cfg, sid, "/w/b") != p {
		t.Fatal("換過資料夾要找到原來那份")
	}
	if findClaudeTranscriptElsewhere(cfg, sid, "/w/a") != "" {
		t.Fatal("就在目前資料夾時不用找")
	}
	if findClaudeTranscript(cfg, "不是 uuid", "/w/a") != "" {
		t.Fatal("session id 不是 uuid 不找")
	}
}

func TestRewindPathLabel(t *testing.T) {
	if rewindPathLabel("/w/a/b.txt", "/w/a") != "b.txt" || rewindPathLabel("/x/y.txt", "/w/a") != "/x/y.txt" {
		t.Fatal("工作資料夾裡的顯示相對路徑，其他照原樣")
	}
}
