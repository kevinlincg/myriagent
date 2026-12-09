package agent

import (
	"strings"
	"testing"
)

// 開一個跑著不結束的工具的對話（假 CLI 的「工具」劇本），回傳對話 id
func startToolTurn(t *testing.T, h *Hub, tv *testView) string {
	t.Helper()
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "跑個工具"})
	opsWait(t, "工具在執行", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.convs[id].toolRunning()
	})
	return id
}

func steeredOf(m map[string]any) map[string]any {
	if m["type"] != "composer" {
		return nil
	}
	c, _ := m["composer"].(map[string]any)
	s, _ := c["steered"].(map[string]any)
	return s
}

func TestSteerInsertsIntoRunningTurnAndCancelSteer(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := startToolTurn(t, h, tv)

	// 執行中送出：直接插進這一輪（不進佇列），使用者項目帶 uuid，輸入區多一行「已插入」
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "插入一則"})
	s := steeredOf(tv.wait("composer.steered", func(m map[string]any) bool { return steeredOf(m) != nil }))
	itemID, _ := s["id"].(string)
	if s["text"] != "插入一則" || itemID == "" {
		t.Fatalf("steered 不對：%v", s)
	}
	h.mu.Lock()
	it := h.convs[id].item(itemID)
	queued := len(h.convs[id].queue)
	h.mu.Unlock()
	if it == nil || it.Kind != "User" || it.CliUuid == "" || queued != 0 {
		t.Fatalf("插入的項目：%+v、佇列 %d", it, queued)
	}

	// 取消：CLI 說取消了才移除、文字放回輸入框
	tv.send(map[string]any{"cmd": "cancelSteer", "conversationId": id, "id": itemID})
	back := tv.wait("steerCancelled", func(m map[string]any) bool { return m["type"] == "steerCancelled" })
	if back["text"] != "插入一則" || back["conversationId"] != id {
		t.Fatalf("steerCancelled：%v", back)
	}
	tv.wait("removeItem", func(m map[string]any) bool { return m["type"] == "removeItem" && m["id"] == itemID })
	h.mu.Lock()
	gone := h.convs[id].item(itemID) == nil
	steered := h.convs[id].steered
	turn := h.convs[id].turnUuid
	first := h.convs[id].Items[0].CliUuid
	h.mu.Unlock()
	if !gone || steered != nil {
		t.Fatalf("項目沒移除（%v）或 steered 還在（%v）", gone, steered)
	}
	if turn != first {
		t.Fatalf("取消之後這一輪的訊息要回到開頭那則：%s ≠ %s", turn, first)
	}
	if got := opsControls(log, "cancel_async_message"); len(got) != 1 || got[0]["message_uuid"] != it.CliUuid {
		t.Fatalf("cancel_async_message：%v", got)
	}
	tv.wait("輸入區的 steered 清掉", func(m map[string]any) bool {
		if m["type"] != "composer" {
			return false
		}
		c, _ := m["composer"].(map[string]any)
		_, has := c["steered"]
		return !has
	})
}

func TestCancelSteerRefusedWhenAlreadyRead(t *testing.T) {
	t.Setenv("MYRIAGENT_FAKE_NOCANCEL", "1")
	h, tv, _ := newOpsHub(t)
	id := startToolTurn(t, h, tv)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "插入一則"})
	s := steeredOf(tv.wait("composer.steered", func(m map[string]any) bool { return steeredOf(m) != nil }))
	tv.send(map[string]any{"cmd": "cancelSteer", "conversationId": id, "id": s["id"]})
	tv.wait("讀走了的提示", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "取消不了")
	})
	h.mu.Lock()
	still := h.convs[id].item(s["id"].(string)) != nil
	h.mu.Unlock()
	if !still {
		t.Fatal("CLI 說沒取消到，項目不該移除")
	}
}

func TestCancelSteerNotTriedWithoutRunningTool(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢一點"})
	tv.wait("串流", func(m map[string]any) bool { x := itemOf(m); return x != nil && x["kind"] == "Assistant" })
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "插入一則"})
	s := steeredOf(tv.wait("composer.steered", func(m map[string]any) bool { return steeredOf(m) != nil }))
	tv.send(map[string]any{"cmd": "cancelSteer", "conversationId": id, "id": s["id"]})
	tv.wait("提示", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "取消不了")
	})
	if got := opsControls(log, "cancel_async_message"); len(got) != 0 {
		t.Fatalf("沒有工具在執行時不該試取消：%v", got)
	}
	_ = h
}

func TestCancelSteerWrongItemIgnored(t *testing.T) {
	h, tv, log := newOpsHub(t)
	id := startToolTurn(t, h, tv)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "插入一則"})
	tv.wait("composer.steered", func(m map[string]any) bool { return steeredOf(m) != nil })
	tv.send(map[string]any{"cmd": "cancelSteer", "conversationId": id, "id": "i999"})
	tv.send(map[string]any{"cmd": "ping"}) // 排在後面的指令都處理完了
	if got := opsControls(log, "cancel_async_message"); len(got) != 0 {
		t.Fatalf("別的項目 id 不該取消：%v", got)
	}
}

func TestIsResultForOtherTurn(t *testing.T) {
	others := map[string]bool{"u1": true}
	cases := []struct {
		turn    string
		started bool
		result  string
		want    bool
	}{
		{"u2", false, "u1", true},   // 插入的訊息還沒開始：前一則的 result 不是這一輪的結尾
		{"u2", true, "u1", false},   // 併進同一輪：算這一輪
		{"u2", false, "u2", false},  // 自己的
		{"u2", false, "", false},    // 舊版 CLI 沒有欄位
		{"u2", false, "zzz", false}, // 沒看過的 uuid：寧可提早結束
		{"", false, "u1", false},    // 不明的一輪
	}
	for _, c := range cases {
		if got := isResultForOtherTurn(c.turn, c.started, c.result, others); got != c.want {
			t.Errorf("%+v → %v", c, got)
		}
	}
}
