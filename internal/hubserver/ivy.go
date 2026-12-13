package hubserver

import "github.com/kevinlincg/myriagent/internal/syncproto"

func init() {
	desktopOnly["ivyConfigure"] = true
	for _, name := range []string{"ivyRead", "ivyAction"} {
		registerBrowserCmd(name, forwardIvy)
	}
}

// Ivy 的入口只有已登入的 Hub 擁有者瀏覽器；裝置間的 PeerCmd 不能取得 Ivy 的核准人身分。
func forwardIvy(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
	if bc == nil || !syncproto.IsULID(cid) {
		return cmdResult{Error: "invalid"}
	}
	projected, _ := syncproto.Project(cmd)
	if !syncproto.CheckIvyTarget(projected) {
		return cmdResult{Error: "invalid"}
	}
	// 瀏覽器重送同一個 commandId 時，Ivy 仍收到同一個去重編號；不採信瀏覽器自行指定別人的 requestId。
	projected["requestId"] = cid
	target, _ := projected["deviceId"].(string)
	d := g.devices[target]
	if d == nil || d.row.RevokedAt != 0 {
		return cmdResult{Error: "invalid"}
	}
	if d.conn != nil && !connAllows(d.conn, syncproto.FeatureIvy) {
		g.resultTo(bc, cid, "rejected", syncproto.CodeUnsupported, "那台電腦尚未更新 Ivy 整合功能", nil)
		return cmdResult{Accepted: true}
	}
	g.issue(bc, cid, target, nil, projected, syncproto.EvaluateTier(projected, syncproto.TierFacts{}, true), "", "")
	return cmdResult{Accepted: true}
}
