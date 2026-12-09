package agent

import (
	"strings"
	"testing"
)

// 語音訊息送出時，輸入區原本的附件一起帶出去（錄音排在最後）
func TestVoiceMessageIncludesComposerAttachments(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: "看這張", secs: 5}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	src := writeTestPNG(t, t.TempDir(), "圖.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	tv.waitAttachments(id, 1)
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc"), "wave": "0123"})
	var user map[string]any
	user = tv.wait("使用者那則", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User"
	})
	atts, _ := itemOf(user)["attachments"].([]any)
	if len(atts) != 2 || atts[0].(map[string]any)["name"] != "圖.png" || atts[1].(map[string]any)["wave"] != "0123" {
		t.Fatalf("要帶輸入區原本的附件與錄音：%v", atts)
	}
	h.mu.Lock()
	pending := h.convs[id].hasPendingAttachments()
	h.mu.Unlock()
	if pending {
		t.Fatal("送出後輸入區要清空")
	}
}

// 辨識失敗：錄音放回輸入區，使用者可以直接送出讓代理處理
func TestVoiceFailureRecordingCanBeSent(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{err: voiceFail("辨識壞了")}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	tv.waitAttachments(id, 1)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "請聽這段"})
	user := tv.wait("使用者那則", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User"
	})
	if atts, _ := itemOf(user)["attachments"].([]any); len(atts) != 1 {
		t.Fatalf("錄音跟著送出：%v", itemOf(user))
	}
	// 移除後檔案刪掉
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("def")})
	atts := tv.waitAttachments(id, 1)
	tv.send(map[string]any{"cmd": "removeAttachment", "conversationId": id, "id": atts[0].(map[string]any)["id"]})
	tv.waitAttachments(id, 0)
	_ = h
}

// 執行中辨識完：排進佇列，佇列顯示「語音訊息（0:03）（附 1 個檔案）」，錄音附件跟著那則；輪到它時畫面上是顯示文字
func TestVoiceQueuedShowsDisplayAndKeepsAttachment(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: "第二句", secs: 3, gate: make(chan struct{})}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	waitForSpeech(t, "開始辨識", func() bool { return len(f.calls()) == 1 })
	h.mu.Lock()
	h.convs[id].running = true
	h.mu.Unlock()
	close(f.gate)
	tv.wait("佇列顯示文字", func(m map[string]any) bool {
		c, _ := m["composer"].(map[string]any)
		q, _ := c["queue"].([]any)
		return m["type"] == "composer" && len(q) == 1 && q[0].(map[string]any)["text"] == "語音訊息（0:03）（附 1 個檔案）"
	})
	h.mu.Lock()
	q := h.convs[id].queue
	ok := len(q) == 1 && len(q[0].atts) == 1 && strings.Contains(q[0].Text, "逐字稿：「第二句」") && q[0].display == "語音訊息（0:03）"
	h.convs[id].running = false
	h.mu.Unlock()
	if !ok {
		t.Fatalf("佇列的內容：%+v", q)
	}
	// 輪到它：用空送接著送（佇列暫停時）
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": ""})
	user := tv.wait("使用者那則", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User"
	})
	x := itemOf(user)
	if x["html"] != renderUserText("語音訊息（0:03）") {
		t.Fatalf("畫面顯示文字：%v", x["html"])
	}
	if atts, _ := x["attachments"].([]any); len(atts) != 1 {
		t.Fatalf("錄音附件保留：%v", x)
	}
}

// 辨識中不能送出（附件還在處理）：sendRejected 把字還回去，不建立項目、草稿不變正式
func TestSendRejectedWhileVoiceBusy(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: "好", secs: 1, gate: make(chan struct{})}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	waitForSpeech(t, "開始辨識", func() bool { return len(f.calls()) == 1 })
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "我先打字"})
	m := tv.wait("sendRejected", func(m map[string]any) bool { return m["type"] == "sendRejected" })
	if m["text"] != "我先打字" || !strings.Contains(m["reason"].(string), "附件還在處理中") {
		t.Fatalf("sendRejected：%v", m)
	}
	h.mu.Lock()
	c := h.convs[id]
	n, draft := len(c.Items), c.Meta.IsDraft
	h.mu.Unlock()
	if n != 0 || !draft {
		t.Fatalf("被拒的送出不能改變對話：items=%d draft=%v", n, draft)
	}
	// 辨識完後正常送出；等它做完再結束，背景工作不能還在寫測試的暫存資料夾
	close(f.gate)
	tv.wait("辨識完的訊息送出", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Assistant" && x["status"] == "Done"
	})
}

func TestQueueWireText(t *testing.T) {
	got := queueWire([]QueuedMessage{
		{ID: "1", Text: "普通"},
		{ID: "2", Text: "給代理的長文字", display: "語音訊息（0:05）", atts: []*attachment{{ID: "a"}}},
		{ID: "3", Text: "", atts: []*attachment{{ID: "a"}, {ID: "b"}}},
	})
	if got[0].Text != "普通" || got[1].Text != "語音訊息（0:05）（附 1 個檔案）" || got[2].Text != "（附 2 個檔案）" {
		t.Fatalf("%+v", got)
	}
}
