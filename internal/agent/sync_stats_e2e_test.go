package agent

import (
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"github.com/kevinlincg/myriagent/internal/sysstat"
)

func fakeSample(cpu float64) func() sysstat.Stats {
	return func() sysstat.Stats {
		return sysstat.Stats{CPU: cpu, MemUsed: 1 << 30, MemTotal: 4 << 30, Cores: 4, Disks: []sysstat.Disk{{Name: "/", Used: 1 << 30, Total: 8 << 30}}}
	}
}

func statsReceived(h *Hub) int64 {
	st := statsOf(h)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.received
}

// statsViewOf：deviceStats 訊息裡某個 id 的那一筆
func statsViewOf(m map[string]any, id string) map[string]any {
	devs, _ := m["devices"].([]any)
	for _, x := range devs {
		if d, _ := x.(map[string]any); d != nil && d["id"] == id {
			return d
		}
	}
	return nil
}

// 兩台 agent 一個 hub：互相只在「看」的時候才收到對方的狀態；名冊送到桌面；斷線後名冊標成離線
func TestStatsTwoAgentsWatchGating(t *testing.T) {
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	o := newOwner(t, l)
	loginOwner(t, o)

	h1, tv1 := newTestHub(t)
	statsTestIntervals(h1)
	h1.mu.Lock()
	h1.monitor().sample = fakeSample(11)
	h1.mu.Unlock()
	s1 := pairAgent(t, l, o, h1, tv1)
	defer s1.stopConnection()
	h2, tv2 := newTestHub(t)
	statsTestIntervals(h2)
	h2.mu.Lock()
	h2.monitor().sample = fakeSample(22)
	h2.mu.Unlock()
	s2 := pairAgent(t, l, o, h2, tv2)
	defer s2.stopConnection()
	s1.mu.Lock()
	dev1 := s1.cfg.DeviceID
	s1.mu.Unlock()
	s2.mu.Lock()
	dev2 := s2.cfg.DeviceID
	s2.mu.Unlock()

	// 兩邊都至少送過一次（量得到往返時間）
	for _, h := range []*Hub{h1, h2} {
		h := h
		statsWaitCond(t, "量到往返時間", func() bool {
			st := statsOf(h)
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.rtt != nil
		})
	}

	// 名冊：兩台都收到（含自己，self 只在自己那筆）
	for _, c := range []struct {
		h        *Hub
		self, ot string
	}{{h1, dev1, dev2}, {h2, dev2, dev1}} {
		c := c
		statsWaitCond(t, "名冊有兩台都在線", func() bool {
			r := rosterDevices(c.h)
			return len(r) == 2 && r[0].(map[string]any)["online"] == true && r[1].(map[string]any)["online"] == true
		})
		for _, x := range rosterDevices(c.h) {
			d := x.(map[string]any)
			if (d["id"] == c.self) != (d["self"] == true) || d["online"] != true {
				t.Fatalf("名冊的 self／online 不對：%v", d)
			}
		}
	}
	tv1.wait("devices 訊息", func(m map[string]any) bool {
		ds, _ := m["devices"].([]any)
		return m["type"] == "devices" && len(ds) == 2
	})

	// 都沒開面板：誰也收不到 StatsUpdate
	time.Sleep(2500 * time.Millisecond)
	if statsReceived(h1) != 0 || statsReceived(h2) != 0 {
		t.Fatalf("沒人在看不能收到 StatsUpdate：%d %d", statsReceived(h1), statsReceived(h2))
	}

	// 1 開面板：1 的 deviceStats 有自己、2 與伺服器主機；2 還是收不到
	tv1.send(map[string]any{"cmd": "monitor", "on": true})
	m := tv1.wait("1 看到 2 與主機", func(m map[string]any) bool {
		return m["type"] == "deviceStats" && m["hub"] != nil && statsViewOf(m, dev2) != nil
	})
	self := statsViewOf(m, dev1)
	other := statsViewOf(m, dev2)
	if self == nil || self["self"] != true || self["cpu"] != 11.0 || self["name"] == nil {
		t.Fatalf("自己那筆不對：%v", self)
	}
	if other["self"] != false || other["cpu"] != 22.0 || other["name"] != nil || other["seq"] == nil || other["ageMs"].(float64) < 0 {
		t.Fatalf("2 的那筆不對：%v", other)
	}
	hub := m["hub"].(map[string]any)
	if hub["devices"] != 2.0 || hub["name"] == nil || hub["id"] != nil || hub["browsers"] != 0.0 {
		t.Fatalf("主機卡片不對：%v", hub)
	}
	if devs := m["devices"].([]any); len(devs) != 2 {
		t.Fatalf("自己不能出現兩次：%v", devs)
	}
	statsWaitCond(t, "自己的 rttMs", func() bool {
		return statsViewOf(lastStats(tv1), dev1)["rttMs"] != nil
	})
	if statsReceived(h2) != 0 {
		t.Fatal("2 沒有開面板，不能收到 StatsUpdate")
	}

	// 2 也開面板：2 看到 1
	tv2.send(map[string]any{"cmd": "monitor", "on": true})
	m2 := tv2.wait("2 看到 1", func(m map[string]any) bool { return m["type"] == "deviceStats" && statsViewOf(m, dev1) != nil })
	if statsViewOf(m2, dev1)["cpu"] != 11.0 {
		t.Fatalf("2 看到的 1：%v", statsViewOf(m2, dev1))
	}

	// 1 關面板：1 不再收；2 還在看（2 自己的更新會讓伺服器一直有新的一份）
	tv1.send(map[string]any{"cmd": "monitor", "on": false})
	time.Sleep(2500 * time.Millisecond) // 1 的 watch=false 送到伺服器、排著的那份收完
	before1, before2 := statsReceived(h1), statsReceived(h2)
	time.Sleep(4 * time.Second)
	if statsReceived(h1) != before1 {
		t.Fatalf("1 關了面板之後不能再收：%d → %d", before1, statsReceived(h1))
	}
	if statsReceived(h2) <= before2 {
		t.Fatalf("2 還在看，要持續收到：%d → %d", before2, statsReceived(h2))
	}

	// 連線中斷：名冊全部標成離線（最後上線時間照舊），遠端狀態清空
	s1.stopConnection()
	statsWaitCond(t, "名冊離線", func() bool {
		for _, x := range rosterDevices(h1) {
			if x.(map[string]any)["online"] == true {
				return false
			}
		}
		return len(rosterDevices(h1)) == 2
	})
	st := statsOf(h1)
	st.mu.Lock()
	n := len(st.remote)
	st.mu.Unlock()
	if n != 0 {
		t.Fatalf("斷線後遠端狀態要清空：%d", n)
	}
}

func lastStats(tv *testView) map[string]any {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	for i := len(tv.msgs) - 1; i >= 0; i-- {
		if tv.msgs[i]["type"] == "deviceStats" {
			return tv.msgs[i]
		}
	}
	return map[string]any{}
}

func statsWaitCond(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等不到：%s", what)
}

// 沒有配對時：deviceStats 只有這台（id 是 null）、hub 是 null；名冊是空的
func TestStatsUnpairedOnlySelf(t *testing.T) {
	h, tv := newTestHub(t)
	h.mu.Lock()
	h.monitor().sample = fakeSample(5)
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.send(map[string]any{"cmd": "monitor", "on": true})
	m := tv.wait("deviceStats", func(m map[string]any) bool { return m["type"] == "deviceStats" })
	devs := m["devices"].([]any)
	if len(devs) != 1 || devs[0].(map[string]any)["id"] != nil || devs[0].(map[string]any)["rttMs"] != nil || m["hub"] != nil {
		t.Fatalf("未配對只有這台：%v", m)
	}
	if len(rosterDevices(h)) != 0 {
		t.Fatal("未配對名冊是空的")
	}
}

// StatsUpdate／DevicesUpdate 格式不合格整則略過
func TestStatsUpdateRejectsBadMessages(t *testing.T) {
	h, _ := newTestHub(t)
	s := &syncer{h: h}
	f := syncMsgHandlers[syncproto.MStatsUpdate]
	conn := &syncConn{features: map[string]bool{syncproto.FeatureStat1: true}}
	if f == nil {
		t.Fatal("StatsUpdate 沒登記")
	}
	f(s, conn, []byte(`{"devices":[{"deviceId":"nope","seq":1,"ageMs":1,"stats":{}}]}`))
	f(s, conn, []byte(`{"devices":[{"deviceId":"`+syncproto.NewDeviceID()+`","seq":1,"ageMs":1,"stats":{"cpu":500,"memUsed":1,"memTotal":2,"disks":[],"netRx":0,"netTx":0}}]}`))
	if statsReceived(h) != 0 {
		t.Fatal("不合格的 StatsUpdate 不能收")
	}
	good := `{"devices":[{"deviceId":"` + syncproto.NewDeviceID() + `","seq":1,"ageMs":1,"stats":{"cpu":5,"memUsed":1,"memTotal":2,"disks":[],"netRx":0,"netTx":0}}]}`
	f(s, conn, []byte(good))
	if statsReceived(h) != 1 {
		t.Fatal("合格的要收")
	}
	r := syncMsgHandlers[syncproto.MDevicesUpdate]
	r(s, nil, []byte(`{"devices":[{"id":"bad"}]}`))
	if len(rosterDevices(h)) != 0 {
		t.Fatal("名冊有不合格的 id 要整則略過")
	}
}

// 不改全域設定：前一條連線尚在收尾時，也不會影響其他中樞。
func statsTestIntervals(h *Hub) {
	st := statsOf(h)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.watchedEvery, st.idleEvery = 1100*time.Millisecond, 2*time.Second
}
