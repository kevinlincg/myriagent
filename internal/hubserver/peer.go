package hubserver

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 電腦對電腦的遠端操作（sync-protocol 14.7，peer1）：桌面經自己的裝置連線送 PeerCmd，伺服器像瀏覽器的 Cmd 一樣解析、檢查、簽信封
// （issuer {kind:"device", label}）轉給目標電腦，結果、輸出與 toast 以 PeerReply 送回發起電腦最新的連線。
// 安全決定（擁有者）：預設關閉（hub.json 的 peerControl）；關閉時一律回 disabled。目標電腦自己的遠端政策（Off／View／Control）照舊有效。
// 不做：conversationCreate（遠端草稿）、副本；setAccount 要等邏輯帳戶對應，這裡回 not_available。

const (
	peerRate       = 20.0 // 每台電腦每秒 20 次、突發 50（同瀏覽器的 Cmd）
	peerBurst      = 50.0
	peerMaxBuckets = 256
	maxPeerReply   = 1<<20 - 4096 // 序列化後放得進一則呼叫
)

// peerNow 讓測試控制時鐘
var peerNow = time.Now

type peerBucket struct {
	tokens float64
	at     time.Time
}

// peerBuckets：每個 gateway 一份，每台電腦一個權杖桶（持有 g.mu 時存取）
var peerBuckets sync.Map // *gateway → map[string]*peerBucket

func init() {
	registerDeviceCall(syncproto.MPeerCmd, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.handlePeerCmd(c, data), nil
	})
}

// SetPeerControl 開關電腦對電腦的遠端操作（測試與管理用；平常由 hub.json 的 peerControl 決定）
func (s *Server) SetPeerControl(on bool) {
	s.gw.mu.Lock()
	s.cfg.PeerControl = on
	s.gw.mu.Unlock()
}

func connAllows(c *deviceConn, feature string) bool {
	if c == nil || !c.proven || c.hello == nil {
		return false
	}
	for _, f := range c.hello.Features {
		if f == feature {
			return true
		}
	}
	return false
}

func peerTargetTooOld(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = syncproto.UnnamedDevice
	}
	return "「" + name + "」的 Myriagent 版本太舊，還不能接受其他電腦的操作；請先更新那台，或改用網頁版"
}

func (g *gateway) deviceNameStr(id string) string {
	s, _ := g.deviceName(id).(string)
	return s
}

// peerTake：取一個權杖（持有 g.mu）
func (g *gateway) peerTake(deviceID string) bool {
	now := peerNow()
	v, _ := peerBuckets.LoadOrStore(g, map[string]*peerBucket{})
	m := v.(map[string]*peerBucket)
	b := m[deviceID]
	if b == nil {
		if len(m) >= peerMaxBuckets {
			// 補滿的桶等同新建的：先丟掉補滿的
			for k, x := range m {
				if x.tokens+now.Sub(x.at).Seconds()*peerRate >= peerBurst {
					delete(m, k)
				}
			}
		}
		b = &peerBucket{tokens: peerBurst, at: now}
		m[deviceID] = b
	}
	b.tokens += now.Sub(b.at).Seconds() * peerRate
	if b.tokens > peerBurst {
		b.tokens = peerBurst
	}
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// handlePeerCmd：持有 g.mu。依序：功能開關、連線協商出 peer1 與 cmd1、速率、形狀、型錄路由、目標（不可是自己、不可是草稿）、簽信封轉送
func (g *gateway) handlePeerCmd(c *deviceConn, data json.RawMessage) syncproto.PeerCmdResult {
	var top map[string]json.RawMessage
	var cid string
	if json.Unmarshal(data, &top) == nil {
		var s string
		if json.Unmarshal(top["commandId"], &s) == nil && syncproto.IsULID(s) {
			cid = s
		}
	}
	fail := func(code string) syncproto.PeerCmdResult { return syncproto.PeerCmdResult{CommandID: cid, Error: code} }
	if !g.s.cfg.PeerControl {
		return fail(syncproto.PeerErrDisabled)
	}
	if !connAllows(c, syncproto.FeaturePeer) || !connAllows(c, syncproto.FeatureCmd) {
		return fail(syncproto.PeerErrNotAvailable)
	}
	if !g.peerTake(c.id) {
		return fail(syncproto.PeerErrRateLimited)
	}
	if len(data) > maxBrowserFrame || syncproto.StrictJSON(data, 9) != nil || top == nil || cid == "" {
		return fail(syncproto.PeerErrInvalid)
	}
	for k := range top {
		if k != "commandId" && k != "cmd" {
			return fail(syncproto.PeerErrInvalid)
		}
	}
	var cmd map[string]any
	if json.Unmarshal(top["cmd"], &cmd) != nil || cmd == nil || !withinShape(cmd) {
		return fail(syncproto.PeerErrInvalid)
	}
	name, _ := cmd["cmd"].(string)
	spec, ok := syncproto.LookupCommand(name)
	if !ok || name == "conversationCreate" || name == "setAccount" {
		return fail(syncproto.PeerErrNotAvailable)
	}
	projected, _ := syncproto.Project(cmd)
	if len(projected) != len(cmd) || syncproto.CheckShape(projected) != nil {
		return fail(syncproto.PeerErrInvalid)
	}
	var target string
	var conv *string
	var mode *string
	switch spec.Route {
	case syncproto.RouteOwner:
		id, _ := projected["conversationId"].(string)
		if isDraftID(id) {
			return fail(syncproto.PeerErrInvalid)
		}
		cs := g.convs[id]
		if cs == nil {
			return fail(syncproto.PeerErrInvalid)
		}
		target, conv = cs.deviceID, &cs.id
		var h map[string]any
		if json.Unmarshal(cs.header, &h) == nil {
			if p, ok := h["permission"].(string); ok {
				mode = &p
			}
		}
	case syncproto.RouteDevice:
		target, _ = projected["deviceId"].(string)
		if d := g.devices[target]; d == nil || d.row.RevokedAt != 0 {
			return fail(syncproto.PeerErrInvalid)
		}
	default:
		return fail(syncproto.PeerErrNotAvailable)
	}
	if target == c.id {
		// 自己的對話與帳戶在本機操作
		return fail(syncproto.PeerErrInvalid)
	}
	tier := syncproto.EvaluateTier(projected, syncproto.TierFacts{Mode: mode}, true)
	text, _ := projected["text"].(string)
	g.issueFrom(cmdOrigin{peerDev: c.id, cid: cid}, target, conv, projected, tier, "", text)
	return syncproto.PeerCmdResult{Accepted: true, CommandID: cid}
}

// peerReply 把一則網頁訊息以 PeerReply 送給發起電腦最新的（已證明、協商出 peer1 的）連線；沒有就丟掉（電腦重連後由逾時當成結果不明）
func (g *gateway) peerReply(deviceID, cid string, msg map[string]any) {
	d := g.devices[deviceID]
	if d == nil || !connAllows(d.conn, syncproto.FeaturePeer) {
		return
	}
	reply := syncproto.PeerReply{CommandID: cid}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	reply.Message = raw
	encoded, err := json.Marshal(reply)
	if err != nil || len(encoded) > maxPeerReply {
		return
	}
	d.conn.enqueue(syncproto.MPeerReply, reply)
}
