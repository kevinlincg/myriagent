package hubserver

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"time"
)

func init() {
	syncproto.RegisterFeature(syncproto.FeatureSchedules)
	syncproto.RegisterFeature(syncproto.FeatureTimed)
	registerSchema(`CREATE TABLE IF NOT EXISTS device_schedules(device_id TEXT PRIMARY KEY,snapshot TEXT NOT NULL,updated_at INTEGER NOT NULL)`)
	registerDeviceCall(syncproto.MSchedulesPublish, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		var p syncproto.SchedulesPublish
		if !connAllows(c, syncproto.FeatureSchedules) || json.Unmarshal(data, &p) != nil || syncproto.CheckScheduleSnapshot(p.Snapshot) != nil {
			return nil, syncproto.CodeError("invalid")
		}
		raw, _ := json.Marshal(p.Snapshot)
		g.mu.Lock()
		defer g.mu.Unlock()
		if _, e := g.s.st.db.Exec(`INSERT OR REPLACE INTO device_schedules(device_id,snapshot,updated_at) VALUES(?,?,?)`, c.id, string(raw), time.Now().UnixMilli()); e != nil {
			return nil, syncproto.CodeError("unavailable")
		}
		talliesOf(g).dirty = true
		return struct{}{}, nil
	})
	registerBrowserInit("schedules", func(g *gateway, bc *browserConn) any { return scheduleBrowserPayload(g.readScheduleRows()) })
	for _, name := range []string{"scheduleWatch", "scheduleRefresh"} {
		registerBrowserCmd(name, func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
			bc.send(map[string]any{"type": "schedules", "schedules": scheduleBrowserPayload(g.readScheduleRows())})
			return cmdResult{Accepted: true}
		})
	}
	// 四種路由 Device 的排程指令（瀏覽器與 PeerCmd 共用型錄與信封閘門）。
	for _, name := range []string{"scheduleAction", "scheduleAgent", "timedSave", "timedAction"} {
		registerBrowserCmd(name, forwardSchedule)
	}
}
func (g *gateway) readScheduleRows() []syncproto.DeviceSchedules {
	rows, e := g.s.st.db.Query(`SELECT device_id,updated_at,snapshot FROM device_schedules ORDER BY device_id`)
	if e != nil {
		return []syncproto.DeviceSchedules{}
	}
	defer rows.Close()
	out := []syncproto.DeviceSchedules{}
	for rows.Next() {
		var d syncproto.DeviceSchedules
		var raw string
		if rows.Scan(&d.DeviceID, &d.UpdatedAt, &raw) != nil {
			continue
		}
		dev := g.devices[d.DeviceID]
		if dev == nil || dev.row.RevokedAt != 0 {
			continue
		}
		if json.Unmarshal([]byte(raw), &d.Snapshot) == nil && syncproto.CheckScheduleSnapshot(d.Snapshot) == nil {
			out = append(out, d)
		}
	}
	return syncproto.OtherSchedules(out, "")
}
func forwardSchedule(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
	if !syncproto.IsULID(cid) {
		return cmdResult{Error: "invalid"}
	}
	p, _ := syncproto.Project(cmd)
	if syncproto.CheckShape(p) != nil {
		return cmdResult{Error: "invalid"}
	}
	target, _ := p["deviceId"].(string)
	d := g.devices[target]
	if d == nil || d.row.RevokedAt != 0 {
		return cmdResult{Error: "invalid"}
	}
	name, _ := p["cmd"].(string)
	feature := syncproto.FeatureSchedules
	if name == "timedSave" || name == "timedAction" {
		feature = syncproto.FeatureTimed
	}
	if d.conn != nil && !connAllows(d.conn, feature) {
		g.resultTo(bc, cid, "rejected", syncproto.CodeUnsupported, "那台電腦的版本太舊，還不能接受排程操作", nil)
		return cmdResult{Accepted: true}
	}
	// accountId 是目錄的邏輯 id；沒有指定時讓目標自己挑帳戶。
	if logical, _ := p["accountId"].(string); logical != "" {
		local := g.scheduleLocalAccount(logical, target)
		if local == "" {
			g.resultTo(bc, cid, "rejected", syncproto.CodeInvalid, "那台電腦沒有這個帳戶", nil)
			return cmdResult{Accepted: true}
		}
		p["accountId"] = local
	}
	g.issue(bc, cid, target, nil, p, syncproto.EvaluateTier(p, syncproto.TierFacts{}, true), "", "")
	return cmdResult{Accepted: true}
}
func (g *gateway) scheduleLocalAccount(logical, device string) string {
	// 經帳戶矩陣找目標的連結；LA 整合後改以 localAccountOn 保留共用連結語意。
	dev, local, _ := g.localAccount(logical)
	if dev == device {
		return local
	}
	return ""
}

func scheduleBrowserPayload(rows []syncproto.DeviceSchedules) any {
	if len(rows) == 0 {
		return nil
	}
	return syncproto.SchedulesBrowserView(rows)
}
