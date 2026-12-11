package syncproto

import (
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kevinlincg/myriagent/internal/sysstat"
)

// 各電腦的即時狀態（stat1；docs/sync-protocol.md 14.8，C# Sync/DeviceStatsMessages.cs、DeviceStatsRules.cs）：給人看的即時資料，
// 不寫進任何持久資料、伺服器只放在記憶體，可以合併、可以丟。時間不跨電腦比較：伺服器以自己收到的時間算「這筆樣本已經多舊」（ageMs）。
// 另有 Go 版自己的 DevicesUpdate（裝置名冊給桌面；C# 的桌面從目錄／信任名冊拿）。

// 方法與功能旗標
const (
	MStatsPublish  = "StatsPublish"  // 電腦 → 伺服器（call）：{stats, watch} → {watched}
	MStatsUpdate   = "StatsUpdate"   // 伺服器 → 電腦（msg）：在線電腦的最新狀態，整份取代
	MDevicesUpdate = "DevicesUpdate" // 伺服器 → 電腦（msg）：裝置名冊（網頁的 DeviceView 陣列），整份取代

	FeatureStat1   = "stat1"
	FeatureRoster1 = "roster1"
)

func init() {
	RegisterFeature(FeatureStat1)
	RegisterFeature(FeatureRoster1)
}

// 上限與頻率（DeviceStatsRules）
const (
	StatsMaxDisks          = 8
	StatsMaxDiskNameLength = 16
	StatsMaxCPUNameLength  = 80
	StatsMaxCores          = 4096
	StatsMaxGpus           = 8
	StatsMaxXfers          = 32 // 預留給檔案傳輸（W2-XFER）：接收中與剛收完的檔
	StatsMaxXferName       = 255
	StatsMaxGpuNameLength  = 80
	StatsMinCPUTemp        = -50.0
	StatsMaxCPUTemp        = 150.0
	StatsMaxTempSourceLen  = 16
	StatsMaxRttMs          = 600_000
	StatsMaxBytes          = int64(1) << 60
	StatsMaxRate           = int64(1) << 50
	StatsMaxUptimeSec      = int64(100 * 365 * 24 * 3600)
	StatsMaxDevices        = 256
	StatsMaxHubNameLength  = 64
	StatsMaxHubConnections = 1_000_000
	StatsMaxUploadIDLength = 64

	StatsMinPublishGap = time.Second       // 伺服器：同一條連線兩次至少隔多久，更密的不採用、照樣回 watched
	StatsStaleAfter    = 35 * time.Second  // 伺服器：一台多久沒送就從看板拿掉
	StatsFanoutEvery   = time.Second       // StatsUpdate／瀏覽器 deviceStats 的最小間隔
	StatsWatchedEvery  = 2 * time.Second   // 有人在看時多久送一次
	StatsIdleEvery     = 10 * time.Second  // 沒人在看時多久送一次
	StatsHubSampleEach = StatsWatchedEvery // 有人在看時伺服器主機多久取樣一次
)

// StatsPublishInterval：這次送完之後多久再送（伺服器上一次回 watched 才用短的）
func StatsPublishInterval(watched bool) time.Duration {
	if watched {
		return StatsWatchedEvery
	}
	return StatsIdleEvery
}

// DeviceStats 是一台電腦這一刻的狀態；值是 nil 的欄位在線上省略（磁碟一定要有，可以是空陣列）。
// CPU 是全部核心的平均使用率（0～100）；記憶體、磁碟是位元組；NetRx／NetTx 是每秒位元組；
// RttMs 是這台和伺服器上一次 StatsPublish 的往返時間；GPU 與溫度 macOS／Linux 讀不到時省略
type DeviceStats struct {
	Hardware *sysstat.Hardware `json:"hardware,omitempty"`

	CPU           float64     `json:"cpu"`
	MemUsed       int64       `json:"memUsed"`
	MemTotal      int64       `json:"memTotal"`
	Disks         []DiskStats `json:"disks"`
	NetRx         int64       `json:"netRx"`
	NetTx         int64       `json:"netTx"`
	RttMs         *int        `json:"rttMs,omitempty"`
	Cores         *int        `json:"cores,omitempty"`
	CPUName       *string     `json:"cpuName,omitempty"`
	UptimeSec     *int64      `json:"uptimeSec,omitempty"`
	Gpus          []GpuStats  `json:"gpus,omitempty"`
	CPUTemp       *float64    `json:"cpuTemp,omitempty"`
	CPUTempSource *string     `json:"cpuTempSource,omitempty"`
	Xfers         []XferStats `json:"xfers,omitempty"`
}

// DiskStats：一個磁碟（Go 版是掛載點，例如 / 或 /Volumes/Data，不是磁碟機代號）
type DiskStats struct {
	Name  string `json:"name"`
	Used  int64  `json:"used"`
	Total int64  `json:"total"`
}

// GpuStats：一張顯示卡
type GpuStats struct {
	Name     string  `json:"name"`
	Util     float64 `json:"util"`
	MemUsed  *int64  `json:"memUsed,omitempty"`
	MemTotal *int64  `json:"memTotal,omitempty"`
}

// XferStats：這台正在接收或剛收完的檔（預留給 W2-XFER；現在沒有人填）
type XferStats struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Size  int64   `json:"size"`
	Done  int64   `json:"done"`
	State string  `json:"state"` // receiving／saved／failed
	Saved *string `json:"saved,omitempty"`
}

// StatsPublish：電腦 → 伺服器；Watch＝這台現在有畫面要看其他電腦（要收 StatsUpdate）
type StatsPublish struct {
	Stats DeviceStats `json:"stats"`
	Watch bool        `json:"watch"`
}

// StatsPublishResult：Watched＝現在有別人在看（其他電腦或瀏覽器），電腦照它決定多久送一次
type StatsPublishResult struct {
	Watched bool `json:"watched"`
}

// DeviceStatsEntry：看板上的一台；Seq 同一台變了才是新樣本，AgeMs 是伺服器送出時這筆樣本已經多舊
type DeviceStatsEntry struct {
	DeviceID string      `json:"deviceId"`
	Seq      int64       `json:"seq"`
	AgeMs    int64       `json:"ageMs"`
	Stats    DeviceStats `json:"stats"`
}

// HubStatsEntry：伺服器主機自己的負載（stats 的 rttMs 一律省略）；Devices 是在線電腦數、Browsers 是瀏覽器連線數
type HubStatsEntry struct {
	Name     string      `json:"name"`
	Seq      int64       `json:"seq"`
	AgeMs    int64       `json:"ageMs"`
	Stats    DeviceStats `json:"stats"`
	Devices  int         `json:"devices"`
	Browsers int         `json:"browsers"`
	Desk     bool        `json:"desk,omitempty"`
}

// StatsUpdate：伺服器 → 電腦：在線電腦的最新狀態（含收件的這台自己，電腦略過），整份取代
type StatsUpdate struct {
	Devices []DeviceStatsEntry `json:"devices"`
	Hub     *HubStatsEntry     `json:"hub,omitempty"`
}

// DevicesUpdate：裝置名冊（網頁的 DeviceView，由伺服器組好；self 由收件的電腦自己標）
type DevicesUpdate struct {
	Devices []map[string]any `json:"devices"`
}

// statsClean：同 C# 的 LabelRules.IsClean：已經是清理過的樣子（不空、不含控制字元、不超過 max 字）
func statsClean(s string, max int) bool { return s != "" && CleanLabel(s, max) == s }

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// CheckStats：格式與範圍（伺服器收件、電腦收 StatsUpdate 共用）；回空字串＝合格，否則是說明
func CheckStats(s *DeviceStats) string {
	if s != nil && !sysstat.ValidateHardware(s.Hardware) {
		return "hardware 不正確"
	}
	if s == nil {
		return "沒有內容"
	}
	if !finite(s.CPU) || s.CPU < 0 || s.CPU > 100 {
		return "cpu 不在 0～100"
	}
	if s.MemTotal <= 0 || s.MemTotal > StatsMaxBytes || s.MemUsed < 0 || s.MemUsed > s.MemTotal {
		return "記憶體不正確"
	}
	if s.Disks == nil || len(s.Disks) > StatsMaxDisks {
		return "disks 不正確"
	}
	for _, d := range s.Disks {
		if !statsClean(d.Name, StatsMaxDiskNameLength) {
			return "磁碟名稱不正確"
		}
		if d.Total <= 0 || d.Total > StatsMaxBytes || d.Used < 0 || d.Used > d.Total {
			return "磁碟容量不正確"
		}
	}
	if s.NetRx < 0 || s.NetRx > StatsMaxRate || s.NetTx < 0 || s.NetTx > StatsMaxRate {
		return "網路速率不正確"
	}
	if s.RttMs != nil && (*s.RttMs < 0 || *s.RttMs > StatsMaxRttMs) {
		return "rttMs 不正確"
	}
	if s.Cores != nil && (*s.Cores < 1 || *s.Cores > StatsMaxCores) {
		return "cores 不正確"
	}
	if s.CPUName != nil && !statsClean(*s.CPUName, StatsMaxCPUNameLength) {
		return "cpuName 不正確"
	}
	if s.UptimeSec != nil && (*s.UptimeSec < 0 || *s.UptimeSec > StatsMaxUptimeSec) {
		return "uptimeSec 不正確"
	}
	if len(s.Gpus) > StatsMaxGpus {
		return "gpus 不正確"
	}
	for i := range s.Gpus {
		if p := checkGpu(&s.Gpus[i]); p != "" {
			return p
		}
	}
	if s.CPUTemp != nil && (!finite(*s.CPUTemp) || *s.CPUTemp < StatsMinCPUTemp || *s.CPUTemp > StatsMaxCPUTemp) {
		return "cpuTemp 不正確"
	}
	if s.CPUTempSource != nil && !statsClean(*s.CPUTempSource, StatsMaxTempSourceLen) {
		return "cpuTempSource 不正確"
	}
	if len(s.Xfers) > StatsMaxXfers {
		return "xfers 不正確"
	}
	for i := range s.Xfers {
		if p := checkXfer(&s.Xfers[i]); p != "" {
			return p
		}
	}
	return ""
}

func checkGpu(g *GpuStats) string {
	if !statsClean(g.Name, StatsMaxGpuNameLength) {
		return "GPU 名稱不正確"
	}
	if !finite(g.Util) || g.Util < 0 || g.Util > 100 {
		return "GPU 使用率不在 0～100"
	}
	if (g.MemUsed == nil) != (g.MemTotal == nil) ||
		(g.MemTotal != nil && (*g.MemTotal <= 0 || *g.MemTotal > StatsMaxBytes || *g.MemUsed < 0 || *g.MemUsed > *g.MemTotal)) {
		return "GPU 記憶體不正確"
	}
	return ""
}

// isUploadID：同 C# 的 UploadIdRules（1～64 字、英數與 _-）
func isUploadID(id string) bool {
	if id == "" || len(id) > StatsMaxUploadIDLength {
		return false
	}
	for _, r := range id {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func checkXfer(x *XferStats) string {
	if !isUploadID(x.ID) {
		return "xfers 的 id 不正確"
	}
	if !statsClean(x.Name, StatsMaxXferName) {
		return "xfers 的名稱不正確"
	}
	if x.Size < 0 || x.Size > StatsMaxBytes || x.Done < 0 || x.Done > x.Size {
		return "xfers 的大小不正確"
	}
	switch x.State {
	case "receiving", "saved", "failed":
	default:
		return "xfers 的狀態不正確"
	}
	if x.Saved != nil && (x.State != "saved" || !statsClean(*x.Saved, StatsMaxXferName)) {
		return "xfers 的存檔名稱不正確"
	}
	return ""
}

// CheckStatsUpdate：電腦收到的 StatsUpdate：最多 256 台、deviceId 格式正確不重複、seq 與 ageMs 不是負的、每台的狀態合格；回空字串＝合格
func CheckStatsUpdate(u *StatsUpdate) string {
	if u == nil || u.Devices == nil || len(u.Devices) > StatsMaxDevices {
		return "devices 不正確"
	}
	seen := map[string]bool{}
	for i := range u.Devices {
		e := &u.Devices[i]
		if !IsDeviceID(e.DeviceID) || seen[e.DeviceID] {
			return "deviceId 不正確或重複"
		}
		seen[e.DeviceID] = true
		if e.Seq < 0 || e.AgeMs < 0 {
			return "seq 或 ageMs 不正確"
		}
		if p := CheckStats(&e.Stats); p != "" {
			return p
		}
	}
	if h := u.Hub; h != nil {
		if !statsClean(h.Name, StatsMaxHubNameLength) || h.Seq < 0 || h.AgeMs < 0 ||
			h.Devices < 0 || h.Devices > StatsMaxHubConnections || h.Browsers < 0 || h.Browsers > StatsMaxHubConnections {
			return "hub 不正確"
		}
		if p := CheckStats(&h.Stats); p != "" {
			return "hub：" + p
		}
	}
	return ""
}

// FromSysstat：internal/sysstat 的取樣轉成 DeviceStats（磁碟是掛載點；沒有的欄位省略）。
// 名稱已由 sysstat 清理；這裡再把磁碟數、數值夾進範圍，讓取樣結果一定通得過 CheckStats
func FromSysstat(st sysstat.Stats) DeviceStats {
	out := DeviceStats{CPU: math.Max(0, math.Min(100, st.CPU)), MemUsed: st.MemUsed, MemTotal: st.MemTotal,
		Disks: []DiskStats{}, NetRx: max(0, min(st.NetRx, StatsMaxRate)), NetTx: max(0, min(st.NetTx, StatsMaxRate))}
	if sysstat.ValidateHardware(st.Hardware) {
		out.Hardware = st.Hardware
	}
	if !finite(st.CPU) {
		out.CPU = 0
	}
	if out.MemTotal <= 0 {
		out.MemUsed, out.MemTotal = 0, 1
	}
	out.MemTotal = min(out.MemTotal, StatsMaxBytes)
	out.MemUsed = max(0, min(out.MemUsed, out.MemTotal))
	for _, d := range st.Disks {
		if len(out.Disks) >= StatsMaxDisks {
			break
		}
		if d.Total > 0 && d.Total <= StatsMaxBytes && statsClean(d.Name, StatsMaxDiskNameLength) {
			out.Disks = append(out.Disks, DiskStats{Name: d.Name, Used: max(0, min(d.Used, d.Total)), Total: d.Total})
		}
	}
	if st.Cores >= 1 && st.Cores <= StatsMaxCores {
		c := st.Cores
		out.Cores = &c
	}
	if st.CPUName != nil && statsClean(*st.CPUName, StatsMaxCPUNameLength) {
		n := *st.CPUName
		out.CPUName = &n
	}
	if st.UptimeSec != nil && *st.UptimeSec >= 0 && *st.UptimeSec <= StatsMaxUptimeSec {
		u := *st.UptimeSec
		out.UptimeSec = &u
	}
	return out
}

// RttMs：往返時間（毫秒，無條件進位、至少 0）夾在上限以內
func RttMs(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	ms := int(math.Ceil(float64(d) / float64(time.Millisecond)))
	return min(StatsMaxRttMs, ms)
}

// MachineLabel：電腦名稱清理成合格的標籤（超過長度或清理後是空的回 fallback）
func MachineLabel(name string, max int, fallback string) string {
	if c := CleanLabel(strings.TrimSpace(name), max); c != "" && utf8.RuneCountInString(c) <= max {
		return c
	}
	return fallback
}

// WebView：網頁的 DeviceStatsView（web-protocol 的 deviceStats；桌面與伺服器的瀏覽器閘道共用）。
// id 是 deviceId（桌面未配對時 nil），name 只有這台帶；沒有的 gpus 是空陣列、cpuTemp 是 null
func WebView(id *string, self bool, name *string, seq, ageMs int64, s DeviceStats) map[string]any {
	disks := make([]map[string]any, 0, len(s.Disks))
	for _, d := range s.Disks {
		disks = append(disks, map[string]any{"name": d.Name, "used": d.Used, "total": d.Total})
	}
	gpus := make([]map[string]any, 0, len(s.Gpus))
	for _, g := range s.Gpus {
		gpus = append(gpus, map[string]any{"name": g.Name, "util": g.Util, "memUsed": g.MemUsed, "memTotal": g.MemTotal})
	}
	v := map[string]any{
		"id": id, "self": self, "name": name, "seq": seq, "ageMs": max(0, ageMs),
		"cpu": s.CPU, "cores": s.Cores, "cpuName": s.CPUName, "memUsed": s.MemUsed, "memTotal": s.MemTotal,
		"disks": disks, "netRx": s.NetRx, "netTx": s.NetTx, "rttMs": s.RttMs, "uptimeSec": s.UptimeSec,
		"hardware": s.Hardware, "gpus": gpus, "cpuTemp": s.CPUTemp, "cpuTempSource": s.CPUTempSource,
	}
	if len(s.Xfers) > 0 {
		xs := make([]map[string]any, 0, len(s.Xfers))
		for _, x := range s.Xfers {
			xs = append(xs, map[string]any{"id": x.ID, "name": x.Name, "size": x.Size, "done": x.Done, "state": x.State, "saved": x.Saved})
		}
		v["xfers"] = xs
	}
	return v
}

// HubWebView：網頁的 HubStatsView（deviceStats 的 hub）：沒有 id、self、rttMs，多 devices、browsers（伺服器那台能遠端桌面時多 desk）
func HubWebView(h HubStatsEntry, ageMs int64) map[string]any {
	name := h.Name
	v := WebView(nil, false, &name, h.Seq, ageMs, h.Stats)
	delete(v, "id")
	delete(v, "self")
	delete(v, "rttMs")
	v["devices"] = h.Devices
	v["browsers"] = h.Browsers
	if h.Desk {
		v["desk"] = true
	}
	return v
}
