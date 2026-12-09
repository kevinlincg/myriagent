package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTranscriber：假的辨識器（不跑 Python、不碰麥克風）。gate 不是 nil 時等到它關閉才回
type fakeTranscriber struct {
	mu    sync.Mutex
	paths []string
	text  string
	secs  float64
	err   error
	gate  chan struct{}
}

func (f *fakeTranscriber) Transcribe(ctx context.Context, p string) (voiceTranscript, error) {
	f.mu.Lock()
	f.paths = append(f.paths, p)
	f.mu.Unlock()
	if f.gate != nil {
		<-f.gate
	}
	if f.err != nil {
		return voiceTranscript{}, f.err
	}
	return voiceTranscript{Text: f.text, Seconds: f.secs}, nil
}

func (f *fakeTranscriber) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.paths...)
}

func voiceDataURL(payload string) string {
	return "data:audio/webm;codecs=opus;base64," + base64.StdEncoding.EncodeToString([]byte(payload))
}

func toastWith(tv *testView, sub string) map[string]any {
	return tv.wait("提示："+sub, func(m map[string]any) bool {
		s, _ := m["text"].(string)
		return m["type"] == "toast" && strings.Contains(s, sub)
	})
}

func TestVoiceMessageSendsTranscript(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: " 幫我 看一下\n報表 ", secs: 12.4, gate: make(chan struct{})}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "open", "conversationId": id})
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("RIFFfake"), "wave": "0136985310"})
	// 辨識期間輸入區顯示「正在辨識語音…」
	tv.wait("忙碌", func(m map[string]any) bool {
		c, _ := m["composer"].(map[string]any)
		return m["type"] == "composer" && c != nil && c["busy"] == true && c["busyText"] == "正在辨識語音…"
	})
	waitForSpeech(t, "開始辨識", func() bool { return len(f.calls()) == 1 })
	rec := f.calls()[0]
	if got, err := os.ReadFile(rec); err != nil || string(got) != "RIFFfake" {
		t.Fatalf("錄音沒存好：%v %q", err, got)
	}
	if filepath.Dir(rec) != filepath.Join(h.convDir(id), "attachments") || !voiceIsRecordingName(filepath.Base(rec)) || filepath.Ext(rec) != ".weba" {
		t.Fatalf("錄音位置或檔名：%s", rec)
	}
	close(f.gate)
	// 閒下來之後忙碌解除
	tv.wait("忙碌解除", func(m map[string]any) bool {
		c, _ := m["composer"].(map[string]any)
		return m["type"] == "composer" && c != nil && c["busy"] == false
	})
	it := tv.wait("使用者那則", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User" && strings.Contains(x["html"].(string), "語音訊息（0:12）")
	})
	atts, _ := itemOf(it)["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("使用者那則要帶錄音附件：%v", itemOf(it))
	}
	a := atts[0].(map[string]any)
	if a["wave"] != "0136985310" || a["path"] != rec || a["kind"] != "Document" {
		t.Fatalf("附件：%v", a)
	}
	h.mu.Lock()
	c := h.convs[id]
	var userText string
	for _, x := range c.Items {
		if x.Kind == "User" {
			userText = x.Text
		}
	}
	title, draft := c.Meta.Title, c.Meta.IsDraft
	h.mu.Unlock()
	for _, must := range []string{"逐字稿：「幫我 看一下 報表」", "，長 0:12。", rec, "先用一段文字複誦"} {
		if !strings.Contains(userText, must) {
			t.Errorf("給代理的文字缺「%s」：%s", must, userText)
		}
	}
	if draft || title != "幫我 看一下 報表" {
		t.Fatalf("新對話的標題要用逐字稿：%q draft=%v", title, draft)
	}
	// 代理收到了：假 CLI 看到訊息裡的「工具」（附件說明「可用工具直接讀取」）就要求核准一個指令
	tv.wait("代理回應", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] != "User" && x["kind"] != "Error"
	})
}

func TestVoiceMessageRejects(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	// 沒有辨識器
	setVoiceTranscriber(h, nil)
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("x")})
	toastWith(tv, "沒有啟用語音訊息")
	// 格式不對
	f := &fakeTranscriber{text: "好"}
	setVoiceTranscriber(h, f)
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": "data:image/png;base64,AAAA"})
	toastWith(tv, "錄音的格式讀不了")
	// 遠端的上傳（還沒接上）要說清楚，不是默默吞掉
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "uploads": []any{map[string]any{"uploadId": "u1"}}})
	toastWith(tv, "上傳的語音訊息")
	// 沒有對話：不處理
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": "nope", "dataUrl": voiceDataURL("x")})
	time.Sleep(100 * time.Millisecond)
	if len(f.calls()) != 0 {
		t.Fatalf("不該辨識：%v", f.calls())
	}
}

func TestVoiceMessageFailureKeepsRecording(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{err: voiceFail("這台電腦找不到 Python")}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	m := toastWith(tv, "找不到 Python")
	if m["level"] != "error" {
		t.Fatalf("要是錯誤提示：%v", m)
	}
	rec := f.calls()[0]
	if !strings.Contains(m["text"].(string), rec) {
		t.Fatalf("提示要說錄音存在哪裡：%v", m["text"])
	}
	if _, err := os.Stat(rec); err != nil {
		t.Fatalf("辨識失敗要留下錄音：%v", err)
	}
	h.mu.Lock()
	c := h.convs[id]
	n, draft := len(c.Items), c.Meta.IsDraft
	_, busy := voiceBusy[c]
	h.mu.Unlock()
	if n != 0 || !draft || busy {
		t.Fatalf("失敗不該送出任何訊息：items=%d draft=%v busy=%v", n, draft, busy)
	}
	// 非預期的錯誤也要有說明
	f2 := &fakeTranscriber{err: errors.New("boom")}
	setVoiceTranscriber(h, f2)
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	toastWith(tv, "語音辨識出錯：boom")
}

func TestVoiceMessageEmptyTranscriptDeletesRecording(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: " \n ", secs: 1}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	toastWith(tv, "沒有聽到說話的內容，請再錄一次")
	if _, err := os.Stat(f.calls()[0]); !os.IsNotExist(err) {
		t.Fatalf("沒聽到內容要刪掉錄音：%v", err)
	}
	h.mu.Lock()
	n := len(h.convs[id].Items)
	h.mu.Unlock()
	if n != 0 {
		t.Fatal("不該送出")
	}
}

func TestVoiceMessageConversationDeletedDuringTranscribe(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: "你好", secs: 2, gate: make(chan struct{})}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	waitForSpeech(t, "開始辨識", func() bool { return len(f.calls()) == 1 })
	tv.send(map[string]any{"cmd": "close", "conversationId": id}) // 草稿被丟棄
	close(f.gate)
	rec := f.calls()[0]
	waitForSpeech(t, "錄音被清掉", func() bool { _, err := os.Stat(rec); return os.IsNotExist(err) })
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(voiceBusy) != 0 {
		t.Fatalf("忙碌計數沒歸零：%v", voiceBusy)
	}
}

func TestVoiceMessageQueuedWhenRunning(t *testing.T) {
	h, tv := newTestHub(t)
	f := &fakeTranscriber{text: "第二句", secs: 3, gate: make(chan struct{})}
	setVoiceTranscriber(h, f)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢一點"}) // 假 CLI 會花一點時間
	tv.send(map[string]any{"cmd": "voiceMessage", "conversationId": id, "dataUrl": voiceDataURL("abc")})
	waitForSpeech(t, "開始辨識", func() bool { return len(f.calls()) == 1 })
	h.mu.Lock()
	h.convs[id].running = true // 辨識完的那一刻正在跑
	h.mu.Unlock()
	close(f.gate)
	waitForSpeech(t, "排進佇列", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		q := h.convs[id].queue
		return len(q) == 1 && strings.Contains(q[0].Text, "逐字稿：「第二句」")
	})
	h.mu.Lock()
	h.convs[id].running = false
	h.mu.Unlock()
}

func TestVoiceInitField(t *testing.T) {
	_, tv := newTestHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	m := tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	if m["voiceInput"] != true {
		t.Fatalf("init 要帶 voiceInput：%v", m["voiceInput"])
	}
}

func TestVoiceStorePathNoOverwrite(t *testing.T) {
	dir := t.TempDir()
	a := voiceStorePath(dir, "語音訊息_x.weba")
	_ = os.WriteFile(a, []byte("1"), 0o644)
	b := voiceStorePath(dir, "語音訊息_x.weba")
	_ = os.WriteFile(b, []byte("2"), 0o644)
	c := voiceStorePath(dir, "語音訊息_x.weba")
	if a == b || b == c || filepath.Base(b) != "語音訊息_x (2).weba" || filepath.Base(c) != "語音訊息_x (3).weba" {
		t.Fatalf("重名：%s %s %s", a, b, c)
	}
	if !voiceIsRecordingName(filepath.Base(b)) {
		t.Fatal("重名之後仍是語音檔名")
	}
}
