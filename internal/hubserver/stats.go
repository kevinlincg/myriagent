package hubserver

import (
	"encoding/json"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
	"github.com/kevinlincg/myriagent/internal/sysstat"
)

// 各電腦的即時狀態（stat1；docs/sync-protocol.md 14.8；C# DeviceStatsBoard、DeviceStatsFanout、HubStatsSampler、DeviceHub.Stats、
// BrowserGateway.Stats）：每條已證明的裝置連線最新的一筆，只在記憶體（重啟就沒了，電腦 2～10 秒內會再送），不寫資料庫、不稽核。
//   - 同一條連線兩次至少隔 1 秒，更密的不收（照樣記 watch、回 watched）。
//   - 連線斷了、不再是這台的現行連線，或 35 秒沒送就拿掉。
//   - 有人在看＝其他電腦最後一次送的 watch 是 true，或有瀏覽器開著電腦狀態（monitor）。
//   - 每秒（gateway tick）最多發布一份；送 StatsUpdate 給在看的電腦、deviceStats 給開著面板的瀏覽器連線。
//   - 伺服器主機自己的負載（internal/sysstat）只在有人在看時每 2 秒取一次，沒人看時不取樣。
// 另外 Go 版自己的 DevicesUpdate：把裝置名冊（網頁的 DeviceView）送給桌面，變了才送。

// ---- 看板 ----

type statsSlot struct {
	conn       *deviceConn
	deviceID   string
	stats      *syncproto.DeviceStats
	receivedAt time.Time
	seq        int64
	watch      bool
}

// statsBoard：自己的鎖（裝置的呼叫不持有 g.mu）；now 測試可以換成假時鐘
type statsBoard struct {
	mu      sync.Mutex
	slots   map[*deviceConn]*statsSlot
	seq     int64
	changes int64
	now     func() time.Time
}

func newStatsBoard() *statsBoard {
	return &statsBoard{slots: map[*deviceConn]*statsSlot{}, now: time.Now}
}

// publish 收一筆（呼叫端已檢查格式與功能）。回傳：收下了嗎（太密的不收）、現在有沒有別人在看（其他電腦或瀏覽器）
func (b *statsBoard) publish(c *deviceConn, deviceID string, st *syncproto.DeviceStats, watch, browserWatching bool) (accepted, watched bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	sl := b.slots[c]
	if sl == nil {
		sl = &statsSlot{conn: c, deviceID: deviceID}
		b.slots[c] = sl
	}
	startedWatching := watch && !sl.watch
	sl.watch = watch
	accepted = sl.stats == nil || now.Sub(sl.receivedAt) >= syncproto.StatsMinPublishGap
	if accepted {
		sl.stats, sl.receivedAt = st, now
		b.seq++
		sl.seq = b.seq
	}
	if accepted || startedWatching {
		b.changes++
	}
	for _, o := range b.slots {
		if o.watch && o.deviceID != deviceID {
			return accepted, true
		}
	}
	return accepted, browserWatching
}

func (b *statsBoard) remove(c *deviceConn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.slots[c]; ok {
		delete(b.slots, c)
		b.changes++
	}
}

// expireStale：拿掉 35 秒沒送的連線
func (b *statsBoard) expireStale() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for c, s := range b.slots {
		if s.stats == nil || now.Sub(s.receivedAt) > syncproto.StatsStaleAfter {
			delete(b.slots, c)
			b.changes++
		}
	}
}

// keep：只留 f 回 true 的連線（不是現行連線的丟掉）
func (b *statsBoard) keep(f func(c *deviceConn) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.slots {
		if !f(c) {
			delete(b.slots, c)
			b.changes++
		}
	}
}

func (b *statsBoard) changeCount() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.changes
}

func (b *statsBoard) anyWatching() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.slots {
		if s.watch {
			return true
		}
	}
	return false
}

func (b *statsBoard) watchingConns() []*deviceConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*deviceConn
	for c, s := range b.slots {
		if s.watch {
			out = append(out, c)
		}
	}
	return out
}

// snapshot：每台一筆（最後收下的那條連線）、依 deviceId 排序、最多 256 台；ageMs 是到現在的經過時間（伺服器自己的時鐘）
func (b *statsBoard) snapshot() []syncproto.DeviceStatsEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	best := map[string]*statsSlot{}
	for _, s := range b.slots {
		if s.stats == nil {
			continue
		}
		if cur := best[s.deviceID]; cur == nil || s.seq > cur.seq {
			best[s.deviceID] = s
		}
	}
	out := make([]syncproto.DeviceStatsEntry, 0, len(best))
	for id, s := range best {
		out = append(out, syncproto.DeviceStatsEntry{DeviceID: id, Seq: s.seq, AgeMs: max(0, now.Sub(s.receivedAt).Milliseconds()), Stats: *s.stats})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	if len(out) > syncproto.StatsMaxDevices {
		out = out[:syncproto.StatsMaxDevices]
	}
	return out
}

// ---- 一個閘道的狀態 ----

// statsSnapshot：發布的一份（版本每次發布＋1）
type statsSnapshot struct {
	version int64
	entries []syncproto.DeviceStatsEntry
	hub     *syncproto.HubStatsEntry
	web     map[string]any // 瀏覽器的 deviceStats 訊息（每一份只組一次）
}

type browserMon struct{ seen int64 }

// hubStats：除了 board 與 browserWatch，其餘欄位都在 g.mu 底下
type hubStats struct {
	board        *statsBoard
	browserWatch atomic.Int32

	browsers         map[*browserConn]*browserMon
	publishedChanges int64
	snapshot         *statsSnapshot
	sent             map[*deviceConn]int64

	name        string
	sampler     *sysstat.Sampler
	sampling    bool
	lastAttempt time.Time
	hubStats    *syncproto.DeviceStats
	hubTakenAt  time.Time
	hubSeq      int64
	hubDirty    bool
	hubSampleFn func() syncproto.DeviceStats // 測試換成假的

	rosterJSON string
}

var hubStatsByGateway sync.Map // *gateway → *hubStats

func statsOf(g *gateway) *hubStats {
	if v, ok := hubStatsByGateway.Load(g); ok {
		return v.(*hubStats)
	}
	hn, _ := os.Hostname()
	if i := strings.IndexByte(hn, '.'); i > 0 {
		hn = hn[:i]
	}
	if hn == "" || strings.EqualFold(hn, "localhost") {
		if u, err := url.Parse(g.s.cfg.PublicOrigin); err == nil && u.Hostname() != "" {
			hn = u.Hostname()
		}
	}
	hs := &hubStats{board: newStatsBoard(), browsers: map[*browserConn]*browserMon{}, sent: map[*deviceConn]int64{},
		name: syncproto.MachineLabel(hn, syncproto.StatsMaxHubNameLength, "MyriagentHub")}
	v, _ := hubStatsByGateway.LoadOrStore(g, hs)
	return v.(*hubStats)
}

func (c *deviceConn) hasFeature(name string) bool {
	if c.hello == nil || !c.proven {
		return false
	}
	for _, f := range c.hello.Features {
		if f == name {
			return true
		}
	}
	return false
}

func init() {
	registerDeviceCall(syncproto.MStatsPublish, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		if !c.hasFeature(syncproto.FeatureStat1) {
			return nil, syncproto.CodeError("invalid")
		}
		var req syncproto.StatsPublish
		if json.Unmarshal(data, &req) != nil {
			return nil, syncproto.CodeError("invalid")
		}
		if p := syncproto.CheckStats(&req.Stats); p != "" {
			logf("電腦 %s 的 StatsPublish 不合格：%s", c.id, p)
			return nil, syncproto.CodeError("invalid")
		}
		hs := statsOf(g)
		_, watched := hs.board.publish(c, c.id, &req.Stats, req.Watch, hs.browserWatch.Load() > 0)
		return syncproto.StatsPublishResult{Watched: watched}, nil
	})
	registerBrowserCmd("monitor", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		on, ok := cmd["on"].(bool)
		if !ok {
			return cmdResult{Error: "invalid"}
		}
		statsOf(g).setMonitor(g, bc, on)
		return cmdResult{Accepted: true}
	})
	registerGoneHook(func(g *gateway, c *deviceConn) {
		hs := statsOf(g)
		hs.board.remove(c)
		delete(hs.sent, c)
	})
	registerProvenHook(func(g *gateway, c *deviceConn) {
		if c.hasFeature(syncproto.FeatureRoster1) {
			c.enqueue(syncproto.MDevicesUpdate, syncproto.DevicesUpdate{Devices: g.deviceViews()})
		}
	})
	registerGatewayTick(func(g *gateway, now time.Time) { statsOf(g).tick(g, now) })
}

// setMonitor：monitor 指令（持有 g.mu）。開啟時一律當成新的訂閱（網頁每則 init 之後都會再送一次）：有已發布的一份就立刻送
func (hs *hubStats) setMonitor(g *gateway, bc *browserConn, on bool) {
	if !on {
		delete(hs.browsers, bc)
		hs.browserWatch.Store(int32(len(hs.browsers)))
		return
	}
	hs.browsers[bc] = &browserMon{}
	hs.browserWatch.Store(int32(len(hs.browsers)))
	hs.maybeSample(g, time.Now())
	if hs.snapshot != nil {
		hs.browsers[bc].seen = hs.snapshot.version
		bc.send(hs.snapshot.web)
	}
}

// maybeSample：有人在看而且該取樣了就在背景取一次（持有 g.mu；取樣自己不持鎖）
func (hs *hubStats) maybeSample(g *gateway, now time.Time) {
	if hs.sampling || !(hs.board.anyWatching() || hs.browserWatch.Load() > 0) {
		return
	}
	if !hs.lastAttempt.IsZero() && now.Sub(hs.lastAttempt) < syncproto.StatsHubSampleEach-100*time.Millisecond {
		return
	}
	hs.sampling, hs.lastAttempt = true, now
	go func() {
		var st syncproto.DeviceStats
		if hs.hubSampleFn != nil {
			st = hs.hubSampleFn()
		} else {
			if hs.sampler == nil {
				hs.sampler = sysstat.NewSampler()
			}
			st = syncproto.FromSysstat(hs.sampler.Sample())
			st.RttMs = nil
		}
		g.mu.Lock()
		hs.hubSeq++
		hs.hubStats, hs.hubTakenAt, hs.hubDirty, hs.sampling = &st, time.Now(), true, false
		g.mu.Unlock()
	}()
}

// tick：每秒一次（持有 g.mu）：清掉不在的、必要時取樣主機、有變就發布新的一份並送出；名冊變了送 DevicesUpdate
func (hs *hubStats) tick(g *gateway, now time.Time) {
	for bc := range hs.browsers {
		if _, ok := g.browsers[bc]; !ok || bc.closed {
			delete(hs.browsers, bc)
		}
	}
	hs.browserWatch.Store(int32(len(hs.browsers)))
	hs.board.keep(func(c *deviceConn) bool {
		d := g.devices[c.id]
		return d != nil && d.conn == c
	})
	hs.board.expireStale()
	hs.maybeSample(g, now)
	hs.fanout(g)
	hs.roster(g)
}

func (hs *hubStats) fanout(g *gateway) {
	watching := hs.board.anyWatching() || len(hs.browsers) > 0
	changes := hs.board.changeCount()
	if changes != hs.publishedChanges || hs.hubDirty || (hs.snapshot == nil && watching) {
		hs.publishedChanges, hs.hubDirty = changes, false
		snap := &statsSnapshot{version: 1, entries: hs.board.snapshot()}
		if hs.snapshot != nil {
			snap.version = hs.snapshot.version + 1
		}
		if hs.hubStats != nil {
			online := 0
			for _, d := range g.devices {
				if d.online() && d.row.RevokedAt == 0 {
					online++
				}
			}
			snap.hub = &syncproto.HubStatsEntry{Name: hs.name, Seq: hs.hubSeq, AgeMs: max(0, time.Since(hs.hubTakenAt).Milliseconds()),
				Stats: *hs.hubStats, Devices: online, Browsers: len(g.browsers)}
		}
		devs := make([]map[string]any, 0, len(snap.entries))
		for _, e := range snap.entries {
			id := e.DeviceID
			devs = append(devs, syncproto.WebView(&id, false, nil, e.Seq, e.AgeMs, e.Stats))
		}
		var hub any
		if snap.hub != nil {
			hub = syncproto.HubWebView(*snap.hub, snap.hub.AgeMs)
		}
		snap.web = map[string]any{"type": "deviceStats", "devices": devs, "hub": hub}
		hs.snapshot = snap
	}
	snap := hs.snapshot
	if snap == nil {
		return
	}
	cur := hs.board.watchingConns()
	live := map[*deviceConn]bool{}
	for _, c := range cur {
		live[c] = true
		if hs.sent[c] == snap.version || !c.hasFeature(syncproto.FeatureStat1) {
			continue
		}
		hs.sent[c] = snap.version
		c.enqueue(syncproto.MStatsUpdate, syncproto.StatsUpdate{Devices: snap.entries, Hub: snap.hub})
	}
	for c := range hs.sent {
		if !live[c] {
			delete(hs.sent, c)
		}
	}
	for bc, m := range hs.browsers {
		if bc.inited && m.seen != snap.version {
			m.seen = snap.version
			bc.send(snap.web)
		}
	}
}

// roster：裝置名冊（DeviceView）變了才整份送給宣告 roster1 的電腦
func (hs *hubStats) roster(g *gateway) {
	b, err := json.Marshal(g.deviceViews())
	if err != nil || string(b) == hs.rosterJSON {
		return
	}
	hs.rosterJSON = string(b)
	msg := syncproto.DevicesUpdate{Devices: g.deviceViews()}
	for _, d := range g.devices {
		if d.conn != nil && d.conn.hasFeature(syncproto.FeatureRoster1) {
			d.conn.enqueue(syncproto.MDevicesUpdate, msg)
		}
	}
}
