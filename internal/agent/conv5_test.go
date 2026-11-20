package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/claude"
)

// 第 1 工作的第三批：程序的生命週期（閒置回收、app 重開後接續、續接不到、API 過載自動重試、額度用完）

// newTestHubAt：在同一個資料夾再開一個中樞（模擬 app 重開；HOME 沿用 newTestHub 設的）
func newTestHubAt(t *testing.T, root string) (*Hub, *testView) {
	t.Helper()
	h := &Hub{root: root, convs: map[string]*Conv{}, views: map[*View]struct{}{}, clis: map[string]*cliInfo{}, flushKick: make(chan struct{}, 1)}
	h.settings = loadSettings(root)
	h.clis["Claude"] = &cliInfo{path: os.Args[0], version: "9.9.9"}
	h.loadAccounts()
	h.loadConversations()
	go h.flushLoop()
	tv := &testView{t: t, h: h}
	tv.v = h.addView(func(b []byte) error {
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		tv.mu.Lock()
		tv.msgs = append(tv.msgs, m)
		tv.mu.Unlock()
		return nil
	})
	startConvLoops(h)
	t.Cleanup(h.shutdown)
	return h, tv
}

func TestOverloadRetriesAfterDelay(t *testing.T) {
	old := overloadRetryDelay.get()
	overloadRetryDelay.set(200 * time.Millisecond)
	t.Cleanup(func() { overloadRetryDelay.set(old) })
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "過載吧"})
	tv.wait("排定重試的提示", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["noticeKind"] == "overloadRetry" && strings.Contains(x["html"].(string), "後自動重試（第 1 次，最多 3 次）")
	})
	tv.wait("重試的提示（不是使用者訊息）", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Notice" && strings.Contains(x["html"].(string), "API 過載後自動重試（第 1 次）")
	})
	tv.waitAssistant("代理接著做", "接著做完了")
	if tv.find(func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "User" && strings.Contains(x["html"].(string), "系統通知")
	}) != nil {
		t.Fatal("接續訊息不該顯示成使用者訊息")
	}
}

func TestOverloadRetryCancelledByUserSend(t *testing.T) {
	old := overloadRetryDelay.get()
	overloadRetryDelay.set(400 * time.Millisecond)
	t.Cleanup(func() { overloadRetryDelay.set(old) })
	_, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "過載吧"})
	tv.wait("排定重試", func(m map[string]any) bool { x := itemOf(m); return x != nil && x["noticeKind"] == "overloadRetry" })
	tv.waitIdleHeader("失敗")
	tv.sendAndWait(id, "改問別的", "收到：改問別的")
	time.Sleep(600 * time.Millisecond)
	if tv.find(func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && strings.Contains(x["html"].(string), "API 過載後自動重試（第 1 次）")
	}) != nil {
		t.Fatal("使用者自己送出之後不該再重試")
	}
}

func TestQuotaExhaustedWaitsForReset(t *testing.T) {
	oldGrace, oldEvery := quotaGrace.get(), maintenanceEvery.get()
	quotaGrace.set(0)
	maintenanceEvery.set(100 * time.Millisecond)
	t.Cleanup(func() { quotaGrace.set(oldGrace); maintenanceEvery.set(oldEvery) })
	h, tv := newTestHub(t)
	h.mu.Lock()
	h.settings.Values["autoResumeAfterQuota"] = true
	h.mu.Unlock()
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "用完額度"})
	tv.wait("額度用完的提示", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Error" && strings.Contains(x["html"].(string), "Claude 訂閱額度已用完")
	})
	tv.wait("等重置", func(m map[string]any) bool {
		hd := headerOf(m)
		q, _ := hd["quotaWait"].(map[string]any)
		return q != nil && q["until"] != nil
	})
	tv.wait("重置後接著做", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Notice" && strings.Contains(x["html"].(string), "的額度已重置，自動接著做")
	})
	tv.waitAssistant("代理接著做", "接著做完了")
}

func TestInterruptedTurnResumesAfterRestart(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "做到一半", "收到：做到一半")
	h.mu.Lock()
	c := h.convs[id]
	c.save(h)
	root := h.root
	h.mu.Unlock()
	// 模擬上次結束時這一輪還在執行
	writeJSON(filepath.Join(root, "conversations", id, "running.json"), runningRecord{StartedAt: nowMs() - 1000, SeenAt: nowMs(), ClosedByApp: true})
	h2, tv2 := newTestHubAt(t, root)
	tv2.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv2.send(map[string]any{"cmd": "open", "conversationId": id})
	tv2.wait("接著做", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Assistant" && strings.Contains(x["html"].(string), "接著做完了")
	})
	h2.mu.Lock()
	defer h2.mu.Unlock()
	var notice bool
	for _, it := range h2.convs[id].Items {
		if it.NoticeKind == "appUpdate" && strings.Contains(it.HTML, "重新開啟後已請代理從中斷處繼續") {
			notice = true
		}
	}
	if !notice {
		t.Fatal("沒有接續的提示")
	}
	// 這一輪結束（result 在回覆之後才到）時 running.json 刪掉
	h2.mu.Unlock()
	defer h2.mu.Lock()
	marker := filepath.Join(root, "conversations", id, "running.json")
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			return
		}
	}
	t.Fatal("這一輪結束後 running.json 要刪掉")
}

func TestInterruptedTurnTooOldNotResumed(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "很久以前", "收到：很久以前")
	h.mu.Lock()
	h.convs[id].save(h)
	root := h.root
	h.mu.Unlock()
	writeJSON(filepath.Join(root, "conversations", id, "running.json"), runningRecord{StartedAt: nowMs() - 3*3600_000, SeenAt: nowMs() - 2*3600_000})
	h2, _ := newTestHubAt(t, root)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h2.mu.Lock()
		for _, it := range h2.convs[id].Items {
			if strings.Contains(it.HTML, "沒有正常結束") && strings.Contains(it.HTML, "沒有自動接續：中斷超過 1 小時") {
				h2.mu.Unlock()
				return
			}
		}
		h2.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("太久以前中斷的不自動接續，要加提示")
}

func TestResumeNotFoundStartsNewSession(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "第一則", "收到：第一則")
	h.mu.Lock()
	c := h.convs[id]
	h.closeSession(c)
	a := h.account(c.Meta.AccountID)
	transcript := claude.TranscriptPath(a.ConfigDir, c.Meta.SessionID, c.workDir(h))
	h.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	if err := os.Remove(transcript); err != nil {
		t.Fatalf("刪逐字稿：%v", err)
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "第二則"})
	tv.wait("改開新的工作階段", func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Notice" && strings.Contains(x["html"].(string), "已改開新的工作階段")
	})
	tv.waitIdleHeader("這一輪失敗")
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "第三則"})
	tv.waitAssistant("新的工作階段附上前文節錄", "【使用者】第一則")
}

func TestIdleProcessReclaimed(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.sendAndWait(id, "你好", "收到：你好")
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	h.maintain(time.Now().Add(10 * time.Minute))
	if !h.alive(c) {
		t.Fatal("閒置 10 分鐘不該回收")
	}
	h.maintain(time.Now().Add(16 * time.Minute))
	if h.alive(c) {
		t.Fatal("閒置 15 分鐘以上要回收程序")
	}
}
