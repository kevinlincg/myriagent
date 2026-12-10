package agent

import (
	"context"
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"log"
)

func init() {
	syncproto.RegisterFeature(syncproto.FeatureSchedules)
	syncproto.RegisterFeature(syncproto.FeatureTimed)
	registerSyncMsg(syncproto.MSchedulesUpdate, func(s *syncer, c *syncConn, data json.RawMessage) {
		var u syncproto.SchedulesUpdate
		if !c.features[syncproto.FeatureSchedules] || json.Unmarshal(data, &u) != nil || syncproto.CheckSchedulesUpdate(u) != nil {
			return
		}
		s.h.mu.Lock()
		if !s.currentTallyConnection(c) {
			s.h.mu.Unlock()
			return
		}
		v := tallyViewOf(s.h)
		v.schedules = u.Devices
		v.conn = c
		s.h.postSchedules(true)
		s.h.mu.Unlock()
	})
	registerSyncOnline(func(ctx context.Context, s *syncer, c *syncConn) error {
		if c.features[syncproto.FeatureSchedules] {
			go s.schedulesLoop(ctx, c)
		}
		return nil
	})
}
func (h *Hub) otherScheduleViews() []syncproto.DeviceSchedules {
	v := tallyViewOf(h)
	if v.schedules == nil {
		return []syncproto.DeviceSchedules{}
	}
	return v.schedules
}
func (s *syncer) schedulesLoop(ctx context.Context, c *syncConn) {
	defer func() {
		s.h.mu.Lock()
		v := tallyViewOf(s.h)
		if v.conn == c {
			v.schedules = nil
			v.conn = nil
			s.h.postSchedules(true)
		}
		s.h.mu.Unlock()
	}()
	sent := ""
	invalidLogged := false
	send := func() (bool, bool) {
		s.h.mu.Lock()
		var snapshot map[string]any
		if s.h.sched != nil && s.h.sched.scan != nil {
			snapshot = s.h.scheduleSyncSnapshot(s)
		}
		s.h.mu.Unlock()
		if snapshot == nil || syncproto.CheckScheduleSnapshot(snapshot) != nil {
			return false, true
		}
		raw, _ := json.Marshal(snapshot)
		if string(raw) == sent {
			return false, true
		}
		if err := s.callCtx(ctx, c, syncproto.MSchedulesPublish, syncproto.SchedulesPublish{Snapshot: snapshot}, nil); err != nil {
			if syncproto.ErrorCode(err) == "invalid" {
				if !invalidLogged {
					log.Printf("同步：伺服器拒收排程摘要")
					invalidLogged = true
				}
				return true, true
			}
			c.peer.Close(1011, "schedules_failed")
			return true, false
		}
		sent = string(raw)
		return true, true
	}
	runTallyPublisher(ctx, tallyViewOf(s.h).scheduleKick, syncproto.SchedulePublishInterval, send)
}

// 本機排程使用本機 id；離開這台之前才改成同步對話 id，避免其他電腦編輯時誤選對話。
// 呼叫時持有 h.mu；ScheduleSnapshot 已複製，不會改到本機排程頁。
func (h *Hub) scheduleSyncSnapshot(s *syncer) map[string]any {
	s.mu.Lock()
	own := ""
	if s.cfg != nil {
		own = s.cfg.DeviceID
	}
	s.mu.Unlock()
	if own == "" || h.sched == nil || h.sched.scan == nil {
		return nil
	}
	snapshot := syncproto.ScheduleSnapshot(h.renderSchedules())
	h.scheduleWireLinks(snapshot, own)
	return snapshot
}
func (h *Hub) scheduleWireLinks(value any, own string) {
	switch v := value.(type) {
	case map[string]any:
		for k, x := range v {
			if k == "conversationId" {
				if local, ok := x.(string); ok {
					c := h.convs[local]
					if c != nil && !c.Meta.IsDraft && !c.Meta.Ephemeral {
						v[k] = syncproto.ServerConversationID(own, local)
					} else {
						v[k] = nil
					}
				}
			} else {
				h.scheduleWireLinks(x, own)
			}
		}
		if _, ok := v["conversationExists"]; ok && v["conversationId"] == nil {
			v["conversationExists"] = false
		}
	case []any:
		for _, x := range v {
			h.scheduleWireLinks(x, own)
		}
	}
}
