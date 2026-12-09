package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 每個擴充點各一個測試：登記的處理函式真的會被呼叫。測試結束把登記表還原。

func TestRegisterSyncMsgDispatched(t *testing.T) {
	saved := syncMsgHandlers
	syncMsgHandlers = map[string]func(*syncer, *syncConn, json.RawMessage){}
	t.Cleanup(func() { syncMsgHandlers = saved })
	var got string
	registerSyncMsg("W2Msg", func(s *syncer, conn *syncConn, data json.RawMessage) { got = string(data) })
	c := &syncConn{s: &syncer{}}
	c.HandleMsg(context.Background(), "W2Msg", json.RawMessage(`{"a":1}`))
	if got != `{"a":1}` {
		t.Fatalf("登記的 msg 處理函式沒被呼叫：%q", got)
	}
	c.HandleMsg(context.Background(), "沒登記的", nil) // 不能 panic
}

func TestRegisterWireItemHookAndPublishFilter(t *testing.T) {
	sw, sf := wireItemHooks, publishFilters
	wireItemHooks, publishFilters = nil, nil
	t.Cleanup(func() { wireItemHooks, publishFilters = sw, sf })
	registerWireItemHook(func(s *syncer, c *Conv, m map[string]any) { m["w2"] = true })
	var m map[string]any
	_ = json.Unmarshal(syncWireItem(&Item{ID: "i1", Kind: "User"}), &m)
	if m["w2"] != true {
		t.Fatalf("項目改寫沒生效：%v", m)
	}

	h, _ := newTestHub(t)
	c := &Conv{Meta: ConvMeta{ID: "c1", Title: "t"}}
	h.convs["c1"] = c
	if n := len(syncSummaries(h)); n != 1 {
		t.Fatalf("沒有過濾器時要有 1 個：%d", n)
	}
	registerPublishFilter(func(h *Hub, c *Conv) (bool, bool) { return false, false })
	if n := len(syncSummaries(h)); n != 0 {
		t.Fatalf("過濾器說不送，清單要空：%d", n)
	}
	if send, meta := syncPublishPolicy(h, c); send || meta {
		t.Fatalf("政策 %v %v", send, meta)
	}
	publishFilters = nil
	registerPublishFilter(func(h *Hub, c *Conv) (bool, bool) { return true, true })
	if send, meta := syncPublishPolicy(h, c); !send || !meta {
		t.Fatalf("只送中繼資料的政策 %v %v", send, meta)
	}
}

func TestSyncLogicalIDOf(t *testing.T) {
	if syncLogicalIDOf(nil, "a") != "" || syncLogicalIDOf(&syncer{}, "a") != "" {
		t.Fatal("沒配對要回空字串")
	}
	dev := syncproto.NewDeviceID()
	s := &syncer{cfg: &syncConfig{DeviceID: dev}}
	if got := syncLogicalIDOf(s, "acc"); got != syncproto.LogicalAccountID(dev, "acc") {
		t.Fatalf("邏輯帳戶 id %q", got)
	}
}

func TestRegisterDeleteHookAndInterceptor(t *testing.T) {
	sd, si := deleteHooks, commandInterceptors
	deleteHooks, commandInterceptors = nil, nil
	t.Cleanup(func() { deleteHooks, commandInterceptors = sd, si })
	h, tv := newTestHub(t)
	id := tv.newDraft()
	_ = id
	var deleted, intercepted int
	registerDeleteHook(func(h *Hub, c *Conv) bool { deleted++; return true })
	registerCommandInterceptor(func(h *Hub, v *View, msg map[string]any) bool {
		if msg["cmd"] == "w2Intercepted" {
			intercepted++
			return true
		}
		return false
	})
	h.handle(tv.v, map[string]any{"cmd": "w2Intercepted"})
	if intercepted != 1 {
		t.Fatalf("攔截器沒被呼叫：%d", intercepted)
	}
	c := &Conv{Meta: ConvMeta{ID: "cdel"}}
	h.mu.Lock()
	h.convs["cdel"] = c
	h.deleteConversation(c)
	h.mu.Unlock()
	if deleted != 1 {
		t.Fatalf("刪除 hook 沒被呼叫：%d", deleted)
	}
}

func TestRegisterSyncOnlineAndRemoteExec(t *testing.T) {
	sr, so := remoteExecs, syncOnlineHooks
	remoteExecs, syncOnlineHooks = map[string]*remoteExec{}, nil
	t.Cleanup(func() { remoteExecs, syncOnlineHooks = sr, so })
	online := make(chan struct{}, 4)
	registerSyncOnline(func(ctx context.Context, s *syncer, conn *syncConn) error {
		online <- struct{}{}
		return nil
	})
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
	select {
	case <-online:
	case <-time.After(10 * time.Second):
		t.Fatal("連上之後沒呼叫登記的初始上傳")
	}

	// 遠端執行：用測試自己的金鑰當「伺服器」簽信封，直接餵給 execute
	hubKey, _ := syncproto.GenerateKey()
	s.mu.Lock()
	s.cfg.HubSpki = syncproto.SPKI(&hubKey.PublicKey)
	s.cfg.Local.RemoteControlLevel, s.cfg.Local.AllowRemoteFullAccess = "Control", true
	cfg := *s.cfg
	s.mu.Unlock()
	syncproto.RegisterCommand("w2Exec", syncproto.DeviceCommandSpec("what"))
	var ran string
	registerRemoteExec("w2Exec", nil, func(r *syncRemote, cid string, cmd map[string]any, view *View) (string, string) {
		ran, _ = cmd["what"].(string)
		return "", ""
	})
	conn := &syncConn{s: s, deviceID: cfg.DeviceID, nonceS: "nonce-w2",
		clock: syncproto.ServerClock{ServerTime: time.Now().UnixMilli(), Sent: time.Now(), Received: time.Now()}}
	issue := func(cmd map[string]any) syncproto.CommandResult {
		cid := syncproto.NewULID(time.Now())
		raw, _ := json.Marshal(cmd)
		now := time.Now().UnixMilli()
		env, err := syncproto.SignEnvelope(hubKey, syncproto.EnvelopeBody{Aud: cfg.Server, CID: cid, Dev: cfg.DeviceID, Conn: conn.nonceS, Cmd: raw,
			Tier: 2, FullAccess: true, Created: now, Iat: now, Exp: now + syncproto.MaxLifetimeMs, Issuer: syncproto.Issuer{Kind: syncproto.IssuerBrowser, Label: "測試"}})
		if err != nil {
			t.Fatal(err)
		}
		res, _ := s.rem.execute(conn, &syncproto.CommandDelivery{CommandID: cid, Envelope: env})
		return res
	}
	// 沒有 accountId 也要執行登記的函式（不會被「這台沒有這個帳戶」擋掉）
	if res := issue(map[string]any{"cmd": "w2Exec", "what": "hello"}); res.State != "done" || ran != "hello" {
		t.Fatalf("登記的遠端執行者沒跑：%+v ran=%q", res, ran)
	}
	// 沒登記執行者的同類指令照舊要有 accountId
	delete(remoteExecs, "w2Exec")
	if res := issue(map[string]any{"cmd": "w2Exec", "what": "x"}); res.State != "rejected" {
		t.Fatalf("沒登記要被擋：%+v", res)
	}
}
