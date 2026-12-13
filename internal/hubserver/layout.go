package hubserver

import "github.com/kevinlincg/myriagent/internal/syncproto"

func init() {
	desktopOnly["layoutApply"] = true
	desktopOnly["layoutRestore"] = true
	desktopOnly["layoutReady"] = true
	registerBrowserCmd("deviceLayout", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		p, _ := syncproto.Project(cmd)
		if cid == "" || syncproto.CheckShape(p) != nil {
			return cmdResult{Error: "invalid"}
		}
		dev, _ := p["deviceId"].(string)
		if d := g.devices[dev]; d == nil || d.row.RevokedAt != 0 {
			return cmdResult{Error: "invalid"}
		}
		g.issue(bc, cid, dev, nil, p, syncproto.Tier{Level: 1}, "", "")
		return cmdResult{Accepted: true}
	})
	registerOutputRewriter("deviceLayout", func(g *gateway, deviceID string, msg map[string]any) (map[string]any, bool) {
		if msg["type"] == "toast" {
			return msg, true
		}
		return syncproto.ProjectLayoutState(msg)
	})
}

// 每個 Device 指令都必須由目標電腦協商對應功能，瀏覽器與桌面共用。
func requiredDeviceFeature(cmd string) string {
	switch cmd {
	case "removeAttachment":
		return syncproto.FeatureAtt
	case "deviceLayout":
		return syncproto.FeatureLayout
	case "ivyRead", "ivyAction":
		return syncproto.FeatureIvy
	case "scheduleAction", "scheduleAgent":
		return "sched1"
	case "timedSave", "timedAction":
		return "timed1"
	}
	return ""
}
