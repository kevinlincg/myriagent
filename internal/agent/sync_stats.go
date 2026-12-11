package agent

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
	"github.com/kevinlincg/myriagent/internal/sysstat"
)

// 各電腦的即時狀態（stat1；docs/sync-protocol.md 14.8；C# SyncCoordinator.Stats.cs、SyncEngine.Stats.cs）：
// 連上之後立刻送一次 StatsPublish（這台的 CPU、記憶體、磁碟、網路與上一次量到的往返時間），之後依伺服器回的 watched 與這台的面板決定間隔
// （有人在看 2 秒、沒人 10 秒）；面板剛打開時立刻再送一次（watch 變 true，伺服器下一份就送過來）。同時只有一個呼叫在途。
// 往返時間＝這次呼叫從送出到回應的經過時間，下一次送出時帶上、也顯示在這台的卡片上。
// 收到的 StatsUpdate 以 CheckStatsUpdate 檢查（不合格整則略過）後整份存起來，由電腦狀態面板（sysstatus.go 的 deviceStats）合併顯示；
// 連線丟掉時清空、往返時間清掉。狀態是給人看的即時資料：伺服器回 invalid 只記錄、不重連。

// statsMaxAge：面板開著時每秒取樣，送出時用不超過這麼舊的那一份
const statsMaxAge = 1500 * time.Millisecond

// statsState：一個中樞的遠端狀態（桌面的電腦狀態面板與同步連線之間）
type statsState struct {
	mu       sync.Mutex
	selfID   string // 配對後這台的 deviceId（連過線才知道；解除配對清空）
	remote   []syncproto.DeviceStatsEntry
	hub      *syncproto.HubStatsEntry
	at       time.Time // 收到 remote／hub 的時間（算 ageMs 用）
	rtt      *int
	received int64 // 收到幾份 StatsUpdate（測試用）
	roster   []map[string]any

	kick chan struct{}

	// 每個中樞獨立的送出間隔；零值沿用協定預設，測試在連線前設定。
	watchedEvery time.Duration
	idleEvery    time.Duration

	sampleMu sync.Mutex
	sampler  *sysstat.Sampler
}

var statsStates sync.Map // *Hub → *statsState

func statsOf(h *Hub) *statsState {
	if v, ok := statsStates.Load(h); ok {
		return v.(*statsState)
	}
	v, _ := statsStates.LoadOrStore(h, &statsState{kick: make(chan struct{}, 1)})
	return v.(*statsState)
}

// statsKick：這台的面板開了或關了：叫同步連線立刻送一次（任何執行緒）
func statsKick(h *Hub) {
	select {
	case statsOf(h).kick <- struct{}{}:
	default:
	}
}

var statsXferSources []func(h *Hub) []syncproto.XferStats

// registerStatsXfers 登記「這台正在接收的檔」的來源（W2-XFER 在 init() 裡呼叫）：回傳的筆數與內容照 CheckStats 的規則，
// 不合格的整份狀態不送。在連線的 goroutine 裡呼叫，不持有 h.mu
func registerStatsXfers(f func(h *Hub) []syncproto.XferStats) {
	statsXferSources = append(statsXferSources, f)
}

func init() {
	registerSyncMsg(syncproto.MStatsUpdate, func(s *syncer, conn *syncConn, data json.RawMessage) {
		if !conn.features[syncproto.FeatureStat1] {
			return
		}
		var u syncproto.StatsUpdate
		if json.Unmarshal(data, &u) != nil {
			log.Printf("同步：StatsUpdate 格式不對，略過")
			return
		}
		if p := syncproto.CheckStatsUpdate(&u); p != "" {
			log.Printf("同步：伺服器送來格式不合格的 StatsUpdate，略過（%s）", p)
			return
		}
		st := statsOf(s.h)
		st.mu.Lock()
		st.remote, st.hub, st.at = u.Devices, u.Hub, time.Now()
		st.received++
		st.mu.Unlock()
	})
	registerSyncOnline(func(ctx context.Context, s *syncer, conn *syncConn) error {
		go s.statsLoop(ctx, conn)
		return nil
	})
}

// monitorWatching：這台有視窗開著電腦狀態面板（任何執行緒，自己取 h.mu）
func (h *Hub) monitorWatching() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for v := range h.monitor().views {
		if !v.closed {
			return true
		}
	}
	return false
}

// statsSample：這台現在的狀態：面板開著時用中樞每秒取的那一份（不超過 1.5 秒舊），否則自己取（距上一次的平均）
func (h *Hub) statsSample() sysstat.Stats {
	h.mu.Lock()
	m := h.monitor()
	if m.latest != nil && time.Since(m.latest.takenAt) <= statsMaxAge {
		st := m.latest.stats
		h.mu.Unlock()
		return st
	}
	sample := m.sample
	h.mu.Unlock()
	st := statsOf(h)
	st.sampleMu.Lock()
	defer st.sampleMu.Unlock()
	if sample == nil {
		if st.sampler == nil {
			st.sampler = sysstat.NewSampler()
		}
		sample = st.sampler.Sample
	}
	return sample()
}

// statsLoop：一條連線的送出迴圈（連線的 goroutine 之外另開；連線結束時清掉遠端的狀態與名冊的在線）
func (s *syncer) statsLoop(ctx context.Context, conn *syncConn) {
	h := s.h
	st := statsOf(h)
	st.mu.Lock()
	st.selfID = conn.deviceID
	watchedEvery, idleEvery := st.watchedEvery, st.idleEvery
	st.mu.Unlock()
	if watchedEvery <= 0 {
		watchedEvery = syncproto.StatsWatchedEvery
	}
	if idleEvery <= 0 {
		idleEvery = syncproto.StatsIdleEvery
	}
	defer func() {
		st.mu.Lock()
		st.remote, st.hub, st.rtt = nil, nil, nil
		st.mu.Unlock()
		s.rosterOffline()
	}()
	// 舊伺服器未支援 stat1 時只維持名冊生命週期，不取樣、不送未知指令。
	if !conn.features[syncproto.FeatureStat1] {
		select {
		case <-ctx.Done():
		case <-conn.peer.Done():
		}
		return
	}
	invalidLogged := false
	var wait time.Duration // 第一次立刻送
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-conn.peer.Done():
			timer.Stop()
			return
		case <-st.kick:
			timer.Stop()
		case <-timer.C:
		}
		watching := h.monitorWatching()
		ds := syncproto.FromSysstat(h.statsSample())
		h.mu.Lock()
		ds.Hardware = h.hardwareWorkLocked(ds.Hardware)
		h.mu.Unlock()
		st.mu.Lock()
		ds.RttMs = st.rtt
		st.mu.Unlock()
		for _, f := range statsXferSources {
			ds.Xfers = append(ds.Xfers, f(h)...)
		}
		if p := syncproto.CheckStats(&ds); p != "" {
			if !invalidLogged {
				log.Printf("同步：這台電腦的狀態不合格，不送：%s（這條連線之後不再記錄）", p)
			}
			invalidLogged = true
			wait = idleEvery
			continue
		}
		var res syncproto.StatsPublishResult
		started := time.Now()
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := conn.peer.Call(cctx, syncproto.MStatsPublish, syncproto.StatsPublish{Stats: ds, Watch: watching}, &res)
		cancel()
		if err != nil {
			if code := syncproto.ErrorCode(err); code != "" {
				// 伺服器拒收：可丟的即時資料，不重連，照沒人在看的間隔再試
				log.Printf("同步：伺服器拒收這台電腦的即時狀態 StatsPublish（%s）", code)
				wait = idleEvery
				continue
			}
			return // 連線錯誤：主迴圈會重連，連上後重新開始
		}
		rtt := syncproto.RttMs(time.Since(started))
		st.mu.Lock()
		st.rtt = &rtt
		st.mu.Unlock()
		wait = syncproto.StatsPublishInterval(res.Watched || watching)
		if wait == syncproto.StatsWatchedEvery {
			wait = watchedEvery
		} else {
			wait = idleEvery
		}
	}
}
