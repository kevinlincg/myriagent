package hubserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func goodStats(cpu float64) syncproto.DeviceStats {
	cores := 8
	return syncproto.DeviceStats{CPU: cpu, MemUsed: 1 << 30, MemTotal: 4 << 30, Disks: []syncproto.DiskStats{{Name: "/", Used: 1 << 30, Total: 8 << 30}},
		NetRx: 10, NetTx: 20, Cores: &cores}
}

// ---- 看板：單元測試（假時鐘）----

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestStatsBoardMinGapWatchedAndStale(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	b := newStatsBoard()
	b.now = clk.now
	a, bb := &deviceConn{id: "A"}, &deviceConn{id: "B"}
	st := goodStats(10)

	// 第一筆收下；太密的（不到 1 秒）不收，但 watch 照記
	if acc, w := b.publish(a, "A", &st, false, false); !acc || w {
		t.Fatalf("第一筆要收、沒人看：%v %v", acc, w)
	}
	clk.add(500 * time.Millisecond)
	if acc, _ := b.publish(a, "A", &st, true, false); acc {
		t.Fatal("不到 1 秒的不能收")
	}
	if !b.anyWatching() {
		t.Fatal("太密的不收，但 watch 要記")
	}
	// 自己看不算「有人在看」；別台看才算
	if _, w := b.publish(a, "A", &st, true, false); w {
		t.Fatal("只有自己在看不算有人在看")
	}
	if _, w := b.publish(bb, "B", &st, false, false); !w {
		t.Fatal("A 在看，B 的回應要 watched")
	}
	// 瀏覽器在看也算
	b2 := newStatsBoard()
	b2.now = clk.now
	if _, w := b2.publish(a, "A", &st, false, true); !w {
		t.Fatal("有瀏覽器在看要 watched")
	}
	// 滿 1 秒再收
	clk.add(time.Second)
	if acc, _ := b.publish(a, "A", &st, true, false); !acc {
		t.Fatal("滿 1 秒要收")
	}

	// 35 秒沒送拿掉（整好 35 秒還留著，超過才拿掉）
	clk.add(syncproto.StatsStaleAfter)
	b.expireStale()
	// （B 的那筆比 A 早送 1.5 秒，已經超過；A 剛好 35 秒）
	if s := b.snapshot(); len(s) != 1 || s[0].DeviceID != "A" {
		t.Fatalf("整好 35 秒不能拿掉、更久的要拿掉：%+v", s)
	}
	clk.add(time.Millisecond)
	b.expireStale()
	if len(b.snapshot()) != 0 {
		t.Fatalf("過期的要拿掉：%v", b.snapshot())
	}
}

func TestStatsBoardSnapshotLimitsAndNewestConn(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	b := newStatsBoard()
	b.now = clk.now
	st := goodStats(1)
	// 同一台兩條連線：取最後收下的那條
	old, cur := &deviceConn{}, &deviceConn{}
	b.publish(old, "dev-b", &st, false, false)
	clk.add(2 * time.Second)
	st2 := goodStats(55)
	b.publish(cur, "dev-b", &st2, false, false)
	snap := b.snapshot()
	if len(snap) != 1 || snap[0].Stats.CPU != 55 {
		t.Fatalf("同一台要取最後收下的：%+v", snap)
	}
	// 300 台只留 256 台，依 deviceId 排序
	for i := 0; i < 300; i++ {
		b.publish(&deviceConn{}, string(rune('a'+i/26))+string(rune('a'+i%26))+"-x", &st, false, false)
	}
	snap = b.snapshot()
	if len(snap) != syncproto.StatsMaxDevices {
		t.Fatalf("最多 %d 台，實得 %d", syncproto.StatsMaxDevices, len(snap))
	}
	for i := 1; i < len(snap); i++ {
		if snap[i-1].DeviceID >= snap[i].DeviceID {
			t.Fatal("要依 deviceId 排序")
		}
	}
	// ageMs 以伺服器自己的時鐘算
	clk.add(3 * time.Second)
	for _, e := range b.snapshot() {
		if e.AgeMs < 3000 {
			t.Fatalf("ageMs 太小：%d", e.AgeMs)
		}
	}
}

// ---- 走線上的整合測試 ----

type devCapture struct {
	mu      sync.Mutex
	updates []syncproto.StatsUpdate
	rosters []syncproto.DevicesUpdate
}

func (d *devCapture) HandleCall(context.Context, string, json.RawMessage) (any, error) {
	return nil, nil
}
func (d *devCapture) HandleMsg(_ context.Context, m string, data json.RawMessage) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch m {
	case syncproto.MStatsUpdate:
		var u syncproto.StatsUpdate
		_ = json.Unmarshal(data, &u)
		d.updates = append(d.updates, u)
	case syncproto.MDevicesUpdate:
		var u syncproto.DevicesUpdate
		_ = json.Unmarshal(data, &u)
		d.rosters = append(d.rosters, u)
	}
}
func (d *devCapture) updateCount() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.updates) }
func (d *devCapture) rosterCount() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.rosters) }
func (d *devCapture) lastUpdate() *syncproto.StatsUpdate {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.updates) == 0 {
		return nil
	}
	u := d.updates[len(d.updates)-1]
	return &u
}

// provenDevice 配對、連線、Hello／Prove 一條龍（features 自選）
type provenDevice struct {
	id  string
	p   *syncproto.Peer
	cap *devCapture
}

func newProvenDevice(t *testing.T, l *Local, owner *client, features []string) *provenDevice {
	t.Helper()
	dev, token, key := pairDevice(t, l, owner)
	return connectDevice(t, l, dev, token, key, features)
}

func connectDevice(t *testing.T, l *Local, dev, token string, key *ecdsa.PrivateKey, features []string) *provenDevice {
	t.Helper()
	cp := &devCapture{}
	c := newClient(t, l)
	var observed string
	tc := c.tlsCfg.Clone()
	tc.VerifyConnection = func(cs tls.ConnectionState) error {
		observed = syncproto.SpkiSHA256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
		return nil
	}
	ws, _, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(l.Origin, "https")+"/ws/v1/device",
		&websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	p := syncproto.NewPeer(ws, cp)
	go func() { _ = p.Run(context.Background()) }()
	t.Cleanup(func() { p.Close(websocket.StatusNormalClosure, "") })
	nd := randomNonce()
	var hr syncproto.HelloResponse
	if err := p.Call(context.Background(), syncproto.MHello, syncproto.HelloRequest{ProtocolVersion: 1, DeviceID: dev, AppVersion: "0.3.0", NonceD: nd,
		ObservedSpkiSHA256: observed, Policy: syncproto.Policy{RemoteControlLevel: "Control"}, Features: features}, &hr); err != nil {
		t.Fatal(err)
	}
	if err := p.Call(context.Background(), syncproto.MProve, syncproto.ProveRequest{DeviceSig: syncproto.Sign(key, syncproto.DeviceHelloPayload(dev, hr.NonceS, nd, observed))}, nil); err != nil {
		t.Fatal(err)
	}
	return &provenDevice{id: dev, p: p, cap: cp}
}

func (d *provenDevice) publish(st syncproto.DeviceStats, watch bool) (syncproto.StatsPublishResult, error) {
	var res syncproto.StatsPublishResult
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := d.p.Call(ctx, syncproto.MStatsPublish, syncproto.StatsPublish{Stats: st, Watch: watch}, &res)
	return res, err
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等不到：%s", what)
}

var allFeatures = []string{syncproto.FeatureStat1, syncproto.FeatureRoster1}

func TestStatsPublishRejectsBadInput(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	noFeat := newProvenDevice(t, l, owner, nil)
	// 沒協商出 stat1：invalid
	if _, err := noFeat.publish(goodStats(1), false); syncproto.ErrorCode(err) != "invalid" {
		t.Fatalf("沒有 stat1 要 invalid：%v", err)
	}
	dev := newProvenDevice(t, l, owner, allFeatures)
	if res, err := dev.publish(goodStats(1), false); err != nil || res.Watched {
		t.Fatalf("合格的要收、沒人看：%v %+v", err, res)
	}
	bad := goodStats(1)
	bad.CPU = 101
	if _, err := dev.publish(bad, false); syncproto.ErrorCode(err) != "invalid" {
		t.Fatalf("cpu 101 要 invalid：%v", err)
	}
	bad = goodStats(1)
	bad.Disks = []syncproto.DiskStats{{Name: "bad\nname", Used: 1, Total: 2}}
	if _, err := dev.publish(bad, false); syncproto.ErrorCode(err) != "invalid" {
		t.Fatalf("磁碟名稱有控制字元要 invalid：%v", err)
	}
	// 缺 disks（null）也不合格
	var res map[string]any
	if err := dev.p.Call(context.Background(), syncproto.MStatsPublish, map[string]any{"stats": map[string]any{"cpu": 1, "memUsed": 1, "memTotal": 2, "netRx": 0, "netTx": 0}, "watch": false}, &res); syncproto.ErrorCode(err) != "invalid" {
		t.Fatalf("沒有 disks 要 invalid：%v", err)
	}
}

// 兩台電腦：只有在看的那台收得到 StatsUpdate；伺服器主機的負載只在有人在看時才取樣
func TestStatsFanoutOnlyToWatchers(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	var samples atomic.Int32
	hs := statsOf(l.gw)
	hs.hubSampleFn = func() syncproto.DeviceStats {
		samples.Add(1)
		return goodStats(33)
	}
	a := newProvenDevice(t, l, owner, allFeatures)
	b := newProvenDevice(t, l, owner, allFeatures)

	// 都沒在看：不送、也不取樣主機
	if _, err := a.publish(goodStats(11), false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.publish(goodStats(22), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	if a.cap.updateCount() != 0 || b.cap.updateCount() != 0 {
		t.Fatalf("沒人在看不能送 StatsUpdate：%d %d", a.cap.updateCount(), b.cap.updateCount())
	}
	if samples.Load() != 0 {
		t.Fatalf("沒人在看不能取樣主機：%d", samples.Load())
	}

	// A 開始看：A 收得到（含 B 與主機），B 收不到；B 的下一次回應是 watched
	time.Sleep(1100 * time.Millisecond)
	if _, err := a.publish(goodStats(12), true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "A 收到含主機的 StatsUpdate", func() bool {
		u := a.cap.lastUpdate()
		return u != nil && u.Hub != nil && len(u.Devices) == 2
	})
	u := a.cap.lastUpdate()
	if syncproto.CheckStatsUpdate(u) != "" {
		t.Fatalf("送出的 StatsUpdate 自己要通過檢查：%s", syncproto.CheckStatsUpdate(u))
	}
	ids := map[string]float64{}
	for _, e := range u.Devices {
		ids[e.DeviceID] = e.Stats.CPU
	}
	if ids[b.id] != 22 || u.Hub.Stats.CPU != 33 || u.Hub.Devices != 2 {
		t.Fatalf("內容不對：%v hub=%+v", ids, u.Hub)
	}
	if b.cap.updateCount() != 0 {
		t.Fatal("B 沒有在看，不能收到 StatsUpdate")
	}
	time.Sleep(1100 * time.Millisecond)
	if res, err := b.publish(goodStats(23), false); err != nil || !res.Watched {
		t.Fatalf("A 在看，B 的回應要 watched：%v %+v", err, res)
	}
	if b.cap.updateCount() != 0 {
		t.Fatal("B 回 watched 不代表 B 要收（要自己 watch）")
	}

	// A 停止看：A 之後收不到；B 開始看就收得到
	time.Sleep(1100 * time.Millisecond)
	if _, err := a.publish(goodStats(13), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // 讓 A 停看之前排著的那份送完
	before := a.cap.updateCount()
	time.Sleep(1100 * time.Millisecond)
	if _, err := b.publish(goodStats(24), true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "B 收到 StatsUpdate", func() bool { return b.cap.lastUpdate() != nil })
	time.Sleep(1500 * time.Millisecond)
	if a.cap.updateCount() != before {
		t.Fatalf("A 停止看之後不能再收：%d → %d", before, a.cap.updateCount())
	}
}

// 瀏覽器：monitor 開了收 deviceStats（含主機與在線的電腦），關了不再收；開了才取樣主機
func TestStatsBrowserMonitor(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	hs := statsOf(l.gw)
	hs.hubSampleFn = func() syncproto.DeviceStats { return goodStats(44) }
	dev := newProvenDevice(t, l, owner, allFeatures)
	if _, err := dev.publish(goodStats(15), false); err != nil {
		t.Fatal(err)
	}

	ws, _, err := owner.dialBrowser()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var stats []map[string]any
	bh := &browserCapture{f: func(m map[string]any) {
		if m["type"] == "deviceStats" {
			mu.Lock()
			stats = append(stats, m)
			mu.Unlock()
		}
	}}
	p := syncproto.NewPeer(ws, bh)
	go func() { _ = p.Run(context.Background()) }()
	t.Cleanup(func() { p.Close(1000, "") })
	cmd := func(c map[string]any) cmdResult {
		var res cmdResult
		if err := p.Call(context.Background(), "Cmd", map[string]any{"commandId": syncproto.NewULID(time.Now()), "cmd": c}, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	if r := cmd(map[string]any{"cmd": "ready"}); !r.Accepted {
		t.Fatalf("ready %+v", r)
	}
	if r := cmd(map[string]any{"cmd": "monitor", "on": "yes"}); r.Accepted {
		t.Fatal("on 不是布林要拒絕")
	}
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	n := len(stats)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("沒開 monitor 不能收到 deviceStats：%d", n)
	}
	if r := cmd(map[string]any{"cmd": "monitor", "on": true}); !r.Accepted {
		t.Fatalf("monitor %+v", r)
	}
	waitFor(t, "deviceStats 含主機", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range stats {
			if m["hub"] != nil {
				return true
			}
		}
		return false
	})
	mu.Lock()
	m := stats[len(stats)-1]
	mu.Unlock()
	devs, _ := m["devices"].([]any)
	var found bool
	for _, x := range devs {
		d := x.(map[string]any)
		if d["id"] == dev.id {
			found = d["self"] == false && d["cpu"] == 15.0 && d["name"] == nil
		}
	}
	hub := m["hub"].(map[string]any)
	if !found || hub["cpu"] != 44.0 || hub["devices"] != 1.0 || hub["browsers"] != 1.0 || hub["id"] != nil {
		t.Fatalf("deviceStats 內容不對：%v", m)
	}
	// 關掉之後不再送
	cmd(map[string]any{"cmd": "monitor", "on": false})
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	n = len(stats)
	mu.Unlock()
	dev2 := dev
	time.Sleep(1100 * time.Millisecond)
	if _, err := dev2.publish(goodStats(16), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2200 * time.Millisecond)
	mu.Lock()
	after := len(stats)
	mu.Unlock()
	if after != n {
		t.Fatalf("monitor 關了不能再收：%d → %d", n, after)
	}
}

type browserCapture struct{ f func(map[string]any) }

func (b *browserCapture) HandleCall(context.Context, string, json.RawMessage) (any, error) {
	return nil, nil
}
func (b *browserCapture) HandleMsg(_ context.Context, m string, d json.RawMessage) {
	if m != "Msg" {
		return
	}
	var x map[string]any
	_ = json.Unmarshal(d, &x)
	b.f(x)
}

// 太久沒送的電腦從看板消失（假時鐘；經過閘道的 tick 發布）
func TestStatsStaleDeviceAgesOutOfPublished(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	clk := &fakeClock{t: time.Now()}
	hs := statsOf(l.gw)
	hs.board.now = clk.now
	hs.hubSampleFn = func() syncproto.DeviceStats { return goodStats(1) }
	dev := newProvenDevice(t, l, owner, allFeatures)
	if _, err := dev.publish(goodStats(15), true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "發布的看板有這台", func() bool {
		l.gw.mu.Lock()
		defer l.gw.mu.Unlock()
		return hs.snapshot != nil && len(hs.snapshot.entries) == 1
	})
	clk.add(syncproto.StatsStaleAfter + time.Second)
	waitFor(t, "過期後看板沒有這台", func() bool {
		l.gw.mu.Lock()
		defer l.gw.mu.Unlock()
		return hs.snapshot != nil && len(hs.snapshot.entries) == 0
	})
}

// 名冊：連上就收到一份（含自己），別台上線／改名時再送
func TestDevicesUpdateRoster(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	a := newProvenDevice(t, l, owner, allFeatures)
	waitFor(t, "A 收到名冊", func() bool { return a.cap.rosterCount() >= 1 })
	a.cap.mu.Lock()
	first := a.cap.rosters[0]
	a.cap.mu.Unlock()
	if len(first.Devices) != 1 || first.Devices[0]["id"] != a.id || first.Devices[0]["online"] != true {
		t.Fatalf("名冊內容：%+v", first)
	}
	// 沒宣告 roster1 的電腦不送
	old := newProvenDevice(t, l, owner, []string{syncproto.FeatureStat1})
	waitFor(t, "A 收到有兩台的名冊", func() bool {
		a.cap.mu.Lock()
		defer a.cap.mu.Unlock()
		last := a.cap.rosters[len(a.cap.rosters)-1]
		return len(last.Devices) == 2
	})
	time.Sleep(1500 * time.Millisecond)
	if old.cap.rosterCount() != 0 {
		t.Fatal("沒宣告 roster1 不能收到名冊")
	}
}
