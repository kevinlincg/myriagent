package agent

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

type tallySyncView struct {
	tokens       []syncproto.TokenRow
	schedules    []syncproto.DeviceSchedules
	conn         *syncConn
	tokenKick    chan struct{}
	scheduleKick chan struct{}
}

var tallySyncViews sync.Map // 值在 h.mu 內存取
func tallyViewOf(h *Hub) *tallySyncView {
	v, _ := tallySyncViews.LoadOrStore(h, &tallySyncView{tokenKick: make(chan struct{}, 1), scheduleKick: make(chan struct{}, 1)})
	return v.(*tallySyncView)
}
func init() {
	syncproto.RegisterFeature(syncproto.FeatureTokens)
	syncproto.RegisterFeature(syncproto.FeatureTokensOthers)
	registerSyncMsg(syncproto.MTokensUpdate, func(s *syncer, c *syncConn, data json.RawMessage) {
		var u syncproto.TokensUpdate
		if !c.features[syncproto.FeatureTokensOthers] || json.Unmarshal(data, &u) != nil || syncproto.CheckTokenRows(u.Rows) != nil {
			return
		}
		s.h.mu.Lock()
		if !s.currentTallyConnection(c) {
			s.h.mu.Unlock()
			return
		}
		tallyViewOf(s.h).tokens = u.Rows
		s.h.pushTokens()
		s.h.mu.Unlock()
	})
	registerSyncOnline(func(ctx context.Context, s *syncer, c *syncConn) error {
		if c.features[syncproto.FeatureTokens] {
			go s.tokensLoop(ctx, c)
		}
		return nil
	})
}
func (s *syncer) localTokenRows(now time.Time) []syncproto.TokenRow {
	h := s.h
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.tally()
	t.load()
	rows := []syncproto.DeviceTokenRow{}
	from := syncproto.TokenDay(now.AddDate(0, 0, -29))
	for day, accounts := range t.Days {
		if day < from || !syncproto.IsTokenDay(day) {
			continue
		}
		for local, n := range accounts {
			logical := syncLogicalIDOf(s, local)
			if n == nil || !syncproto.IsLogicalAccountID(logical) {
				continue
			}
			rows = append(rows, syncproto.DeviceTokenRow{DeviceID: "local", Row: syncproto.TokenRow{LogicalAccountID: logical, Day: day, Input: n.Input, Cached: n.Cached, Output: n.Output}})
		}
	}
	return syncproto.AggregateTokens(rows, "")
}
func (s *syncer) tokensLoop(ctx context.Context, c *syncConn) {
	var sent []syncproto.TokenRow
	invalidLogged := false
	send := func() (bool, bool) {
		rows := s.localTokenRows(time.Now())
		p := syncproto.PlanTokens(sent, rows)
		if p == nil {
			return false, true
		}
		err := s.callCtx(ctx, c, syncproto.MTokensPublish, p, nil)
		if err != nil {
			if syncproto.ErrorCode(err) == "invalid" {
				if !invalidLogged {
					log.Printf("同步：伺服器拒收 token 計數")
					invalidLogged = true
				}
				sent = nil
				return true, true
			}
			c.peer.Close(1011, "tokens_failed")
			return true, false
		}
		sent = rows
		return true, true
	}
	runTallyPublisher(ctx, tallyViewOf(s.h).tokenKick, syncproto.TokenPublishInterval, send)
}

// 傳給網頁前才加別台的；本機 tally 與上傳永遠只記這台，避免自我重複累計。
func (h *Hub) decorateTokens(accounts map[string]any, now time.Time) {
	s := syncerOf(h)
	if s == nil {
		return
	}
	s.mu.Lock()
	paired := s.cfg != nil
	s.mu.Unlock()
	if !paired {
		return
	}
	// C# tok2 的下限語意：斷線不清最後計數；解除配對才停止裝飾。
	others := tallyViewOf(h).tokens
	add := func(entry map[string]any, logical string) {
		entry["here"] = entry["today"]
		for name, days := range map[string]int{"today": 1, "week": 7, "month": 30} {
			var local syncproto.TokenCount
			raw, _ := json.Marshal(entry[name])
			_ = json.Unmarshal(raw, &local)
			entry[name] = local.Add(syncproto.SumTokens(others, logical, now, days))
		}
	}
	for id, v := range accounts {
		logical := syncLogicalIDOf(s, id)
		if logical == "" {
			continue
		}
		if e, ok := v.(map[string]any); ok {
			add(e, logical)
		}
	}
	// 目錄中這台沒有連結的帳戶以邏輯 id 顯示；沒有收到別台格時不多加一列。
	raw, _ := json.Marshal(h.accountViews())
	var views []map[string]any
	_ = json.Unmarshal(raw, &views)
	for _, a := range views {
		id, _ := a["id"].(string)
		if !strings.HasPrefix(id, "la_") || accounts[id] != nil {
			continue
		}
		exists := false
		for _, r := range others {
			exists = exists || r.LogicalAccountID == id
		}
		if exists {
			e := map[string]any{"today": syncproto.TokenCount{}, "week": syncproto.TokenCount{}, "month": syncproto.TokenCount{}}
			add(e, id)
			accounts[id] = e
		}
	}
}

// 持有 h.mu 時通知：合併變更；沒有通知時 60 秒重算目錄與日期，不輪詢不變的內容。
func (h *Hub) signalTallySync(schedule bool) {
	v := tallyViewOf(h)
	kick := v.tokenKick
	if schedule {
		kick = v.scheduleKick
	}
	select {
	case kick <- struct{}{}:
	default:
	}
}
func runTallyPublisher(ctx context.Context, kick <-chan struct{}, minimum time.Duration, send func() (attempted, keep bool)) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	last := time.Time{}
	reset := func(d time.Duration) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			due := time.Duration(0)
			if !last.IsZero() {
				due = minimum - time.Since(last)
				if due < 0 {
					due = 0
				}
			}
			reset(due)
		case <-timer.C:
			began := time.Now()
			attempted, keep := send()
			if attempted {
				last = began
			}
			if !keep {
				return
			}
			reset(syncproto.TokenRecheckInterval)
		}
	}
}

// 呼叫者持有 h.mu；舊連線晚到的訊息不能蓋掉新連線的整份資料。
func (s *syncer) currentTallyConnection(c *syncConn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn == c
}
