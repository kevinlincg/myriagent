package hubserver

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 共享用量（docs/sync-protocol.md 6.4；C# 的 UsageCoordinator、UsageRules、UsagePollRateRules、UsagePollStats）：
//   - 指派：每個邏輯帳戶由一台查官方用量（chooseUsagePoller），換人時 term＋1、寫 usage_pollers，經下一次 Catalog 告訴電腦。
//     每 15 秒、電腦上下線、目錄有變動時重算；負責的那台 60 秒沒心跳就改派。
//   - 上傳：帶 term 的只採用目前負責那台、目前 term 的；不帶 term 的（對話中的 rate limit）任何連結正常、身分相符的電腦都可以，每台每帳戶至少隔 50 秒。
//     寫 usage_latest、usage_points（14 天，以伺服器收到的時間記）後重推 Catalog。不合格的不採用（不回錯誤）。

func init() {
	registerDeviceCall(syncproto.MUsagePublish, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		var p syncproto.UsagePublish
		if json.Unmarshal(data, &p) != nil || syncproto.ValidateUsagePublish(&p) != "" {
			return nil, syncproto.CodeError("invalid")
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		res, err := g.publishUsage(c.id, &p, time.Now().UnixMilli())
		if err != nil {
			return nil, syncproto.CodeError("unavailable")
		}
		return map[string]any{"accepted": res}, nil
	})
}

// pollerCandidate：某台電腦對某個邏輯帳戶的查詢資格（account_links 的一格＋連線狀態）
type pollerCandidate struct {
	deviceID        string
	status          string
	identityOK      bool
	accessExpiresAt *int64
	running         int
	online          bool
	lastBeat        int64 // 0＝不在線
}

// usageReachable：除了存取權杖的期限以外都合格：連結正常、身分相符、在線、60 秒內有心跳
func usageReachable(c pollerCandidate, now int64) bool {
	return c.status == syncproto.LinkStatusReady && c.identityOK && c.online && c.lastBeat > 0 && now-c.lastBeat <= syncproto.UsageHeartbeatMs
}

// usageCandidate：再加上 Claude 的存取權杖還有 5 分鐘以上（不知道到期時間的不排除；我們絕不自己換發權杖，快到期的那台查詢時會先被 CLI 換發）
func usageCandidate(c pollerCandidate, provider string, now int64) bool {
	return usageReachable(c, now) && (provider != "Claude" || c.accessExpiresAt == nil || *c.accessExpiresAt-now >= syncproto.UsageAccessMarginMs)
}

// chooseUsagePoller：該由誰負責查詢（連 usageReachable 的都沒有回空字串）。優先：有執行中對話的 → 目前負責的 → deviceId 最小（序數）。
// 每台的 Claude 存取權杖都快到期時仍從 usageReachable 的裡面指派一台：它查詢時讓 CLI 代查並換發，否則沒有一台會查、也沒有一台會換發（2026-10-28）
func chooseUsagePoller(cands []pollerCandidate, current, provider string, now int64) string {
	var eligible []pollerCandidate
	for _, c := range cands {
		if usageCandidate(c, provider, now) {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		for _, c := range cands {
			if usageReachable(c, now) {
				eligible = append(eligible, c)
			}
		}
	}
	if len(eligible) == 0 {
		return ""
	}
	pool := eligible
	var running []pollerCandidate
	for _, c := range eligible {
		if c.running > 0 {
			running = append(running, c)
		}
	}
	if len(running) > 0 {
		pool = running
	}
	best := ""
	for _, c := range pool {
		if current != "" && c.deviceID == current {
			return current
		}
		if best == "" || c.deviceID < best {
			best = c.deviceID
		}
	}
	return best
}

// reassessUsage：重算所有邏輯帳戶的負責電腦（持有 g.mu）；有變動時重推 Catalog
func (g *gateway) reassessUsage(now int64) {
	cs := g.cat()
	cs.lastReassess = now
	ids := map[string]bool{}
	for id, a := range cs.accounts {
		if a.deletedAt == 0 {
			ids[id] = true
		}
	}
	for id := range cs.pollers {
		ids[id] = true
	}
	order := make([]string, 0, len(ids))
	for id := range ids {
		order = append(order, id)
	}
	sort.Strings(order)
	changed := false
	for _, id := range order {
		cur := cs.pollers[id]
		current := ""
		var term int64
		if cur != nil {
			current, term = cur.device, cur.term
		}
		next := ""
		if a := cs.live(id); a != nil {
			var cands []pollerCandidate
			for dev, l := range cs.links[id] {
				d := g.devices[dev]
				if d == nil || d.row.RevokedAt != 0 || d.row.Removed {
					continue
				}
				c := pollerCandidate{deviceID: dev, status: l.status, identityOK: l.identityOK, accessExpiresAt: l.accessExp, online: d.online()}
				if c.online {
					c.lastBeat = cs.beats[dev]
				}
				if l.sessions != nil {
					c.running = l.sessions.Running
				}
				cands = append(cands, c)
			}
			next = chooseUsagePoller(cands, current, a.provider, now)
		}
		if next == current {
			continue
		}
		p := &laPoller{device: next, term: term + 1, assignedAt: now}
		if _, err := g.s.st.db.Exec(`INSERT INTO usage_pollers(logical_account_id, device_id, term, assigned_at) VALUES(?,?,?,?)
			ON CONFLICT(logical_account_id) DO UPDATE SET device_id=excluded.device_id, term=excluded.term, assigned_at=excluded.assigned_at`,
			id, p.device, p.term, p.assignedAt); err != nil {
			logf("用量查詢的指派寫入失敗：%v", err)
			continue
		}
		cs.pollers[id] = p
		changed = true
	}
	if changed {
		cs.dirty = true
		g.markAccounts()
	}
}

// publishUsage：電腦上傳的用量（格式已檢查；持有 g.mu）。回 true＝採用
func (g *gateway) publishUsage(deviceID string, p *syncproto.UsagePublish, now int64) (bool, error) {
	cs := g.cat()
	cs.beats[deviceID] = now
	id := p.LogicalAccountID
	if cs.live(id) == nil || !g.deviceActive(deviceID) {
		return false, nil
	}
	// 這台必須連結著這個帳戶、連結正常而且身分相符（改登別的帳號的那台，查到的是別人的用量）
	l := cs.links[id][deviceID]
	if l == nil || l.status != syncproto.LinkStatusReady || !l.identityOK {
		return false, nil
	}
	key := [2]string{deviceID, id}
	if p.Term == nil {
		if last, ok := cs.lastSession[key]; ok && now-last < syncproto.UsageSessionMinMs {
			return false, nil
		}
	} else if pl := cs.pollers[id]; pl == nil || pl.device != deviceID || pl.term != *p.Term {
		return false, nil
	}
	b, _ := json.Marshal(p.Usage)
	if _, err := g.s.st.db.Exec(`INSERT INTO usage_latest(logical_account_id, snapshot_json, source_device_id, term, received_at) VALUES(?,?,?,?,?)
		ON CONFLICT(logical_account_id) DO UPDATE SET snapshot_json=excluded.snapshot_json, source_device_id=excluded.source_device_id,
		term=excluded.term, received_at=excluded.received_at`, id, string(b), deviceID, p.Term, now); err != nil {
		return false, err
	}
	for _, w := range p.Usage.Windows {
		_, _ = g.s.st.db.Exec(`INSERT OR REPLACE INTO usage_points(logical_account_id, window_key, at, percent) VALUES(?,?,?,?)`, id, w.Key, now, w.Percent)
		cs.addPoint(id, w.Key, usagePoint{at: now, percent: w.Percent})
	}
	cut := now - syncproto.UsagePointsKeepMs
	_, _ = g.s.st.db.Exec(`DELETE FROM usage_points WHERE logical_account_id=? AND at < ?`, id, cut)
	for k, list := range cs.points[id] {
		i := 0
		for i < len(list) && list[i].at < cut {
			i++
		}
		cs.points[id][k] = list[i:]
	}
	cs.usage[id] = &syncproto.CatalogUsage{Usage: p.Usage, SourceDeviceID: deviceID, Term: p.Term, ReceivedAt: now}
	if p.Term == nil {
		cs.lastSession[key] = now
	} else {
		cs.polls[id] = usagePollAdd(cs.polls[id], now)
	}
	cs.dirty = true
	g.markAccounts()
	return true, nil
}

// ---- usagePollsPerHour（C# 的 UsagePollRateRules）：每個邏輯帳戶最近一小時被採用的帶 term 上傳次數 ----
// 伺服器看不到電腦對官方端點的查詢；負責的那台每查一次就帶 term 上傳一次，所以拿它當查詢次數的代理值。只在記憶體。

const (
	usagePollWindowMs   = 3_600_000
	usagePollMaxSamples = 3600
)

func usagePollInWindow(at, now int64) bool { return now-at < usagePollWindowMs }

func usagePollPrune(samples []int64, now int64) []int64 {
	out := make([]int64, 0, len(samples))
	for _, at := range samples {
		if usagePollInWindow(at, now) {
			out = append(out, at)
		}
	}
	return out
}

// usagePollAdd：去掉過期的再加上 now；超過上限丟最舊的
func usagePollAdd(samples []int64, now int64) []int64 {
	kept := append(usagePollPrune(samples, now), now)
	if len(kept) > usagePollMaxSamples {
		kept = kept[len(kept)-usagePollMaxSamples:]
	}
	return kept
}

// usagePollsSummary：各帳戶窗內的次數（0 次的不列）與最大值
func (g *gateway) usagePollsSummary(now int64) (max int, counts map[string]int) {
	counts = map[string]int{}
	cs := g.cat()
	for id, s := range cs.polls {
		kept := usagePollPrune(s, now)
		if len(kept) == 0 {
			delete(cs.polls, id)
			continue
		}
		cs.polls[id] = kept
		counts[id] = len(kept)
		if len(kept) > max {
			max = len(kept)
		}
	}
	return max, counts
}

// ---- 走勢（C# 的 AccountViewRules.Downsample）：最近 7 天、每小時一點（該小時最後一個值）、最多 168 點 ----

const (
	historyHourMs    = 3_600_000
	historySpanMs    = 7 * 24 * historyHourMs
	historyMaxPoints = 168
)

func downsampleUsage(points []usagePoint, now int64) [][2]float64 {
	from := now - historySpanMs
	var out []usagePoint
	for _, p := range points {
		if p.at < from {
			continue
		}
		if n := len(out); n > 0 && out[n-1].at/historyHourMs == p.at/historyHourMs {
			out[n-1] = p
			continue
		}
		out = append(out, p)
	}
	if len(out) > historyMaxPoints {
		out = out[len(out)-historyMaxPoints:]
	}
	res := make([][2]float64, len(out))
	for i, p := range out {
		res[i] = [2]float64{float64(p.at), p.percent}
	}
	return res
}
