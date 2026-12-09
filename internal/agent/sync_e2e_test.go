package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func loginOwner(t *testing.T, o *owner) {
	if st, m := o.call("POST", "/api/v1/auth/login", map[string]any{"userName": "admin", "password": "changeme2026"}); st != 200 || m["defaultPassword"] != true {
		t.Fatalf("登入 %d %v", st, m)
	}
	// 預設密碼不能核准配對
	if st, m := o.call("POST", "/api/v1/pair/approve", map[string]any{"userCode": "BBBB-BBBB"}); st != 403 || m["error"] != "password_change_required" {
		t.Fatalf("預設密碼應該不能核准：%d %v", st, m)
	}
	if st, m := o.call("POST", "/api/v1/auth/password", map[string]any{"currentPassword": "changeme2026", "newPassword": "correct horse battery"}); st != 200 {
		t.Fatalf("改密碼 %d %v", st, m)
	}
}

func TestSyncEndToEnd(t *testing.T) {
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	o := newOwner(t, l)
	loginOwner(t, o)

	h, tv := newTestHub(t)
	s := pairAgent(t, l, o, h, tv)
	defer s.stopConnection()

	// 這台先有一個對話
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.wait("本機回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：你好") })
	s.mu.Lock()
	dev := s.cfg.DeviceID
	s.mu.Unlock()
	sid := syncproto.ServerConversationID(dev, id)

	b := o.browser()
	if res, _ := b.cmd(map[string]any{"cmd": "ready", "mode": "main"}); res["accepted"] != true {
		t.Fatalf("ready %v", res)
	}
	b.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	b.wait("清單有這個對話", func(m map[string]any) bool {
		items, _ := m["items"].([]any)
		if m["type"] == "init" {
			items, _ = m["conversations"].([]any)
		}
		for _, x := range items {
			if c, _ := x.(map[string]any); c["id"] == sid && c["deviceOnline"] == true && c["title"] == "你好" {
				return true
			}
		}
		return false
	})
	b.cmd(map[string]any{"cmd": "open", "conversationId": sid})
	snap := b.wait("對話內容", func(m map[string]any) bool { return m["type"] == "conversation" && m["conversationId"] == sid })
	items, _ := snap["items"].([]any)
	found := false
	for _, x := range items {
		if it, _ := x.(map[string]any); strings.Contains(it["html"].(string), "收到：你好") {
			found = true
		}
		if it, _ := x.(map[string]any); it["text"] != nil || it["requestId"] != nil {
			t.Fatalf("只在宿主的欄位上傳了：%v", it)
		}
	}
	if !found {
		t.Fatalf("伺服器上的對話沒有回覆：%v", items)
	}

	// 本機政策預設 Off：遠端指令一律被拒
	_, cid := b.cmd(map[string]any{"cmd": "send", "conversationId": sid, "text": "遠端"})
	if r := b.result(cid); r["state"] != "rejected" || r["code"] != "policy" {
		t.Fatalf("政策 Off 應該拒絕：%v", r)
	}
	tv.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": "View"})
	time.Sleep(100 * time.Millisecond)
	_, cid = b.cmd(map[string]any{"cmd": "send", "conversationId": sid, "text": "遠端"})
	if r := b.result(cid); r["state"] != "rejected" || r["code"] != "policy" {
		t.Fatalf("政策 View 應該拒絕：%v", r)
	}
	tv.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": "Control"})
	time.Sleep(100 * time.Millisecond)

	// 從瀏覽器送訊息：電腦執行、結果 done、回覆即時推到瀏覽器
	_, cid = b.cmd(map[string]any{"cmd": "send", "conversationId": sid, "text": "從網頁來的"})
	if r := b.result(cid); r["state"] != "done" {
		t.Fatalf("遠端 send：%v", r)
	}
	b.wait("即時回覆", func(m map[string]any) bool {
		return m["conversationId"] == sid && itemHTML(m, "Assistant", "收到：從網頁來的")
	})
	tv.wait("本機也看到", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：從網頁來的") })

	// 核准卡：瀏覽器帶 requestDigest 核准；摘要不對回 stale
	_, cid = b.cmd(map[string]any{"cmd": "send", "conversationId": sid, "text": "跑個工具"})
	b.result(cid)
	card := b.wait("核准卡", func(m map[string]any) bool {
		it := itemOf(m)
		return m["conversationId"] == sid && it != nil && it["kind"] == "Approval" && it["status"] == "Waiting" && it["requestDigest"] != nil
	})
	it := itemOf(card)
	_, cid = b.cmd(map[string]any{"cmd": "approve", "conversationId": sid, "itemId": it["id"], "choice": "allow", "requestDigest": "rd1:" + strings.Repeat("0", 64)})
	if r := b.result(cid); r["code"] != "stale" {
		t.Fatalf("摘要不對應該 stale：%v", r)
	}
	_, cid = b.cmd(map[string]any{"cmd": "approve", "conversationId": sid, "itemId": it["id"], "choice": "allow", "requestDigest": it["requestDigest"]})
	if r := b.result(cid); r["state"] != "done" {
		t.Fatalf("核准：%v", r)
	}
	b.wait("工具跑完", func(m map[string]any) bool {
		return m["conversationId"] == sid && itemHTML(m, "Assistant", "指令跑完了")
	})

	// 從瀏覽器停止執行中的一輪
	_, cid = b.cmd(map[string]any{"cmd": "send", "conversationId": sid, "text": "慢一點"})
	b.result(cid)
	b.wait("執行中", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "header" && m["conversationId"] == sid && hd["running"] == true
	})
	_, cid = b.cmd(map[string]any{"cmd": "stop", "conversationId": sid})
	if r := b.result(cid); r["state"] != "done" {
		t.Fatalf("遠端停止：%v", r)
	}
	stopped := false
	for i := 0; i < 500 && !stopped; i++ {
		h.mu.Lock()
		stopped = !h.convs[id].running
		h.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	if !stopped {
		t.Fatal("遠端停止之後本機還在執行")
	}

	// 從瀏覽器開新對話（伺服器草稿 → 第一次送出時在電腦建立）
	var acct string
	init := b.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	for _, a := range init["accounts"].([]any) {
		if am := a.(map[string]any); am["provider"] == "Claude" {
			acct = am["id"].(string)
		}
	}
	b.cmd(map[string]any{"cmd": "newConversation", "accountId": acct, "paneId": "p9"})
	draft := b.wait("草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "p9" })
	did := draft["conversationId"].(string)
	_, cid = b.cmd(map[string]any{"cmd": "send", "conversationId": did, "text": "新的對話"})
	if r := b.result(cid); r["state"] != "done" {
		t.Fatalf("遠端建立對話：%v", r)
	}
	closed := b.wait("草稿換成正式對話", func(m map[string]any) bool { return m["type"] == "conversationClosed" && m["conversationId"] == did })
	newID, _ := closed["replacedBy"].(string)
	if !syncproto.IsConversationID(newID) {
		t.Fatalf("replacedBy 不對：%v", closed)
	}
	b.cmd(map[string]any{"cmd": "open", "conversationId": newID})
	b.wait("新對話的回覆", func(m map[string]any) bool {
		return m["conversationId"] == newID && convHas(m, "收到：新的對話")
	})

	// 對帳：伺服器手上每個對話的摘要都要等於這台算的（不然每次重連都會整份重送）
	time.Sleep(1500 * time.Millisecond)
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	var man syncproto.ManifestResponse
	if err := conn.peer.Call(context.Background(), syncproto.MManifest, struct{}{}, &man); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	for cid, c := range h.convs {
		if c.Meta.IsDraft {
			continue
		}
		hb, cb := syncWireMeta(h, c)
		refs := []syncproto.ItemRef{}
		for _, it := range c.Items {
			refs = append(refs, syncproto.ItemRef{ID: it.ID, Hash: syncproto.HashBytes(syncWireItem(it))})
		}
		if got := syncproto.ConvDigest(syncproto.MetaHash(hb, cb), refs); got != man.Conversations[cid] {
			t.Errorf("對話 %s 的摘要和伺服器的不同", cid)
		}
	}
	h.mu.Unlock()

	// 撤銷之後電腦停止同步
	if st, m := o.call("POST", "/api/v1/devices/"+dev+"/revoke", map[string]any{"reason": "retired"}); st != 200 {
		t.Fatalf("撤銷 %d %v", st, m)
	}
	tv.wait("同步停止", func(m map[string]any) bool {
		sy, _ := m["sync"].(map[string]any)
		return m["type"] == "sync" && sy != nil && sy["state"] == "stopped"
	})
}
