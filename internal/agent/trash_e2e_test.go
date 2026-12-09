package agent

import (
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 同步政策端到端（行程內的中樞）：localOnly 的對話絕不到中樞（連標題都沒有）、metadata 的只有標題與標頭、沒有項目
func TestSyncPolicyEndToEnd(t *testing.T) {
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	o := newOwner(t, l)
	loginOwner(t, o)

	h, tv := newTestHub(t)
	// 配對之前先有三個對話、設好政策（對話要送過訊息才不是草稿）
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	mk := func(text string) string {
		id := tv.draftFor("", "pane-"+text)
		tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": text})
		tv.wait("回覆 "+text, func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到："+text) })
		return id
	}
	full, meta, local := mk("全部同步"), mk("只同步標題"), mk("只在本機")
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": meta, "policy": "metadata"})
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": local, "policy": "localOnly"})

	s := pairAgent(t, l, o, h, tv)
	defer s.stopConnection()
	s.mu.Lock()
	dev := s.cfg.DeviceID
	s.mu.Unlock()
	sFull, sMeta, sLocal := syncproto.ServerConversationID(dev, full), syncproto.ServerConversationID(dev, meta), syncproto.ServerConversationID(dev, local)

	b := o.browser()
	b.cmd(map[string]any{"cmd": "ready", "mode": "main"})
	init := b.wait("init", func(m map[string]any) bool {
		got := map[string]bool{}
		items, _ := m["items"].([]any)
		if m["type"] == "init" {
			items, _ = m["conversations"].([]any)
		}
		for _, x := range items {
			c, _ := x.(map[string]any)
			got[c["id"].(string)] = true
		}
		return got[sFull] && got[sMeta]
	})
	list, _ := init["items"].([]any)
	if init["type"] == "init" {
		list, _ = init["conversations"].([]any)
	}
	for _, x := range list {
		if c := x.(map[string]any); c["id"] == sLocal || c["title"] == "只在本機" {
			t.Fatalf("localOnly 的對話出現在中樞：%v", c)
		}
	}

	snapItems := func(sid string) []any {
		b.cmd(map[string]any{"cmd": "open", "conversationId": sid})
		snap := b.wait("對話內容 "+sid, func(m map[string]any) bool { return m["type"] == "conversation" && m["conversationId"] == sid })
		items, _ := snap["items"].([]any)
		return items
	}
	if len(snapItems(sFull)) == 0 {
		t.Fatal("full 的對話要有項目")
	}
	if n := len(snapItems(sMeta)); n != 0 {
		t.Fatalf("metadata 的對話不該有項目：%d", n)
	}

	// 之後的新訊息：full 的即時送到、metadata 的不送項目
	tv.send(map[string]any{"cmd": "send", "conversationId": meta, "text": "metadata 新訊息"})
	tv.send(map[string]any{"cmd": "send", "conversationId": local, "text": "本機新訊息"})
	tv.send(map[string]any{"cmd": "send", "conversationId": full, "text": "full 新訊息"})
	b.wait("full 的即時回覆", func(m map[string]any) bool {
		return m["conversationId"] == sFull && itemHTML(m, "Assistant", "收到：full 新訊息")
	})
	tv.wait("本機回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：本機新訊息") })
	time.Sleep(300 * time.Millisecond)
	b.mu.Lock()
	for _, m := range b.msgs {
		if m["conversationId"] == sMeta && itemOf(m) != nil {
			t.Fatalf("metadata 的項目送到了中樞：%v", m)
		}
		if m["conversationId"] == sLocal {
			t.Fatalf("localOnly 的訊息送到了中樞：%v", m)
		}
	}
	b.mu.Unlock()
	if n := len(snapItems(sMeta)); n != 0 {
		t.Fatalf("metadata 的對話重新開啟仍不該有項目：%d", n)
	}

	// metadata 改回 full：之前沒送過的項目補送
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": meta, "policy": "full"})
	b.wait("補送項目", func(m map[string]any) bool { return m["conversationId"] == sMeta && itemOf(m) != nil })
}
