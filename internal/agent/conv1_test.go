package agent

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 第 1 工作（Claude 完整）的流程測試：附件、插入、子代理、背景工作、上下文用量、token 計數

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 200, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func composerOf(m map[string]any) map[string]any {
	if m["type"] != "composer" {
		return nil
	}
	c, _ := m["composer"].(map[string]any)
	return c
}

func headerOf(m map[string]any) map[string]any {
	if m["type"] != "header" && m["type"] != "conversation" {
		return nil
	}
	hd, _ := m["header"].(map[string]any)
	return hd
}

func (tv *testView) waitAssistant(what, text string) map[string]any {
	tv.t.Helper()
	return tv.wait(what, func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Assistant" && x["status"] == "Done" && strings.Contains(x["html"].(string), text)
	})
}

func (tv *testView) waitIdleHeader(what string) {
	tv.t.Helper()
	tv.wait(what, func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && hd["running"] == false && m["type"] == "header"
	})
}

func TestPasteImageAttachesAndSendsAsImageBlock(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	data := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes(t, 2000, 1000))
	tv.send(map[string]any{"cmd": "pasteImage", "conversationId": id, "dataUrl": data, "name": "image.png"})
	m := tv.wait("附件出現在輸入區", func(m map[string]any) bool {
		c := composerOf(m)
		a, _ := c["attachments"].([]any)
		return c != nil && len(a) == 1 && c["busy"] == false
	})
	att := composerOf(m)["attachments"].([]any)[0].(map[string]any)
	if att["kind"] != "Image" || !strings.HasPrefix(att["name"].(string), "貼上的圖片_") || !strings.HasPrefix(att["thumbUrl"].(string), "/thumb?path=") || att["url"] == nil {
		t.Fatalf("附件內容不對：%v", att)
	}
	// 太寬的圖另存縮小的 JPEG 給模型
	h.mu.Lock()
	a := h.convs[id].x.atts[0]
	h.mu.Unlock()
	if len(a.ModelImages) != 1 || !strings.HasSuffix(a.ModelImages[0], ".jpg") || !strings.Contains(a.ModelImages[0], ".model") {
		t.Fatalf("給模型的圖：%v", a.ModelImages)
	}
	if img, _, err := decodeImageFile(a.ModelImages[0]); err != nil || img.Bounds().Dx() != modelImageMaxEdge || img.Bounds().Dy() != 784 {
		t.Fatalf("縮圖大小不對：%v %v", err, img)
	}
	// /thumb 給縮圖
	rec := httptest.NewRecorder()
	h.serveThumb(rec, httptest.NewRequest("GET", att["thumbUrl"].(string), nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("/thumb：%d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if img, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil || img.Bounds().Dx() != thumbSize {
		t.Fatalf("縮圖：%v", err)
	}
	// 送出：圖片以 image 區塊附上（假 CLI 回「收到 1 張圖」），使用者訊息帶著附件，輸入區清空
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "看這張"})
	tv.waitAssistant("代理看到圖", "收到 1 張圖：看這張")
	tv.wait("使用者訊息帶附件", func(m map[string]any) bool {
		x := itemOf(m)
		at, _ := x["attachments"].([]any)
		return x != nil && x["kind"] == "User" && len(at) == 1
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.convs[id].x.atts) != 0 {
		t.Fatal("送出後輸入區的附件沒清掉")
	}
}

func TestAttachmentNoteListsPaths(t *testing.T) {
	d := 12.5
	atts := []Attachment{
		{Name: "a.png", Kind: "Image", Path: "/x/a.png", ModelImages: []string{"/x/a.png"}},
		{Name: "b.pdf", Kind: "Document", Path: "/x/b.pdf"},
		{Name: "c.mp4", Kind: "Video", Path: "/x/c.mp4", Duration: &d, ModelImages: []string{"/m/1.jpg", "/m/2.jpg"}, Frames: []float64{1, 6.25}},
	}
	note := attachmentNote(atts)
	for _, want := range []string{"1. 圖片「a.png」：/x/a.png（圖片已附在這則訊息中）", "2. 檔案「b.pdf」：/x/b.pdf", "3. 影片「c.mp4」：/x/c.mp4（長 0:12，已附 2 張畫面（0:01、0:06））"} {
		if !strings.Contains(note, want) {
			t.Fatalf("附件說明少了 %q：\n%s", want, note)
		}
	}
	if attachmentNote(nil) != "" {
		t.Fatal("沒有附件不該有說明")
	}
}

func TestAddPathAttachmentAndRemove(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	src := filepath.Join(t.TempDir(), "報告.txt")
	_ = os.WriteFile(src, []byte("hello"), 0o644)
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	m := tv.wait("附件", func(m map[string]any) bool {
		c := composerOf(m)
		a, _ := c["attachments"].([]any)
		return c != nil && len(a) == 1
	})
	att := composerOf(m)["attachments"].([]any)[0].(map[string]any)
	stored := att["path"].(string)
	if att["kind"] != "Document" || att["size"] != "5 B" || att["thumbUrl"] != nil || filepath.Dir(stored) != h.attachmentDir(id) {
		t.Fatalf("附件：%v", att)
	}
	tv.send(map[string]any{"cmd": "removeAttachment", "conversationId": id, "id": att["id"]})
	tv.wait("移除", func(m map[string]any) bool {
		c := composerOf(m)
		a, _ := c["attachments"].([]any)
		return c != nil && len(a) == 0 && c["busy"] == false && m["type"] == "composer"
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stored); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("移除附件後檔案還在")
}

func TestStoredFileNameAvoidsCollisions(t *testing.T) {
	taken := map[string]bool{"a.txt": true, "a (2).txt": true}
	if got := storedFileName("dir/a.txt", func(n string) bool { return taken[n] }); got != "a (3).txt" {
		t.Fatalf("同名：%q", got)
	}
	if got := storedFileName(".txt", func(string) bool { return false }); got != "附件.txt" {
		t.Fatalf("沒有主檔名：%q", got)
	}
}

func TestDetectImageMediaTypeNeedsEndMarker(t *testing.T) {
	b := pngBytes(t, 4, 4)
	if got := detectImageMediaType(b[:12], b[len(b)-12:], int64(len(b))); got != "image/png" {
		t.Fatalf("完整的 PNG：%q", got)
	}
	cut := b[:len(b)-5]
	if got := detectImageMediaType(cut[:12], cut[len(cut)-12:], int64(len(cut))); got != "" {
		t.Fatalf("截斷的 PNG 不該認得：%q", got)
	}
}

func TestExifOrientationRotates(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	src.Set(0, 0, color.RGBA{255, 0, 0, 255})
	out := applyOrientation(src, 6) // 順時針轉 90 度
	if out.Bounds().Dx() != 2 || out.Bounds().Dy() != 3 {
		t.Fatalf("轉向後的大小：%v", out.Bounds())
	}
	if r, _, _, _ := out.At(1, 0).RGBA(); r>>8 != 255 {
		t.Fatal("左上角轉到右上角")
	}
}

// 沒有工具邊界時插入：CLI 先以第一則的 result 結束、再以插入的那則開下一輪；中間那個 result 不是這一輪的結尾
func TestSteerWithoutToolBoundary(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢一點"})
	tv.wait("執行中", func(m map[string]any) bool { hd := headerOf(m); return hd != nil && hd["running"] == true })
	tv.waitAssistant("第一則的回覆", "慢慢來")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "順便說哈囉"})
	tv.wait("插入的訊息成為使用者訊息", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User" && strings.Contains(x["html"].(string), "順便說哈囉")
	})
	reply := tv.index(func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Assistant" && x["status"] == "Done" && strings.Contains(x["html"].(string), "收到：順便說哈囉")
	})
	for reply < 0 {
		tv.waitAssistant("插入那則的回覆", "收到：順便說哈囉")
		reply = tv.index(func(m map[string]any) bool {
			x := itemOf(m)
			return x != nil && x["kind"] == "Assistant" && x["status"] == "Done" && strings.Contains(x["html"].(string), "收到：順便說哈囉")
		})
	}
	tv.waitIdleHeader("這一輪結束")
	idle := tv.index(func(m map[string]any) bool { hd := headerOf(m); return m["type"] == "header" && hd["running"] == false })
	if idle < reply {
		t.Fatalf("第一則的 result 不該結束這一輪（結束在 %d、插入那則的回覆在 %d）", idle, reply)
	}
	// 同一輪：開始時間一直沒變（中間的 result 結束這一輪的話，接著的那一輪會被當成 CLI 自己開的、從頭計時）
	var started any
	tv.mu.Lock()
	for _, m := range tv.msgs {
		if hd := headerOf(m); hd != nil && hd["running"] == true {
			if started == nil {
				started = hd["startedAt"]
			} else if hd["startedAt"] != started {
				tv.mu.Unlock()
				t.Fatalf("這一輪的開始時間變了：%v → %v", started, hd["startedAt"])
			}
		}
	}
	tv.mu.Unlock()
	// 沒有排進佇列
	if tv.find(func(m map[string]any) bool {
		c := composerOf(m)
		q, _ := c["queue"].([]any)
		return c != nil && len(q) > 0
	}) != nil {
		t.Fatal("插得進去的訊息不該留在佇列")
	}
}

// 工具執行中插入：可以取消（cancel_async_message），那則從對話移除、文字還回輸入框
func TestCancelSteerDuringTool(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "跑長工具"})
	tv.wait("工具卡", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Tool" && x["status"] == "Running"
	})
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "算了這則不要"})
	m := tv.wait("可以取消的插入", func(m map[string]any) bool {
		c := composerOf(m)
		s, _ := c["steered"].(map[string]any)
		return s != nil && s["text"] == "算了這則不要"
	})
	steered := composerOf(m)["steered"].(map[string]any)
	tv.send(map[string]any{"cmd": "cancelSteer", "conversationId": id, "id": steered["id"]})
	tv.wait("取消了", func(m map[string]any) bool { return m["type"] == "steerCancelled" && m["text"] == "算了這則不要" })
	tv.wait("那則被移除", func(m map[string]any) bool { return m["type"] == "removeItem" && m["id"] == steered["id"] })
	tv.waitAssistant("工具跑完", "指令跑完了")
	tv.waitIdleHeader("這一輪結束")
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, it := range h.convs[id].Items {
		if strings.Contains(it.Text, "也收到") || it.ID == steered["id"] {
			t.Fatalf("取消的訊息不該送到代理：%+v", it)
		}
	}
}

// 工具執行中插入、不取消：併進同一輪（只有一個 result）
func TestSteerDuringToolMergesIntoTurn(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "跑長工具"})
	tv.wait("工具卡", func(m map[string]any) bool { x := itemOf(m); return x != nil && x["kind"] == "Tool" })
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "也跑測試"})
	tv.waitAssistant("併進同一輪", "也收到：也跑測試")
	tv.waitIdleHeader("這一輪結束")
}

func TestSubagentProgressAndTranscript(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "派子代理"})
	card := tv.wait("子代理卡的結果", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Tool" && x["toolKind"] == "agent" && x["status"] == "Done"
	})
	out := itemOf(card)["output"].(string)
	if !strings.Contains(out, "── 子代理執行紀錄（共 1 項步驟）──\n▸ 搜尋內容：package") || !strings.HasSuffix(out, "── 子代理結論 ──\n找到 1 個檔案") {
		t.Fatalf("子代理卡的輸出：%q", out)
	}
	cardID := itemOf(card)["id"].(string)
	tv.wait("標頭的子代理用量", func(m map[string]any) bool {
		hd := headerOf(m)
		s, _ := hd["subagents"].(map[string]any)
		u, _ := s[cardID].(map[string]any)
		return u != nil && u["tokens"] == float64(2500) && u["done"] == true
	})
	tv.wait("進行中的用量", func(m map[string]any) bool {
		hd := headerOf(m)
		s, _ := hd["subagents"].(map[string]any)
		u, _ := s[cardID].(map[string]any)
		return u != nil && u["last"] == "Grep" && u["done"] == false
	})
}

func TestBackgroundTaskHeaderDetailAndStop(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "背景跑"})
	tv.waitAssistant("這一輪的回覆", "在背景跑測試")
	m := tv.wait("等背景工作", func(m map[string]any) bool {
		hd := headerOf(m)
		bg, _ := hd["background"].(map[string]any)
		return hd != nil && hd["running"] == false && bg != nil && bg["count"] == float64(1)
	})
	task := headerOf(m)["background"].(map[string]any)["tasks"].([]any)[0].(map[string]any)
	if task["tool"] != "執行指令" || task["title"] != "npm test" || task["taskId"] != "bg1" || task["stopId"] != "bg1" {
		t.Fatalf("背景工作：%v", task)
	}
	tv.send(map[string]any{"cmd": "taskDetail", "conversationId": id, "key": task["key"], "requestId": "d1"})
	d := tv.wait("詳細", func(m map[string]any) bool { return m["type"] == "taskDetail" && m["requestId"] == "d1" })
	if d["output"] != "第一行\n第二行\n" || d["agentNote"] != "跑測試" || d["content"] != "npm test" || !strings.Contains(d["explain"].(string), "執行測試") {
		t.Fatalf("詳細：%v", d)
	}
	tv.send(map[string]any{"cmd": "taskStop", "conversationId": id, "stopId": "bg1"})
	tv.wait("停止的提示", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["noticeKind"] == "backgroundTask" && strings.Contains(x["html"].(string), "已強制停止背景工作：執行指令：npm test")
	})
	tv.wait("背景工作清掉", func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && m["type"] == "header" && hd["background"] == nil
	})
}

// 背景工作完成：CLI 自己開一輪（閒置時看到這一輪的活動就標成執行中，result 結束它）
func TestBackgroundCompletionStartsCliTurn(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "背景完成"})
	tv.waitAssistant("CLI 自己那一輪的回覆", "背景的測試跑完了")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		idle1 := tv.indexAfter(0, func(m map[string]any) bool { hd := headerOf(m); return m["type"] == "header" && hd["running"] == false })
		run2 := tv.indexAfter(idle1+1, func(m map[string]any) bool { hd := headerOf(m); return m["type"] == "header" && hd["running"] == true })
		idle2 := tv.indexAfter(run2+1, func(m map[string]any) bool { hd := headerOf(m); return m["type"] == "header" && hd["running"] == false })
		if idle1 >= 0 && run2 > idle1 && idle2 > run2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("背景工作完成後 CLI 自己那一輪沒有標成執行中再結束")
}

func TestContextUsageAndTokens(t *testing.T) {
	// 先換時鐘再開中樞（背景的 goroutine 會讀它）；中樞在 Cleanup 裡先關掉才換回來
	tokenClock = func() time.Time { return time.Date(2026, 11, 20, 10, 0, 0, 0, time.Local) }
	t.Cleanup(func() { tokenClock = time.Now })
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitAssistant("回覆", "收到：你好")
	// 上下文：最近一次呼叫 3+1000+7＝1010；視窗先取 modelUsage 的 1000000，之後 get_context_usage 的 200000、門檻 160000
	tv.wait("上下文用量", func(m map[string]any) bool {
		hd := headerOf(m)
		ctx, _ := hd["context"].(map[string]any)
		return ctx != nil && ctx["used"] == float64(1010) && ctx["window"] == float64(200000) && ctx["autoCompactAt"] == float64(160000) && ctx["severity"] == "ok"
	})
	tv.wait("快取過期的重送成本", func(m map[string]any) bool {
		hd := headerOf(m)
		cr, _ := hd["coldResume"].(map[string]any)
		return cr != nil && cr["perMillion"] == 0.9 && hd["idleSince"] != nil
	})
	// token 計數：串流記到的 input 1003（含快取 1000）、output 7
	m := tv.wait("tokens", func(m map[string]any) bool {
		if m["type"] != "tokens" {
			return false
		}
		a, _ := m["tokens"].(map[string]any)["accounts"].(map[string]any)
		for _, v := range a {
			today := v.(map[string]any)["today"].(map[string]any)
			if today["output"] == float64(7) {
				return true
			}
		}
		return false
	})
	if m["tokens"].(map[string]any)["day"] != "2026-11-20" {
		t.Fatalf("日期：%v", m["tokens"])
	}
	h.mu.Lock()
	acct := h.convs[id].Meta.AccountID
	h.mu.Unlock()
	today := m["tokens"].(map[string]any)["accounts"].(map[string]any)[acct].(map[string]any)["today"].(map[string]any)
	if today["input"] != float64(1003) || today["cached"] != float64(1000) {
		t.Fatalf("今天的計數：%v", today)
	}
	// 第二輪：modelUsage 的累計多出 100／20，串流記了 1003／7 → 不補（寧可少算，不重複記）；結束時寫檔
	h.shutdown()
	b, err := os.ReadFile(filepath.Join(h.root, "usage-tokens.json"))
	if err != nil || !strings.Contains(string(b), "2026-11-20") {
		t.Fatalf("usage-tokens.json：%v %s", err, b)
	}
}

func TestLiveTurnTokensWhileRunning(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "跑長工具"})
	tv.wait("執行中的即時 token", func(m map[string]any) bool {
		hd := headerOf(m)
		return hd != nil && hd["running"] == true && hd["turnLive"] == true && hd["lastTurn"] == "輸入 1,003・輸出 1 tokens"
	})
	tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	tv.waitIdleHeader("停止")
}

func TestFailedTurnShowsErrorAndPausesQueue(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "失敗吧"})
	tv.wait("錯誤", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Error" && strings.Contains(x["html"].(string), "出錯了")
	})
	tv.waitIdleHeader("結束")
}
