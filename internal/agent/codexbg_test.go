package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 一輪結束時還在跑的 Codex 指令：標頭有 background；它跑完時（沒有一輪在進行）隱藏送出接續訊息並加提示
func TestCodexBackgroundCommandContinues(t *testing.T) {
	h, tv, _ := newCodexTestHub(t)
	done := filepath.Join(t.TempDir(), "bg-done")
	t.Setenv("MYRIAGENT_FAKE_CODEX_BG_DONE", done)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "背景"})
	tv.waitIdle(id)
	bgNow := func() (any, string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		c := h.convs[id]
		return h.headerBackground(c), bgCompletedTitle(h.bgWorkCount(c) > 0)
	}
	bg, title := bgNow()
	m, _ := bg.(map[string]any)
	if m == nil || m["count"] != 1 || title != "代理已回覆，背景工作還在執行" {
		t.Fatalf("背景：%v／%s", bg, title)
	}
	if err := os.WriteFile(done, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tv.waitItem("接續提示", func(it map[string]any) bool {
		return it["kind"] == "Notice" && it["noticeKind"] == "backgroundTask" && htmlHas(it, "背景指令已結束：`npm run dev`（結束碼 0，執行了 2 分 5 秒），代理接著處理。")
	})
	// 接續訊息是隱藏送出的：代理收到系統通知，對話裡沒有使用者項目
	defer func() {
		if t.Failed() {
			h.mu.Lock()
			for _, it := range h.convs[id].Items {
				t.Logf("%s %s %q %q", it.Kind, it.Status, it.Text, it.HTML)
			}
			h.mu.Unlock()
		}
	}()
	tv.waitItem("代理處理接續", func(it map[string]any) bool {
		return it["kind"] == "Assistant" && htmlHas(it, "收到：（系統通知：你先前放到背景執行的指令已經結束")
	})
	tv.waitIdle(id)
	if bg, _ := bgNow(); bg != nil {
		t.Fatalf("跑完了不該還有背景工作：%v", bg)
	}
	h.mu.Lock()
	for _, it := range h.convs[id].Items {
		if it.Kind == "User" && strings.Contains(it.Text, "系統通知") {
			t.Error("接續訊息不該顯示成使用者項目")
		}
	}
	h.mu.Unlock()
}

func TestBackgroundDescribeAndLimit(t *testing.T) {
	code := 1
	got := bgDescribeFinished(codexBGFinished{Title: "npm test", Status: "Failed", ExitCode: &code, Duration: 3_700_000})
	if got != "`npm test`（結束碼 1，執行了 1 小時 1 分）" {
		t.Fatal(got)
	}
	if bgDescribeFinished(codexBGFinished{Status: "Declined"}) != "背景指令（沒有執行）" {
		t.Fatal("被拒絕")
	}
	// 連續自動接續達上限：不再送，只加提示
	h, tv, _ := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)
	h.mu.Lock()
	p := codexOf(h.convs[id])
	p.bg.continues = maxAutoContinues
	p.bg.finished = []codexBGFinished{{Title: "x", Status: "Done"}}
	ok := h.codexContinueAfterBackground(h.convs[id], p)
	h.mu.Unlock()
	if ok {
		t.Fatal("達上限不該接續")
	}
	tv.waitItem("上限提示", func(it map[string]any) bool {
		return it["noticeKind"] == "backgroundTask" && htmlHas(it, "已連續自動接著處理 10 次")
	})
}
