package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 端到端：同一個測試程序裡跑一個 hub（127.0.0.1、自簽憑證）與一個 agent（假 Claude CLI），
// 走配對（擁有者在「瀏覽器」核准、對照指紋）→ 上傳對話 → 瀏覽器看到即時更新 → 從瀏覽器送訊息、核准、停止，
// 以及本機政策 Off 時遠端指令一律被拒。

type owner struct {
	t      *testing.T
	origin string
	client *http.Client
}

func newOwner(t *testing.T, l *hubserver.Local) *owner {
	ca, err := os.ReadFile(l.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	jar, _ := cookiejar.New(nil)
	return &owner{t: t, origin: l.Origin, client: &http.Client{Jar: jar, Timeout: 20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}}
}

func (o *owner) call(method, path string, body any) (int, map[string]any) {
	o.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, o.origin+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Myriagent-Csrf", "1")
	req.Header.Set("Origin", o.origin)
	resp, err := o.client.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// browser 是一條瀏覽器通道（transport-hub.js 的 Go 版替身）
type browser struct {
	t    *testing.T
	peer *syncproto.Peer
	mu   sync.Mutex
	msgs []map[string]any
}

func (b *browser) HandleCall(context.Context, string, json.RawMessage) (any, error) { return nil, nil }
func (b *browser) HandleMsg(_ context.Context, m string, d json.RawMessage) {
	if m != "Msg" {
		return
	}
	var x map[string]any
	_ = json.Unmarshal(d, &x)
	b.mu.Lock()
	b.msgs = append(b.msgs, x)
	b.mu.Unlock()
}

func (o *owner) browser() *browser {
	o.t.Helper()
	ws, _, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(o.origin, "https")+"/ws/v1/browser",
		&websocket.DialOptions{HTTPClient: o.client, HTTPHeader: http.Header{"Origin": {o.origin}}})
	if err != nil {
		o.t.Fatal(err)
	}
	ws.SetReadLimit(32 << 20)
	b := &browser{t: o.t}
	b.peer = syncproto.NewPeer(ws, b)
	go func() { _ = b.peer.Run(context.Background()) }()
	o.t.Cleanup(func() { b.peer.Close(websocket.StatusNormalClosure, "") })
	return b
}

func (b *browser) cmd(cmd map[string]any) (map[string]any, string) {
	b.t.Helper()
	cid := syncproto.NewULID(time.Now())
	var res map[string]any
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.peer.Call(ctx, "Cmd", map[string]any{"commandId": cid, "cmd": cmd}, &res); err != nil {
		b.t.Fatal(err)
	}
	return res, cid
}

func (b *browser) wait(what string, ok func(map[string]any) bool) map[string]any {
	b.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		for _, m := range b.msgs {
			if ok(m) {
				b.mu.Unlock()
				return m
			}
		}
		b.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	b.t.Fatalf("瀏覽器等不到：%s", what)
	return nil
}

func (b *browser) result(cid string) map[string]any {
	b.t.Helper()
	return b.wait("commandResult "+cid, func(m map[string]any) bool { return m["type"] == "commandResult" && m["commandId"] == cid })
}

func itemHTML(m map[string]any, kind, contains string) bool {
	it := itemOf(m)
	if it == nil {
		return false
	}
	html, _ := it["html"].(string)
	return it["kind"] == kind && strings.Contains(html, contains)
}

// pairAgent：從 agent 的設定頁開始配對，擁有者在瀏覽器對照指紋後核准，等到連上
func pairAgent(t *testing.T, l *hubserver.Local, o *owner, h *Hub, tv *testView) *syncer {
	t.Helper()
	startSyncer(h)
	s := syncerOf(h)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.send(map[string]any{"cmd": "syncPair", "server": l.Origin, "deviceName": "測試機", "ca": l.CAFile})
	var code string
	for i := 0; i < 200 && code == ""; i++ {
		if c := l.PairPending(); len(c) > 0 {
			code = c[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code == "" {
		t.Fatal("伺服器沒有等待核准的配對")
	}
	st, pend := o.call("GET", "/api/v1/pair/pending?code="+code, nil)
	if st != 200 {
		t.Fatalf("pending %d %v", st, pend)
	}
	s.mu.Lock()
	fp := syncproto.Fingerprint(syncproto.SPKI(&s.key.PublicKey))
	s.mu.Unlock()
	if pend["fingerprint"] != fp || pend["deviceName"] != "測試機" {
		t.Fatalf("核准頁的指紋 %v 和這台的 %s 不同", pend["fingerprint"], fp)
	}
	if st, m := o.call("POST", "/api/v1/pair/approve", map[string]any{"userCode": code}); st != 200 {
		t.Fatalf("核准 %d %v", st, m)
	}
	tv.wait("同步上線", func(m map[string]any) bool {
		sy, _ := m["sync"].(map[string]any)
		return m["type"] == "sync" && sy != nil && sy["state"] == "online"
	})
	return s
}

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

// convHas：item 增量或整份 conversation 裡有這段回覆（回覆可能在 open 之前就完成，只出現在快照裡）
func convHas(m map[string]any, text string) bool {
	if itemHTML(m, "Assistant", text) {
		return true
	}
	if m["type"] != "conversation" {
		return false
	}
	items, _ := m["items"].([]any)
	for _, x := range items {
		if it, _ := x.(map[string]any); it != nil && it["kind"] == "Assistant" && strings.Contains(it["html"].(string), text) {
			return true
		}
	}
	return false
}
