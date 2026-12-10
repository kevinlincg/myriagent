package agent

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"strings"
	"testing"
)

func TestParallelTaskBrowserEndToEndKeepsOriginalRunning(t *testing.T) {
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	o := newOwner(t, l)
	loginOwner(t, o)
	h, tv, log := newCodexTestHub(t)
	s := pairAgent(t, l, o, h, tv)
	defer s.stopConnection()
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢完成主線"})
	tv.wait("主線處理中", hasItem("Assistant", "慢慢來"))
	s.mu.Lock()
	device := s.cfg.DeviceID
	s.mu.Unlock()
	sid := syncproto.ServerConversationID(device, id)
	b := o.browser()
	defer b.peer.Close(1000, "")
	b.cmd(map[string]any{"cmd": "ready", "mode": "main"})
	init := b.wait("網頁支線能力", func(m map[string]any) bool { return m["type"] == "init" })
	if init["parallelTasks"] != true {
		t.Fatal("伺服器未宣告支線能力")
	}
	b.wait("主線上傳", func(m map[string]any) bool {
		items, _ := m["items"].([]any)
		if m["type"] == "init" {
			items, _ = m["conversations"].([]any)
		}
		for _, x := range items {
			c, _ := x.(map[string]any)
			if c["id"] == sid {
				return true
			}
		}
		return false
	})
	b.cmd(map[string]any{"cmd": "open", "conversationId": sid})
	snap := b.wait("主線內容", func(m map[string]any) bool { return m["type"] == "conversation" && m["conversationId"] == sid })
	if header, _ := snap["header"].(map[string]any); header["parallelTasks"] != true {
		t.Fatal("來源電腦未宣告支線能力")
	}
	// Off 政策不能借支線開新CLI。
	_, cid := b.cmd(map[string]any{"cmd": "parallelTask", "conversationId": sid, "text": "獨立整理目前狀況"})
	if result := b.result(cid); result["state"] != "rejected" || result["code"] != "policy" {
		t.Fatalf("Off應拒絕：%v", result)
	}
	tv.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": "Control"})
	waitCond(t, h, "允許遠端輸入", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.localLocked().RemoteControlLevel == "Control" })
	_, cid = b.cmd(map[string]any{"cmd": "parallelTask", "conversationId": sid, "text": "獨立整理目前狀況"})
	if result := b.result(cid); result["state"] != "done" {
		t.Fatalf("建立支線失敗：%v", result)
	}
	ack := b.wait("支線ACK", func(m map[string]any) bool { return m["type"] == "parallelTaskCreated" && m["conversationId"] == sid })
	childSID, _ := ack["childConversationId"].(string)
	if !syncproto.IsConversationID(childSID) || childSID == sid {
		t.Fatalf("子ID未正確重寫：%v", ack)
	}
	b.wait("子對話清單發布", func(m map[string]any) bool {
		items, _ := m["items"].([]any)
		for _, x := range items {
			c, _ := x.(map[string]any)
			if c["id"] == childSID {
				return true
			}
		}
		return false
	})
	b.cmd(map[string]any{"cmd": "open", "conversationId": childSID})
	b.wait("子對話獨立回答", func(m map[string]any) bool {
		return m["conversationId"] == childSID && convHas(m, "獨立整理目前狀況")
	})
	b.wait("來源完成通知", func(m map[string]any) bool {
		raw, _ := json.Marshal(m)
		return m["conversationId"] == sid && strings.Contains(string(raw), "支線任務已完成") && strings.Contains(string(raw), childSID)
	})
	h.mu.Lock()
	running := h.convs[id].running
	count := len(h.convs)
	h.mu.Unlock()
	if !running || count != 2 {
		t.Fatalf("來源必須繼續執行，對話數=%d", count)
	}
	if len(codexCalls(t, log, "turn/steer")) != 0 || len(codexCalls(t, log, "turn/interrupt")) != 0 {
		t.Fatal("網頁開支線不得引導或停止主線")
	}
}
