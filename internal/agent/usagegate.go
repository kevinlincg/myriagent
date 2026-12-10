package agent

import (
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// shouldPollUsage：未配對或未連結照本機頻率查；在線只由被指派的電腦查。
// 暫停時恢復本機查詢；斷線五分鐘後也恢復，避免共享用量永久停住。持有 h.mu。
func shouldPollUsage(h *Hub, a *Account) bool {
	s := syncerOf(h)
	if s == nil {
		return true
	}
	s.mu.Lock()
	paired, state := s.cfg != nil, s.state
	dev := ""
	if s.cfg != nil {
		dev = s.cfg.DeviceID
	}
	s.mu.Unlock()
	if !paired || state == "paused" || state == "stopped" || state == "confirmation" {
		return true
	}
	cs := catOf(s)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	ca, link := cs.linkLocked(dev, a.ID)
	if ca == nil || link == nil || link.Status != syncproto.LinkStatusReady || !link.IdentityOK {
		return true
	}
	if cs.online {
		return cs.assign[ca.LogicalAccountID].On
	}
	return cs.disconnectedAt == 0 || nowMs()-cs.disconnectedAt >= syncproto.UsageOfflineTakeover
}

// uploadUsage：只傳本機查得的用量，不回傳 shared 快照；同一份官方快照只傳一次。
// 呼叫時持有 h.mu；網路呼叫另開 goroutine，避免卡住畫面。
func uploadUsage(h *Hub, a *Account, u *usageSnapshot) {
	if u == nil || u.Stale || u.FetchedAt <= 0 {
		return
	}
	s := syncerOf(h)
	if s == nil {
		return
	}
	dev := s.deviceID()
	cs := catOf(s)
	cs.mu.Lock()
	ca, link := cs.linkLocked(dev, a.ID)
	if !cs.online || ca == nil || link == nil || !link.IdentityOK || link.Status != syncproto.LinkStatusReady {
		cs.mu.Unlock()
		return
	}
	id := ca.LogicalAccountID
	p := syncproto.UsagePublish{LogicalAccountID: id}
	switch u.Source {
	case syncproto.UsageSourceAPI:
		assign := cs.assign[id]
		if !assign.On || cs.lastTermed[id] == u.FetchedAt {
			cs.mu.Unlock()
			return
		}
		term := assign.Term
		p.Term = &term
		cs.lastTermed[id] = u.FetchedAt
	case syncproto.UsageSourceSession:
		if last := cs.lastSession[id]; last != 0 && nowMs()-last < syncproto.UsageSessionUploadMs {
			cs.mu.Unlock()
			return
		}
		cs.lastSession[id] = nowMs()
	default:
		cs.mu.Unlock()
		return
	}
	conn, ctx := cs.conn, cs.ctx
	cs.mu.Unlock()
	p.Usage = toSharedUsage(u, u.Source)
	if syncproto.ValidateUsagePublish(&p) != "" || conn == nil || ctx == nil {
		return
	}
	go func() {
		var ack struct{}
		_ = s.callCtx(ctx, conn, syncproto.MUsagePublish, p, &ack)
	}()
}
