package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCodexSteerAcknowledgementAfterClearDoesNotWriteOldMessage(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "steer-ack")
	t.Setenv("MYRIAGENT_FAKE_CODEX_STEER_ACK_GATE", gate)
	h, tv, _ := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢執行"})
	opsWait(t, "Codex 輪次開始", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		p := codexOf(h.convs[id])
		return p != nil && p.turnID != ""
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "舊脈絡的引導文字", "sendMode": "steer"})
	}()
	opsWait(t, "引導已接受、回覆尚未送達", func() bool { _, e := os.Stat(gate + ".ready"); return e == nil })
	tv.waitIdle(id)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/clear"})
	h.mu.Lock()
	c := h.convs[id]
	if c.proc != nil || c.Meta.SessionID != "" {
		t.Error("清除未實際換掉session")
	}
	h.mu.Unlock()
	if e := os.WriteFile(gate+".release", []byte("reply"), 0600); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RPC未結束")
	}
	tv.wait("先前脈絡已接受", func(m map[string]any) bool {
		return m["type"] == "sendAccepted" && m["text"] == "舊脈絡的引導文字"
	})
	tv.mu.Lock()
	for _, m := range tv.msgs {
		if m["type"] == "sendRejected" && m["text"] == "舊脈絡的引導文字" {
			t.Error("已接受不能回報未送出")
		}
	}
	tv.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(c.queue) != 0 {
		t.Error("已接受不能再排隊")
	}
	for _, it := range c.Items {
		if it.Kind == "User" && it.Text == "舊脈絡的引導文字" {
			t.Fatal("清除並換掉session後，延遲成功回覆把舊引導寫進新脈絡")
		}
	}
}
