package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForkTitleAndBlock(t *testing.T) {
	for in, want := range map[string]string{"報表": "報表（延伸）", "報表（延伸）": "報表（延伸 2）", "報表（延伸 2）": "報表（延伸 3）", "": "新對話（延伸）"} {
		if got := forkTitle(in); got != want {
			t.Errorf("%q → %q", in, got)
		}
	}
	if forkBlock(&Conv{Meta: ConvMeta{IsDraft: true}}) == "" || forkBlock(&Conv{convOpsState: convOpsState{forking: true}}) == "" || forkBlock(&Conv{}) != "" {
		t.Fatal("forkBlock")
	}
}

func TestForkCopyItemsSettlesAndRebases(t *testing.T) {
	src := []*Item{
		{ID: "i1", Kind: "User", Text: "問", Attachments: []Attachment{{Path: "/a/att/x.png"}}, CliUuid: "u1"},
		{ID: "i2", Kind: "Tool", Status: "Running", Output: "部分", RequestID: "r"},
		{ID: "i3", Kind: "Assistant", Status: "Running", Text: "寫到一半"},
		{ID: "i4", Kind: "Assistant", Status: "Running"},
		{ID: "i5", Kind: "Approval", Status: "Waiting"},
		{ID: "i6", Kind: "Thinking", Status: "Running", Text: "想"},
	}
	out := forkCopyItems(src, "/a/att", "/b/att")
	if len(out) != 5 {
		t.Fatalf("空的執行中回覆要拿掉：%d", len(out))
	}
	if out[0].Attachments[0].Path != "/b/att/x.png" || out[0].CliUuid != "u1" || src[0].Attachments[0].Path != "/a/att/x.png" {
		t.Fatalf("附件改路徑、不動原件：%+v", out[0])
	}
	if out[1].Status != "Cancelled" || !strings.Contains(out[1].Output, forkToolNote) || out[1].RequestID != "" {
		t.Fatalf("工具：%+v", out[1])
	}
	if out[2].Status != "Cancelled" || out[3].Status != "Cancelled" || out[3].Output != forkStaleCard || out[4].Status != "Done" {
		t.Fatalf("收尾：%+v %+v %+v", out[2], out[3], out[4])
	}
	if src[1].Status != "Running" {
		t.Fatal("原件不能動")
	}
}

func TestForkRecap(t *testing.T) {
	items := []*Item{
		{Kind: "User", Text: "舊的"}, {Kind: "Notice", NoticeKind: "clear"},
		{Kind: "User", Text: "問題"}, {Kind: "Tool"}, {Kind: "Assistant", Text: "答案"},
	}
	r := forkRecap(items)
	if !strings.Contains(r, "【使用者】問題") || !strings.Contains(r, "【代理】答案") || strings.Contains(r, "舊的") || !strings.HasPrefix(r, forkRecapIntro) {
		t.Fatalf("%s", r)
	}
	if forkRecap([]*Item{{Kind: "Tool"}}) != "" {
		t.Fatal("沒有內容回空字串")
	}
}

func TestRebasePath(t *testing.T) {
	if rebasePath("/a/att/x", "/a/att", "/b/att") != "/b/att/x" || rebasePath("/a/attx/x", "/a/att", "/b/att") != "/a/attx/x" || rebasePath("", "/a", "/b") != "" {
		t.Fatal("rebasePath")
	}
}

func TestForkConversationClaudeNative(t *testing.T) {
	h, tv, log := newOpsHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "第一則")
	h.mu.Lock()
	src := h.convs[id]
	srcTranscript := h.transcriptFor(src)
	title := src.Meta.Title
	h.mu.Unlock()
	if srcTranscript == "" {
		t.Fatal("要有逐字稿")
	}
	tv.send(map[string]any{"cmd": "forkConversation", "conversationId": id, "paneId": "p2"})
	m := tv.wait("新對話", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "p2" })
	fid := m["conversationId"].(string)
	if fid == id {
		t.Fatal("要是新的對話")
	}
	tv.wait("focus", func(m map[string]any) bool { return m["type"] == "focusConversation" && m["conversationId"] == fid })
	tv.wait("成功提示", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "已延伸成新的對話")
	})
	h.mu.Lock()
	f := h.convs[fid]
	meta := f.Meta
	nItems := len(f.Items)
	last := f.Items[nItems-1]
	h.mu.Unlock()
	if meta.ForkedFrom != id || meta.Title != title+"（延伸）" || !meta.SessionStarted || meta.SessionID == src.Meta.SessionID || meta.ForkSourceTranscript == "" || !meta.CustomFolder {
		t.Fatalf("meta：%+v", meta)
	}
	if nItems != 3 || last.Kind != "Notice" || last.NoticeKind != "fork" || !strings.Contains(last.HTML, "完整紀錄") {
		t.Fatalf("項目：%d %+v", nItems, last)
	}
	if _, err := os.Stat(meta.ForkSourceTranscript); err != nil {
		t.Fatalf("逐字稿副本：%v", err)
	}
	// 在新對話送訊息：用副本續接分支，session 開始後副本刪掉
	sendAndWait(t, h, tv, fid, "延伸後的新指示")
	l := opsLaunches(log)
	lastLaunch := l[len(l)-1]
	if !opsHasArg(lastLaunch, "--fork-session") {
		t.Fatalf("啟動參數：%v", lastLaunch)
	}
	opsWait(t, "副本清掉", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, err := os.Stat(filepath.Join(h.convDir(fid), forkSourceFolder))
		return h.convs[fid].Meta.ForkSourceTranscript == "" && os.IsNotExist(err)
	})
	// 原對話不受影響
	h.mu.Lock()
	same := len(h.convs[id].Items) == 2 && !h.convs[id].forking
	h.mu.Unlock()
	if !same {
		t.Fatal("原對話被動到了")
	}
}

func TestForkDraftBlockedAndNonNativeRecap(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "forkConversation", "conversationId": id})
	tv.wait("草稿不能延伸", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "沒有內容可以延伸")
	})

	// 沒有逐字稿可複製：改附前文節錄
	sendAndWait(t, h, tv, id, "第一則")
	h.mu.Lock()
	os.Remove(h.transcriptFor(h.convs[id]))
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "forkConversation", "conversationId": id, "paneId": "p3"})
	m := tv.wait("新對話", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "p3" })
	fid := m["conversationId"].(string)
	h.mu.Lock()
	meta := h.convs[fid].Meta
	h.mu.Unlock()
	if meta.SessionStarted || meta.ForkSourceTranscript != "" {
		t.Fatalf("沒有逐字稿時不能當原生分支：%+v", meta)
	}
	// 第一則訊息前面附前文節錄（假 CLI 看到「工具結果」字樣會跑工具：用這個確認節錄真的送到 CLI）
	tv.send(map[string]any{"cmd": "send", "conversationId": fid, "text": "接著做"})
	tv.wait("節錄送到 CLI", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Tool" && m["conversationId"] == fid
	})
}
