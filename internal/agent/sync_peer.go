package agent

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 電腦對電腦的遠端操作，電腦這一側（sync-protocol 14.7，peer1）：網頁指令的對象是另一台電腦（型錄路由 Device 而且 deviceId 不是這台；
// 或路由 Owner 而且對話不是這台的）而且帶了 commandId 時，不在本機做，改以 PeerCmd 經伺服器送給那台；
// 結果與輸出（PeerReply）只轉給發起的那個檢視、只收型錄的白名單；等結果 160 秒、結果到了之後再收 30 秒的輸出。
// 被操作的那台照舊驗信封（issuer.kind = device）、本機政策與中樞閘門。伺服器沒有開放時回 disabled，這裡轉成被拒的 commandResult。

const (
	peerPendingMs = 160_000
	peerGraceMs   = 30_000
	peerMaxPend   = 512
)

type peerPending struct {
	view *View
	cmd  string
	at   time.Time
	done time.Time
}

// peerState 是一個 Hub 等結果的指令
type peerState struct {
	mu    sync.Mutex
	m     map[string]*peerPending
	stray atomic.Int64 // 收到但沒有在等的 PeerReply 數（測試用：回覆送錯連線會讓對方的這個數上升）
}

var peerStates sync.Map // *Hub → *peerState

func peerOf(h *Hub) *peerState {
	v, _ := peerStates.LoadOrStore(h, &peerState{m: map[string]*peerPending{}})
	return v.(*peerState)
}

func init() {
	syncproto.RegisterFeature(syncproto.FeaturePeer)
	registerSyncMsg(syncproto.MPeerReply, func(s *syncer, conn *syncConn, data json.RawMessage) { s.onPeerReply(data) })
	registerCommandInterceptor(peerIntercept)
}

// peerForwardable：這個網頁指令要不要交給 PeerCmd（持有 h.mu；回型錄裡的指令名）
func peerForwardable(h *Hub, own string, msg map[string]any) (string, bool) {
	if cid := str(msg, "commandId"); !syncproto.IsULID(cid) || own == "" {
		return "", false
	}
	name := str(msg, "cmd")
	spec, ok := syncproto.LookupCommand(name)
	if !ok || name == "conversationCreate" {
		return "", false
	}
	switch spec.Route {
	case syncproto.RouteOwner:
		id := str(msg, "conversationId")
		return name, syncproto.IsConversationID(id) && h.convs[id] == nil
	case syncproto.RouteDevice:
		dev := str(msg, "deviceId")
		return name, dev != "" && dev != own
	}
	return "", false
}

func peerIntercept(h *Hub, v *View, msg map[string]any) bool {
	s := syncerOf(h)
	if s == nil {
		return false
	}
	s.mu.Lock()
	own := ""
	if s.cfg != nil {
		own = s.cfg.DeviceID
	}
	s.mu.Unlock()
	name, ok := peerForwardable(h, own, msg)
	if !ok {
		return false
	}
	cid := str(msg, "commandId")
	body := make(map[string]any, len(msg))
	for k, x := range msg {
		if k != "commandId" {
			body[k] = x
		}
	}
	st := peerOf(h)
	st.mu.Lock()
	st.prune()
	st.m[cid] = &peerPending{view: v, cmd: name, at: time.Now()}
	st.mu.Unlock()
	go s.submitPeer(v, cid, body)
	return true
}

// prune：忘掉等太久的、結果到了超過 30 秒的；太多時先忘掉最舊的（持有 st.mu）
func (st *peerState) prune() {
	now := time.Now()
	for id, p := range st.m {
		if now.Sub(p.at) > peerPendingMs*time.Millisecond || (!p.done.IsZero() && now.Sub(p.done) > peerGraceMs*time.Millisecond) {
			delete(st.m, id)
		}
	}
	for len(st.m) >= peerMaxPend {
		oldest, at := "", time.Time{}
		for id, p := range st.m {
			if oldest == "" || p.at.Before(at) {
				oldest, at = id, p.at
			}
		}
		delete(st.m, oldest)
	}
}

// peerFailure：送不出去、被伺服器拒絕時，替伺服器補一則被拒的 commandResult 給發起的檢視
func peerFailure(errCode string) (code, msg string) {
	switch errCode {
	case syncproto.PeerErrDisabled:
		return syncproto.CodeUnsupported, "這台 Hub 沒有開放電腦對電腦的操作（要在 Hub 的設定開啟）"
	case syncproto.PeerErrRateLimited:
		return syncproto.CodeBusy, "指令送得太快，請稍後再試"
	case syncproto.PeerErrNotAvailable:
		return syncproto.CodeUnsupported, "這個動作不能對其他電腦做"
	case syncproto.PeerErrInvalid:
		return syncproto.CodeInvalid, "指令不合格，或目標就是這台電腦（請直接在這台操作）"
	case "not_sent", "offline":
		return syncproto.CodeOffline, "這台目前沒有連線到 Hub"
	}
	return syncproto.CodeOffline, "Hub 暫時不能處理，請稍後再試"
}

func (s *syncer) submitPeer(v *View, cid string, body map[string]any) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	fail := func(errCode string) {
		_, msg := peerFailure(errCode)
		if errCode == "" {
			errCode = syncproto.CodeInvalid
		}
		r, _ := json.Marshal(map[string]any{"type": "commandResult", "commandId": cid, "state": "rejected", "code": errCode, "message": msg, "tier": nil, "origin": "transport"})
		s.deliverPeer(cid, r)
		t, _ := json.Marshal(map[string]any{"type": "toast", "level": "error", "text": msg})
		s.deliverPeer(cid, t)
	}
	if conn == nil || !conn.features[syncproto.FeaturePeer] {
		fail("not_sent")
		return
	}
	var res syncproto.PeerCmdResult
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := conn.peer.Call(ctx, syncproto.MPeerCmd, syncproto.PeerCmd{CommandID: cid, Cmd: body}, &res); err != nil {
		if code := syncproto.ErrorCode(err); code == "invalid" {
			// 舊版伺服器不認得這個方法
			fail(syncproto.PeerErrNotAvailable)
		}
		// 連線失敗時伺服器可能已執行，留待網頁等結果；不能謊報沒有送出。
		return
	}
	if !res.Accepted {
		fail(res.Error)
	}
}

func (s *syncer) onPeerReply(data json.RawMessage) {
	var r syncproto.PeerReply
	if json.Unmarshal(data, &r) != nil || !syncproto.IsULID(r.CommandID) {
		return
	}
	if !s.deliverPeer(r.CommandID, r.Message) {
		peerOf(s.h).stray.Add(1)
	}
}

// deliverPeer：還在等的 commandId、型錄白名單裡的種類，才轉給發起的檢視（檢視關了就丟掉）；回有沒有對得上等待中的指令
func (s *syncer) deliverPeer(cid string, raw json.RawMessage) bool {
	st := peerOf(s.h)
	st.mu.Lock()
	st.prune()
	p := st.m[cid]
	if p == nil {
		st.mu.Unlock()
		return false
	}
	var msg map[string]any
	typ := ""
	if json.Unmarshal(raw, &msg) == nil && msg != nil {
		typ, _ = msg["type"].(string)
	}
	if typ == "" || !syncproto.PeerReplyAllowed(p.cmd, typ) {
		st.mu.Unlock()
		return true
	}
	if typ == "commandResult" && p.done.IsZero() {
		p.done = time.Now()
	}
	view := p.view
	st.mu.Unlock()
	s.h.mu.Lock()
	if _, ok := s.h.views[view]; ok {
		s.h.sendTo(view, msg)
	}
	s.h.mu.Unlock()
	return true
}
