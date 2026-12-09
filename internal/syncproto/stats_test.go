package syncproto

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kevinlincg/myriagent/internal/sysstat"
)

func okStats() DeviceStats {
	return DeviceStats{CPU: 50, MemUsed: 1, MemTotal: 2, Disks: []DiskStats{{Name: "/", Used: 1, Total: 2}}, NetRx: 1, NetTx: 1}
}

func ip(v int) *int         { return &v }
func i64p(v int64) *int64   { return &v }
func sp(v string) *string   { return &v }
func fp(v float64) *float64 { return &v }

func TestCheckStatsLimits(t *testing.T) {
	long := strings.Repeat("x", 81)
	cases := []struct {
		name string
		mut  func(s *DeviceStats)
		ok   bool
	}{
		{"合格", func(s *DeviceStats) {}, true},
		{"cpu 0", func(s *DeviceStats) { s.CPU = 0 }, true},
		{"cpu 100", func(s *DeviceStats) { s.CPU = 100 }, true},
		{"cpu 100.1", func(s *DeviceStats) { s.CPU = 100.1 }, false},
		{"cpu 負", func(s *DeviceStats) { s.CPU = -0.1 }, false},
		{"記憶體總量 0", func(s *DeviceStats) { s.MemTotal = 0; s.MemUsed = 0 }, false},
		{"記憶體已用大於總量", func(s *DeviceStats) { s.MemUsed = 3 }, false},
		{"記憶體太大", func(s *DeviceStats) { s.MemTotal = StatsMaxBytes + 1 }, false},
		{"記憶體上限剛好", func(s *DeviceStats) { s.MemTotal = StatsMaxBytes }, true},
		{"沒有 disks", func(s *DeviceStats) { s.Disks = nil }, false},
		{"8 個磁碟", func(s *DeviceStats) { s.Disks = manyDisks(8) }, true},
		{"9 個磁碟", func(s *DeviceStats) { s.Disks = manyDisks(9) }, false},
		{"磁碟名稱 16 字", func(s *DeviceStats) { s.Disks[0].Name = strings.Repeat("磁", 16) }, true},
		{"磁碟名稱 17 字", func(s *DeviceStats) { s.Disks[0].Name = strings.Repeat("磁", 17) }, false},
		{"磁碟名稱空", func(s *DeviceStats) { s.Disks[0].Name = "" }, false},
		{"磁碟名稱有換行", func(s *DeviceStats) { s.Disks[0].Name = "a\nb" }, false},
		{"磁碟名稱前後空白", func(s *DeviceStats) { s.Disks[0].Name = " /" }, false},
		{"磁碟名稱零寬字元", func(s *DeviceStats) { s.Disks[0].Name = "a​b" }, false},
		{"磁碟總量 0", func(s *DeviceStats) { s.Disks[0].Total = 0; s.Disks[0].Used = 0 }, false},
		{"磁碟已用大於總量", func(s *DeviceStats) { s.Disks[0].Used = 3 }, false},
		{"網路速率負", func(s *DeviceStats) { s.NetRx = -1 }, false},
		{"網路速率上限", func(s *DeviceStats) { s.NetTx = StatsMaxRate }, true},
		{"網路速率超過", func(s *DeviceStats) { s.NetTx = StatsMaxRate + 1 }, false},
		{"rtt 600000", func(s *DeviceStats) { s.RttMs = ip(600000) }, true},
		{"rtt 600001", func(s *DeviceStats) { s.RttMs = ip(600001) }, false},
		{"rtt 負", func(s *DeviceStats) { s.RttMs = ip(-1) }, false},
		{"cores 0", func(s *DeviceStats) { s.Cores = ip(0) }, false},
		{"cores 4096", func(s *DeviceStats) { s.Cores = ip(4096) }, true},
		{"cores 4097", func(s *DeviceStats) { s.Cores = ip(4097) }, false},
		{"cpuName 80 字", func(s *DeviceStats) { s.CPUName = sp(long[:80]) }, true},
		{"cpuName 81 字", func(s *DeviceStats) { s.CPUName = sp(long) }, false},
		{"cpuName 有控制字元", func(s *DeviceStats) { s.CPUName = sp("a\tb") }, false},
		{"uptime 負", func(s *DeviceStats) { s.UptimeSec = i64p(-1) }, false},
		{"uptime 上限", func(s *DeviceStats) { s.UptimeSec = i64p(StatsMaxUptimeSec) }, true},
		{"uptime 超過", func(s *DeviceStats) { s.UptimeSec = i64p(StatsMaxUptimeSec + 1) }, false},
		{"8 張顯示卡", func(s *DeviceStats) { s.Gpus = manyGpus(8) }, true},
		{"9 張顯示卡", func(s *DeviceStats) { s.Gpus = manyGpus(9) }, false},
		{"顯示卡使用率 101", func(s *DeviceStats) { s.Gpus = []GpuStats{{Name: "g", Util: 101}} }, false},
		{"顯示卡記憶體只有一個", func(s *DeviceStats) { s.Gpus = []GpuStats{{Name: "g", MemUsed: i64p(1)}} }, false},
		{"顯示卡記憶體合格", func(s *DeviceStats) { s.Gpus = []GpuStats{{Name: "g", MemUsed: i64p(1), MemTotal: i64p(2)}} }, true},
		{"顯示卡記憶體已用大於總量", func(s *DeviceStats) { s.Gpus = []GpuStats{{Name: "g", MemUsed: i64p(3), MemTotal: i64p(2)}} }, false},
		{"溫度 -50", func(s *DeviceStats) { s.CPUTemp = fp(-50) }, true},
		{"溫度 150", func(s *DeviceStats) { s.CPUTemp = fp(150) }, true},
		{"溫度 150.1", func(s *DeviceStats) { s.CPUTemp = fp(150.1) }, false},
		{"溫度 -50.1", func(s *DeviceStats) { s.CPUTemp = fp(-50.1) }, false},
		{"溫度來源 16 字", func(s *DeviceStats) { s.CPUTempSource = sp(strings.Repeat("a", 16)) }, true},
		{"溫度來源 17 字", func(s *DeviceStats) { s.CPUTempSource = sp(strings.Repeat("a", 17)) }, false},
		{"32 筆接收", func(s *DeviceStats) { s.Xfers = manyXfers(32) }, true},
		{"33 筆接收", func(s *DeviceStats) { s.Xfers = manyXfers(33) }, false},
		{"接收 id 不合格", func(s *DeviceStats) { s.Xfers = []XferStats{{ID: "a b", Name: "n", Size: 1, State: "receiving"}} }, false},
		{"接收狀態不認得", func(s *DeviceStats) { s.Xfers = []XferStats{{ID: "a", Name: "n", Size: 1, State: "x"}} }, false},
		{"接收進度超過大小", func(s *DeviceStats) {
			s.Xfers = []XferStats{{ID: "a", Name: "n", Size: 1, Done: 2, State: "receiving"}}
		}, false},
		{"saved 只有 saved 狀態有", func(s *DeviceStats) {
			s.Xfers = []XferStats{{ID: "a", Name: "n", Size: 1, State: "failed", Saved: sp("n")}}
		}, false},
		{"saved 合格", func(s *DeviceStats) {
			s.Xfers = []XferStats{{ID: "a", Name: "n", Size: 1, Done: 1, State: "saved", Saved: sp("n (2)")}}
		}, true},
	}
	for _, c := range cases {
		s := okStats()
		c.mut(&s)
		if p := CheckStats(&s); (p == "") != c.ok {
			t.Errorf("%s：結果「%s」", c.name, p)
		}
	}
	if CheckStats(nil) == "" {
		t.Error("nil 要不合格")
	}
}

func manyDisks(n int) []DiskStats {
	out := make([]DiskStats, n)
	for i := range out {
		out[i] = DiskStats{Name: "d" + string(rune('a'+i)), Used: 1, Total: 2}
	}
	return out
}
func manyGpus(n int) []GpuStats {
	out := make([]GpuStats, n)
	for i := range out {
		out[i] = GpuStats{Name: "gpu", Util: 1}
	}
	return out
}
func manyXfers(n int) []XferStats {
	out := make([]XferStats, n)
	for i := range out {
		out[i] = XferStats{ID: "id" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Name: "f", Size: 1, State: "receiving"}
	}
	return out
}

func entries(n int) []DeviceStatsEntry {
	out := make([]DeviceStatsEntry, n)
	for i := range out {
		out[i] = DeviceStatsEntry{DeviceID: NewDeviceID(), Seq: int64(i), Stats: okStats()}
	}
	return out
}

func TestCheckStatsUpdateLimits(t *testing.T) {
	if p := CheckStatsUpdate(&StatsUpdate{Devices: entries(256)}); p != "" {
		t.Fatalf("256 台要過：%s", p)
	}
	if CheckStatsUpdate(&StatsUpdate{Devices: entries(257)}) == "" {
		t.Fatal("257 台要拒絕")
	}
	if CheckStatsUpdate(&StatsUpdate{}) == "" || CheckStatsUpdate(nil) == "" {
		t.Fatal("沒有 devices 要拒絕")
	}
	e := entries(2)
	e[1].DeviceID = e[0].DeviceID
	if CheckStatsUpdate(&StatsUpdate{Devices: e}) == "" {
		t.Fatal("deviceId 重複要拒絕")
	}
	e = entries(1)
	e[0].DeviceID = "not-a-device"
	if CheckStatsUpdate(&StatsUpdate{Devices: e}) == "" {
		t.Fatal("deviceId 格式不對要拒絕")
	}
	e = entries(1)
	e[0].AgeMs = -1
	if CheckStatsUpdate(&StatsUpdate{Devices: e}) == "" {
		t.Fatal("ageMs 負的要拒絕")
	}
	e = entries(1)
	e[0].Stats.CPU = 200
	if CheckStatsUpdate(&StatsUpdate{Devices: e}) == "" {
		t.Fatal("裡面的狀態不合格要整則拒絕")
	}
	hub := func(mut func(h *HubStatsEntry)) *StatsUpdate {
		h := &HubStatsEntry{Name: "hub", Stats: okStats(), Devices: 1, Browsers: 1}
		mut(h)
		return &StatsUpdate{Devices: entries(1), Hub: h}
	}
	if p := CheckStatsUpdate(hub(func(h *HubStatsEntry) {})); p != "" {
		t.Fatalf("合格的 hub：%s", p)
	}
	for name, mut := range map[string]func(h *HubStatsEntry){
		"名稱有控制字元": func(h *HubStatsEntry) { h.Name = "a\nb" },
		"名稱 65 字": func(h *HubStatsEntry) { h.Name = strings.Repeat("h", 65) },
		"連線數過大":   func(h *HubStatsEntry) { h.Browsers = StatsMaxHubConnections + 1 },
		"seq 負":   func(h *HubStatsEntry) { h.Seq = -1 },
		"狀態不合格":   func(h *HubStatsEntry) { h.Stats.CPU = -1 },
	} {
		if CheckStatsUpdate(hub(mut)) == "" {
			t.Errorf("hub %s 要拒絕", name)
		}
	}
}

func TestFromSysstatAlwaysValidAndMountPoints(t *testing.T) {
	cpuName := "  Some   CPU "
	up := int64(5)
	in := sysstat.Stats{CPU: 250, MemUsed: 10, MemTotal: 0, NetRx: -5, Cores: 0,
		Disks:   []sysstat.Disk{{Name: "/", Used: 5, Total: 10}, {Name: "/Volumes/資料", Used: 99, Total: 10}, {Name: "", Used: 1, Total: 2}, {Name: "zero", Total: 0}},
		CPUName: &cpuName, UptimeSec: &up}
	out := FromSysstat(in)
	if p := CheckStats(&out); p != "" {
		t.Fatalf("取樣轉出來的一定要合格：%s（%+v）", p, out)
	}
	if len(out.Disks) != 2 || out.Disks[0].Name != "/" || out.Disks[1].Name != "/Volumes/資料" || out.Disks[1].Used != 10 {
		t.Fatalf("磁碟是掛載點、已用夾在總量內、壞的略過：%+v", out.Disks)
	}
	if out.Gpus != nil || out.CPUTemp != nil || out.CPUTempSource != nil || out.Cores != nil {
		t.Fatalf("沒有的欄位要省略：%+v", out)
	}
	// 線上：沒有的欄位不出現
	b := mustJSON(out)
	for _, k := range []string{"gpus", "cpuTemp", "cpuTempSource", "xfers", "rttMs"} {
		if strings.Contains(b, `"`+k+`"`) {
			t.Errorf("%s 應該省略：%s", k, b)
		}
	}
}

func TestWebViewShapes(t *testing.T) {
	s := okStats()
	id := "d_x"
	v := WebView(&id, false, nil, 7, -5, s)
	if v["id"] != &id || v["self"] != false || v["ageMs"] != int64(0) || v["name"] != (*string)(nil) {
		t.Fatalf("view：%v", v)
	}
	if g, _ := v["gpus"].([]map[string]any); g == nil || len(g) != 0 {
		t.Fatalf("沒有顯示卡要是空陣列：%v", v["gpus"])
	}
	if _, ok := v["xfers"]; ok {
		t.Fatal("沒有接收時不帶 xfers")
	}
	s.Xfers = []XferStats{{ID: "a", Name: "n", Size: 2, Done: 1, State: "receiving"}}
	if _, ok := WebView(&id, false, nil, 1, 1, s)["xfers"]; !ok {
		t.Fatal("有接收要帶 xfers")
	}
	h := HubWebView(HubStatsEntry{Name: "hub", Seq: 3, Stats: s, Devices: 2, Browsers: 1, Desk: true}, 10)
	for _, k := range []string{"id", "self", "rttMs"} {
		if _, ok := h[k]; ok {
			t.Errorf("hub 不該有 %s", k)
		}
	}
	if h["devices"] != 2 || h["browsers"] != 1 || h["desk"] != true || h["ageMs"] != int64(10) {
		t.Fatalf("hub view：%v", h)
	}
}

func TestStatsPublishInterval(t *testing.T) {
	if StatsPublishInterval(true) != StatsWatchedEvery || StatsPublishInterval(false) != StatsIdleEvery || StatsWatchedEvery >= StatsIdleEvery {
		t.Fatal("有人看 2 秒、沒人 10 秒")
	}
	if RttMs(-1) != 0 || RttMs(1500*1000) != 2 || RttMs(1<<62) != StatsMaxRttMs {
		t.Fatal("rtt 進位與夾上限")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
