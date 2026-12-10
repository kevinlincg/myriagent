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
			snapshot = syncproto.ScheduleSnapshot(s.h.renderSchedules())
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
