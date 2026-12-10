package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 兩台電腦（A、B）接同一個 hub：A 的桌面對 B 的對話下型錄裡的指令（PeerCmd），B 照舊驗信封、本機政策後執行，結果以 PeerReply 回 A。

type peerRig struct {
	l              *hubserver.Local
	hA, hB         *Hub
	tvA, tvB       *testView
	sA, sB         *syncer
	devA, devB     string
	convB, serverB string // B 的本機對話 id、它在伺服器上的 id
	serverA        string // A 自己的對話在伺服器上的 id（要有，自己的對話才會被伺服器認得而走到自己對象的檢查）
}

func peerSetup(t *testing.T) *peerRig {
	t.Helper()
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	o := newOwner(t, l)
	loginOwner(t, o)
	r := &peerRig{l: l}
	var tvs [2]*testView
	var ss [2]*syncer
	var hs [2]*Hub
	for i := range ss {
		hs[i], tvs[i] = newTestHub(t)
		ss[i] = pairAgent(t, l, o, hs[i], tvs[i])
		s := ss[i]
		t.Cleanup(s.stopConnection)
	}
	r.hA, r.hB, r.tvA, r.tvB, r.sA, r.sB = hs[0], hs[1], tvs[0], tvs[1], ss[0], ss[1]
	r.devA, r.devB = r.sA.cfg.DeviceID, r.sB.cfg.DeviceID
	// A 改名，檢查信封標籤
	b := o.browser()
	b.cmd(map[string]any{"cmd": "ready", "mode": "main"})
	b.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	if res, _ := b.cmd(map[string]any{"cmd": "deviceRename", "deviceId": r.devA, "name": "桌機A"}); res["accepted"] != true {
		t.Fatalf("改名 %v", res)
	}
	r.convB = r.tvB.newDraft()
	r.tvB.send(map[string]any{"cmd": "send", "conversationId": r.convB, "text": "你好"})
	r.tvB.wait("B 本機回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：你好") })
	r.serverB = syncproto.ServerConversationID(r.devB, r.convB)
	convA := r.tvA.newDraft()
	r.tvA.send(map[string]any{"cmd": "send", "conversationId": convA, "text": "你好"})
	r.tvA.wait("A 本機回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：你好") })
	r.serverA = syncproto.ServerConversationID(r.devA, convA)
	// 等伺服器有這兩個對話
	deadline := time.Now().Add(15 * time.Second)
	for !(peerHubHasConv(b, r.serverB) && peerHubHasConv(b, r.serverA)) {
		if time.Now().After(deadline) {
			t.Fatal("伺服器沒有兩台的對話")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return r
}

func peerHubHasConv(b *browser, sid string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range b.msgs {
		items, _ := m["items"].([]any)
		if m["type"] == "init" || m["type"] == "conversations" {
			if x, ok := m["conversations"].([]any); ok {
				items = x
			}
		}
		for _, x := range items {
			if c, _ := x.(map[string]any); c["id"] == sid {
				return true
			}
		}
	}
	return false
}

func (r *peerRig) setPolicy(tv *testView, level string) {
	tv.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": level})
	time.Sleep(150 * time.Millisecond)
}

// peer 從 A 的檢視送一個帶 commandId 的指令，等它的 commandResult
func (r *peerRig) peer(cmd map[string]any) (map[string]any, string) {
	cid := syncproto.NewULID(time.Now())
	m := map[string]any{"commandId": cid}
	for k, v := range cmd {
		m[k] = v
	}
	r.tvA.send(m)
	return r.tvA.wait("commandResult "+cid, func(x map[string]any) bool { return x["type"] == "commandResult" && x["commandId"] == cid }), cid
}

func (r *peerRig) titleB() string {
	r.hB.mu.Lock()
	defer r.hB.mu.Unlock()
	return r.hB.convs[r.convB].Meta.Title
}

func TestPeerEndToEnd(t *testing.T) {
	r := peerSetup(t)
	if r.sA.statusView()["peer"] != true || r.sB.statusView()["peer"] != true {
		t.Fatal("支援 peer1 的已連線桌面要回報 sync.peer；hub 操作開關另由 disabled 結果強制")
	}
	rename := func(title string) (map[string]any, string) {
		return r.peer(map[string]any{"cmd": "rename", "conversationId": r.serverB, "title": title})
	}

	// 1. 伺服器預設關閉：disabled，A 看到被拒的結果與 toast，B 什麼都沒做
	var direct syncproto.PeerCmdResult
	r.sA.mu.Lock()
	conn := r.sA.conn
	r.sA.mu.Unlock()
	cid0 := syncproto.NewULID(time.Now())
	if err := conn.peer.Call(context.Background(), syncproto.MPeerCmd, syncproto.PeerCmd{CommandID: cid0,
		Cmd: map[string]any{"cmd": "rename", "conversationId": r.serverB, "title": "X"}}, &direct); err != nil {
		t.Fatal(err)
	}
	if direct.Accepted || direct.Error != "disabled" || direct.CommandID != cid0 {
		t.Fatalf("預設要 disabled：%+v", direct)
	}
	if res, _ := rename("不該改"); res["state"] != "rejected" || res["code"] != "disabled" || !strings.Contains(res["message"].(string), "沒有開放") {
		t.Fatalf("關閉時的結果：%v", res)
	}
	r.tvA.wait("toast", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "沒有開放")
	})
	if r.titleB() == "不該改" {
		t.Fatal("關閉時 B 不該被改")
	}

	// 2. 開啟、B 政策 Off：B 拒絕 policy（遠端政策照舊有效）
	r.l.SetPeerControl(true)
	if res, _ := rename("不該改"); res["state"] != "rejected" || res["code"] != "policy" {
		t.Fatalf("B 的政策 Off 應該 policy：%v", res)
	}
	r.setPolicy(r.tvB, "View")
	if res, _ := rename("不該改"); res["code"] != "policy" {
		t.Fatalf("B 的政策 View 應該 policy：%v", res)
	}

	// 3. B 政策 Control：B 執行，A 收到 done
	r.setPolicy(r.tvB, "Control")
	res, _ := rename("A 改的名字")
	if res["state"] != "done" {
		t.Fatalf("遠端 rename：%v", res)
	}
	if got := r.titleB(); got != "A 改的名字" {
		t.Fatalf("B 的標題 %q", got)
	}
	// 信封的發起者是 A（kind device、標籤是 A 的名字）
	b, _ := os.ReadFile(filepath.Join(syncDir(r.hB.root), "remote-audit.log"))
	if !strings.Contains(string(b), `"issuer":"桌機A"`) || !strings.Contains(string(b), `"issuerKind":"device"`) {
		t.Fatalf("B 的稽核紀錄沒有裝置發起者：%s", b)
	}

	// 4. 自己的對話（A 自己的對話在伺服器上的 id）：伺服器拒絕 invalid
	own := r.serverA
	if res, _ := r.peer(map[string]any{"cmd": "rename", "conversationId": own, "title": "自己"}); res["state"] != "rejected" || res["code"] != "invalid" {
		t.Fatalf("自己的對話應該 invalid：%v", res)
	}

	// 5. 速率：連送超過突發量，伺服器回 rate_limited
	limited := 0
	for i := 0; i < 70; i++ {
		var rr syncproto.PeerCmdResult
		if err := conn.peer.Call(context.Background(), syncproto.MPeerCmd, syncproto.PeerCmd{CommandID: syncproto.NewULID(time.Now()),
			Cmd: map[string]any{"cmd": "stop", "conversationId": own}}, &rr); err != nil {
			t.Fatal(err)
		}
		if rr.Error == "rate_limited" {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("連送 70 次沒有被限速")
	}

	// 6. 回覆只送給發起的 A：A、B 都沒有收到不屬於自己的 PeerReply
	if n := peerOf(r.hB).stray.Load(); n != 0 {
		t.Fatalf("B 收到 %d 則不是它發起的 PeerReply（送錯連線）", n)
	}
	if n := peerOf(r.hA).stray.Load(); n != 0 {
		t.Fatalf("A 收到 %d 則沒有在等的 PeerReply", n)
	}
}

// 帶 commandId 的本機指令（對象是這台）不走 PeerCmd；沒帶 commandId 的別台指令照舊（不攔截）
func TestPeerInterceptScope(t *testing.T) {
	h, tv := newTestHub(t)
	_ = tv
	startSyncer(h)
	s := syncerOf(h)
	s.mu.Lock()
	s.cfg = &syncConfig{DeviceID: "d_OWN"}
	s.mu.Unlock()
	cid := syncproto.NewULID(time.Now())
	foreign := strings.Repeat("a", 32)
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := peerForwardable(h, "d_OWN", map[string]any{"cmd": "stop", "conversationId": foreign, "commandId": cid}); !ok {
		t.Fatal("別台的對話要轉")
	}
	if _, ok := peerForwardable(h, "d_OWN", map[string]any{"cmd": "stop", "conversationId": foreign}); ok {
		t.Fatal("沒有 commandId 不轉")
	}
	if _, ok := peerForwardable(h, "", map[string]any{"cmd": "stop", "conversationId": foreign, "commandId": cid}); ok {
		t.Fatal("沒配對不轉")
	}
	h.convs[foreign] = &Conv{}
	if _, ok := peerForwardable(h, "d_OWN", map[string]any{"cmd": "stop", "conversationId": foreign, "commandId": cid}); ok {
		t.Fatal("這台自己的對話不轉")
	}
	syncproto.RegisterCommand("peerLocalTest", syncproto.DeviceCommandSpec("deviceId"))
	if _, ok := peerForwardable(h, "d_OWN", map[string]any{"cmd": "peerLocalTest", "deviceId": "d_OWN", "commandId": cid}); ok {
		t.Fatal("deviceId 是這台不轉")
	}
	if _, ok := peerForwardable(h, "d_OWN", map[string]any{"cmd": "peerLocalTest", "deviceId": "d_OTHER", "commandId": cid}); !ok {
		t.Fatal("deviceId 是別台要轉")
	}
	if _, ok := peerForwardable(h, "d_OWN", map[string]any{"cmd": "conversationCreate", "deviceId": "d_OTHER", "commandId": cid}); ok {
		t.Fatal("conversationCreate 不在範圍")
	}
}

// device 發起者只在這條連線協商出 peer1 才能接受；不能只看程式本身支援。
func TestPeerIssuerRequiresNegotiation(t *testing.T) {
	f := newRemoteFixture(t)
	cmd := map[string]any{"cmd": "rename", "conversationId": f.conv, "title": "另一台改名"}
	makeDelivery := func() *syncproto.CommandDelivery {
		return f.envelope(f.hub, syncproto.NewULID(time.Now()), cmd, func(b *syncproto.EnvelopeBody) {
			b.Issuer = syncproto.Issuer{Kind: syncproto.IssuerDevice, Label: "另一台"}
		})
	}
	if res, _ := f.s.rem.execute(f.conn, makeDelivery()); res.State != "rejected" {
		t.Fatalf("沒有協商 peer1 卻接受 device：%+v", res)
	}
	f.conn.features = map[string]bool{syncproto.FeaturePeer: true}
	if res, _ := f.s.rem.execute(f.conn, makeDelivery()); res.State != "done" {
		t.Fatalf("協商 peer1 後應該接受：%+v", res)
	}
}

func TestPeerTransportNotSent(t *testing.T) {
	for _, oldHub := range []bool{false, true} {
		t.Run(map[bool]string{false: "沒有連線", true: "沒有協商peer1"}[oldHub], func(t *testing.T) {
			h, tv := newTestHub(t)
			s := &syncer{h: h}
			if oldHub {
				// 沒有 peer 也不會呼叫網路：不支援功能時必須先攔住。
				s.conn = &syncConn{}
			}
			cid := syncproto.NewULID(time.Now())
			st := peerOf(h)
			st.m[cid] = &peerPending{view: tv.v, cmd: "rename", at: time.Now()}
			s.submitPeer(tv.v, cid, map[string]any{"cmd": "rename"})
			res := tv.wait("沒有送出的結果", func(m map[string]any) bool { return m["type"] == "commandResult" && m["commandId"] == cid })
			if res["code"] != "not_sent" || res["origin"] != "transport" || res["state"] != "rejected" {
				t.Fatalf("不合協定的合成結果：%v", res)
			}
		})
	}
}

// 網頁以 sync.peer 決定互控能不能送，必須跟著目前連線的協商結果。
func TestPeerStatusFollowsConnection(t *testing.T) {
	s := &syncer{cfg: &syncConfig{}}
	s.pub.init()
	for _, tt := range []struct {
		conn *syncConn
		want bool
	}{
		{nil, false}, {&syncConn{}, false}, {&syncConn{features: map[string]bool{syncproto.FeaturePeer: true}}, true}, {nil, false},
	} {
		s.conn = tt.conn
		if got := s.statusView()["peer"]; got != tt.want {
			t.Fatalf("peer=%v，要 %v", got, tt.want)
		}
	}
}
