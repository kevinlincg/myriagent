package agent

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 電腦端的最後一道：不靠伺服器，自己驗信封、去重、檢查政策。這裡直接把信封交給閘門（不經網路），
// 偽造、竄改、送錯連線、重放的都不能執行。

type remoteFixture struct {
	t    *testing.T
	h    *Hub
	tv   *testView
	s    *syncer
	hub  *ecdsa.PrivateKey
	conn *syncConn
	conv string // 伺服器上的對話 id
	id   string // 本機 id
}

func newRemoteFixture(t *testing.T) *remoteFixture {
	h, tv := newTestHub(t)
	hub, _ := syncproto.GenerateKey()
	s := &syncer{h: h, root: h.root, retry: make(chan struct{}, 1)}
	s.pub.init()
	s.rem.init(s)
	s.cfg = &syncConfig{Server: "https://hub.example.com", DeviceID: "d_0000000000000000000000TEST", HubSpki: syncproto.SPKI(&hub.PublicKey),
		Local: syncLocal{RemoteControlLevel: "Control", NotifyRemoteActions: true}}
	syncers.Store(h, s)
	t.Cleanup(func() { syncers.Delete(h) })
	now := time.Now()
	conn := &syncConn{s: s, nonceS: "NONCE-1", clock: syncproto.ServerClock{ServerTime: now.UnixMilli(), Sent: now, Received: now}}
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.wait("回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：你好") })
	return &remoteFixture{t: t, h: h, tv: tv, s: s, hub: hub, conn: conn, id: id, conv: syncproto.ServerConversationID(s.cfg.DeviceID, id)}
}

func (f *remoteFixture) envelope(key *ecdsa.PrivateKey, cid string, cmd map[string]any, edit func(b *syncproto.EnvelopeBody)) *syncproto.CommandDelivery {
	raw, _ := json.Marshal(cmd)
	now := time.Now().UnixMilli()
	ep := int64(1)
	b := syncproto.EnvelopeBody{Aud: f.s.cfg.Server, CID: cid, Dev: f.s.cfg.DeviceID, Conn: f.conn.nonceS, Conv: &f.conv, Epoch: &ep, Cmd: raw, Tier: 1,
		Created: now, Iat: now, Exp: now + 60000, Issuer: syncproto.Issuer{Kind: "browser", Label: "Chrome・macOS"}}
	if edit != nil {
		edit(&b)
	}
	env, err := syncproto.SignEnvelope(key, b)
	if err != nil {
		f.t.Fatal(err)
	}
	return &syncproto.CommandDelivery{CommandID: cid, Envelope: env}
}

func (f *remoteFixture) userItems(text string) int {
	f.h.mu.Lock()
	defer f.h.mu.Unlock()
	n := 0
	for _, it := range f.h.convs[f.id].Items {
		if it.Kind == "User" && it.Text == text {
			n++
		}
	}
	return n
}

func TestRemoteGateRejectsForgedEnvelopes(t *testing.T) {
	f := newRemoteFixture(t)
	send := func(text string) map[string]any {
		return map[string]any{"cmd": "send", "conversationId": f.conv, "text": text}
	}
	evil, _ := syncproto.GenerateKey()
	cases := []struct {
		name string
		d    *syncproto.CommandDelivery
	}{
		{"別把金鑰簽的", f.envelope(evil, syncproto.NewULID(time.Now()), send("偽造"), nil)},
		{"別條連線的", f.envelope(f.hub, syncproto.NewULID(time.Now()), send("偽造"), func(b *syncproto.EnvelopeBody) { b.Conn = "NONCE-OLD" })},
		{"別台電腦的", f.envelope(f.hub, syncproto.NewULID(time.Now()), send("偽造"), func(b *syncproto.EnvelopeBody) { b.Dev = "d_0000000000000000000000OTHR" })},
		{"別的伺服器的", f.envelope(f.hub, syncproto.NewULID(time.Now()), send("偽造"), func(b *syncproto.EnvelopeBody) { b.Aud = "https://evil.example.com" })},
		{"過期的", f.envelope(f.hub, syncproto.NewULID(time.Now()), send("偽造"), func(b *syncproto.EnvelopeBody) {
			b.Created, b.Iat, b.Exp = b.Created-120000, b.Iat-120000, b.Exp-120000
		})},
		{"不在型錄的", f.envelope(f.hub, syncproto.NewULID(time.Now()), map[string]any{"cmd": "openPath", "conversationId": f.conv, "path": "/"}, nil)},
	}
	for _, c := range cases {
		res, _ := f.s.rem.execute(f.conn, c.d)
		if res.State != "rejected" {
			t.Errorf("%s：應該拒絕，結果 %+v", c.name, res)
		}
	}
	// 竄改簽過的內容
	d := f.envelope(f.hub, syncproto.NewULID(time.Now()), send("原本的"), nil)
	d.Envelope.Body = strings.Replace(d.Envelope.Body, "原本的", "偽造", 1)
	if res, _ := f.s.rem.execute(f.conn, d); res.State != "rejected" {
		t.Error("竄改過的信封要拒絕")
	}
	time.Sleep(200 * time.Millisecond)
	if n := f.userItems("偽造"); n != 0 {
		t.Fatalf("偽造的指令被執行了 %d 次", n)
	}

	// 合格的：執行一次；同一個 cid 重送回上一次的結果、不再執行；同一個 cid 不同內容回 conflict
	cid := syncproto.NewULID(time.Now())
	good := f.envelope(f.hub, cid, send("遠端的"), nil)
	if res, _ := f.s.rem.execute(f.conn, good); res.State != "done" {
		t.Fatalf("合格的被拒：%+v", res)
	}
	if res, _ := f.s.rem.execute(f.conn, good); res.State != "done" {
		t.Fatalf("重送要回上一次的結果：%+v", res)
	}
	if res, _ := f.s.rem.execute(f.conn, f.envelope(f.hub, cid, send("別的內容"), nil)); res.Code != syncproto.CodeConflict {
		t.Fatalf("同一個 cid 不同內容：%+v", res)
	}
	f.tv.wait("遠端的訊息", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：遠端的") })
	if n := f.userItems("遠端的"); n != 1 {
		t.Fatalf("至多執行一次，實際 %d 次", n)
	}

	// 遠端暫停＝Off
	f.s.mu.Lock()
	f.s.cfg.Local.RemotePaused = true
	f.s.mu.Unlock()
	if res, _ := f.s.rem.execute(f.conn, f.envelope(f.hub, syncproto.NewULID(time.Now()), send("暫停中"), nil)); res.Code != syncproto.CodePolicy {
		t.Fatalf("遠端暫停要拒絕：%+v", res)
	}
}

func TestCheckHelloPinsIdentity(t *testing.T) {
	f := newRemoteFixture(t)
	cfg := *f.s.cfg
	nd, ns, obs := syncproto.B64(make([]byte, 32)), syncproto.B64([]byte(strings.Repeat("s", 32))), "OBSERVED"
	resp := func(key *ecdsa.PrivateKey, observed string) *syncproto.HelloResponse {
		return &syncproto.HelloResponse{ServerTime: 5, NonceS: ns, HubIdentitySpki: syncproto.SPKI(&key.PublicKey),
			HubSig: syncproto.Sign(key, syncproto.HubHelloPayload(cfg.DeviceID, nd, ns, observed, 5))}
	}
	if err := f.s.checkHello(&cfg, resp(f.hub, obs), nd, obs); err != nil {
		t.Fatalf("正常的伺服器：%v", err)
	}
	// 中間人：伺服器簽的是它自己看到的 SPKI，和這台看到的不同
	if err := f.s.checkHello(&cfg, resp(f.hub, "REAL"), nd, obs); err == nil {
		t.Fatal("SPKI 不同要拒絕")
	}
	// 換了身分又沒有輪換聲明：停下來請使用者本機確認，不自動改釘
	evil, _ := syncproto.GenerateKey()
	err := f.s.checkHello(&cfg, resp(evil, obs), nd, obs)
	var fatal syncFatal
	if !errors.As(err, &fatal) || f.s.confirm != syncproto.SPKI(&evil.PublicKey) || f.s.cfg.HubSpki != cfg.HubSpki {
		t.Fatalf("新身分要本機確認：%v", err)
	}
	// 有舊身分簽的輪換聲明：自動改釘
	nk, _ := syncproto.GenerateKey()
	r := resp(nk, obs)
	r.Rotation = &syncproto.Rotation{OldSpki: cfg.HubSpki, NewSpki: r.HubIdentitySpki, Sig: syncproto.Sign(f.hub, syncproto.RotationPayload(cfg.HubSpki, r.HubIdentitySpki))}
	if err := f.s.checkHello(&cfg, r, nd, obs); err != nil || f.s.cfg.HubSpki != r.HubIdentitySpki {
		t.Fatalf("輪換要自動改釘：%v", err)
	}
}
