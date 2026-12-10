package hubserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 裝置通道（wss://伺服器/ws/v1/device）：Authorization: Bearer chd_…（只收標頭），連上後 Hello／Prove 雙向簽章（第 3 節），
// 之後電腦上傳對話清單、對話內容與帳戶狀態；伺服器只送遠端指令的信封（電腦自己驗）。裝置通道沒有任何不經信封叫電腦做事的方法。

const (
	maxDeviceFrame    = 16 << 20
	maxItemBytes      = 512 << 10
	maxItemsPerSync   = 2000
	tokenRotateAfter  = 30 * 24 * time.Hour
	prevTokenLifetime = 24 * time.Hour
)

type deviceConn struct {
	g      *gateway
	s      *Server
	peer   *syncproto.Peer
	id     string
	pubKey string
	served string // 這條 TLS 連線實際送出的葉憑證 SPKI 雜湊
	token  string
	tokCur bool
	out    chan deviceOut

	hello                  *syncproto.HelloRequest
	nonceS, observed, hubK string
	proven                 bool
}

type deviceOut struct {
	method string
	data   any
}

// enqueue 排一則給電腦的訊息（持有 g.mu 也可以呼叫；佇列滿了就關掉連線，電腦重連）
func (c *deviceConn) enqueue(method string, data any) {
	select {
	case c.out <- deviceOut{method, data}:
	default:
		go c.peer.Close(4000, "slow_device")
	}
}

// closeAfterReply：交握失敗時先讓錯誤代碼送到電腦（它據此決定停止或重試），再關掉連線
func (c *deviceConn) closeAfterReply(code websocket.StatusCode, reason string) {
	time.AfterFunc(300*time.Millisecond, func() { c.peer.Close(code, reason) })
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(h[len("Bearer "):])
}

func (s *Server) handleDeviceWS(w http.ResponseWriter, r *http.Request) {
	tok := bearer(r)
	if !strings.HasPrefix(tok, "chd_") || len(tok) > 200 {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	d, current, err := s.st.deviceByToken(syncproto.HashToken(tok), time.Now().UnixMilli())
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if d == nil || d.RevokedAt != 0 || d.Removed {
		apiError(w, http.StatusUnauthorized, "revoked")
		return
	}
	if s.draining() {
		w.Header().Set("Retry-After", "10")
		apiError(w, http.StatusServiceUnavailable, "draining")
		return
	}
	served := s.tracker.get(requestConn(r))
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	ws.SetReadLimit(maxDeviceFrame)
	c := &deviceConn{g: s.gw, s: s, id: d.ID, pubKey: d.PubKey, served: served, token: tok, tokCur: current, out: make(chan deviceOut, 512)}
	c.peer = syncproto.NewPeer(ws, c)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go c.writer(ctx, ws)
	_ = c.peer.Run(ctx)
	s.gw.deviceGone(c)
}

func (c *deviceConn) writer(ctx context.Context, ws *websocket.Conn) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case m := <-c.out:
			if err := c.peer.Send(ctx, m.method, m.data); err != nil {
				return
			}
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := ws.Ping(pctx)
			cancel()
			if err != nil {
				c.peer.Close(websocket.StatusGoingAway, "timeout")
				return
			}
		case <-c.peer.Done():
			return
		}
	}
}

func (c *deviceConn) HandleMsg(context.Context, string, json.RawMessage) {}

func (c *deviceConn) HandleCall(ctx context.Context, method string, data json.RawMessage) (any, error) {
	switch method {
	case syncproto.MHello:
		return c.onHello(data)
	case syncproto.MProve:
		return c.onProve(data)
	}
	if !c.proven {
		return nil, syncproto.CodeError("not_proven")
	}
	if f := deviceCalls[method]; f != nil {
		return f(c.g, c, data)
	}
	switch method {
	case syncproto.MManifest:
		return c.g.manifest(c.id)
	case syncproto.MConversations:
		var p syncproto.ConversationsPublish
		if json.Unmarshal(data, &p) != nil || len(p.Items) > 100000 {
			return nil, syncproto.CodeError("invalid")
		}
		return struct{}{}, c.g.publishList(c.id, p.Items)
	case syncproto.MConvSync:
		var m syncproto.ConvSync
		if json.Unmarshal(data, &m) != nil {
			return nil, syncproto.CodeError("invalid")
		}
		return struct{}{}, c.g.convSync(c.id, &m)
	case syncproto.MState:
		var st syncproto.DeviceState
		if json.Unmarshal(data, &st) != nil || len(st.Accounts) > 200 {
			return nil, syncproto.CodeError("invalid")
		}
		return struct{}{}, c.g.deviceState(c.id, &st, data)
	case syncproto.MCommandResult:
		var r syncproto.CommandResult
		if json.Unmarshal(data, &r) != nil || !syncproto.IsULID(r.CommandID) || len(r.Message) > 4000 {
			return nil, syncproto.CodeError("invalid")
		}
		c.g.mu.Lock()
		c.g.commandResult(c.id, r)
		c.g.mu.Unlock()
		return struct{}{}, nil
	case syncproto.MCommandOutput:
		var o syncproto.CommandOutput
		if json.Unmarshal(data, &o) != nil || !syncproto.IsULID(o.CommandID) || len(o.Message) > 1<<20 {
			return nil, syncproto.CodeError("invalid")
		}
		c.g.mu.Lock()
		c.g.commandOutput(c.id, o)
		c.g.mu.Unlock()
		return struct{}{}, nil
	}
	return nil, syncproto.CodeError("invalid")
}

func randomNonce() string {
	b := make([]byte, syncproto.NonceBytes)
	_, _ = rand.Read(b)
	return syncproto.B64(b)
}

func (c *deviceConn) onHello(data json.RawMessage) (any, error) {
	if c.hello != nil {
		return nil, syncproto.CodeError("invalid")
	}
	if c.s.draining() {
		return nil, syncproto.CodeError("draining")
	}
	var h syncproto.HelloRequest
	if json.Unmarshal(data, &h) != nil {
		return nil, syncproto.CodeError("invalid")
	}
	if h.ProtocolVersion != syncproto.ProtocolVersion {
		return nil, syncproto.CodeError("protocol")
	}
	if h.DeviceID != c.id || !syncproto.IsNonce(h.NonceD) || h.AppVersion == "" || len(h.AppVersion) > 64 || syncproto.HasControl(h.AppVersion) ||
		len(h.MachineName) > 256 || syncproto.HasControl(h.MachineName) || len(h.UserName) > 256 || syncproto.HasControl(h.UserName) {
		return nil, syncproto.CodeError("invalid")
	}
	if c.served == "" || h.ObservedSpkiSHA256 != c.served {
		// 電腦看到的是別張憑證：中間人
		c.s.st.audit("device", "", "device.hello", c.id, "spki_mismatch", nil)
		c.closeAfterReply(4003, syncproto.CloseSpki)
		return nil, syncproto.CodeError(syncproto.CloseSpki)
	}
	now := time.Now().UnixMilli()
	c.hello = &h
	c.nonceS = randomNonce()
	c.observed = h.ObservedSpkiSHA256
	c.hubK = c.s.id.SPKI()
	return syncproto.HelloResponse{ServerTime: now, NonceS: c.nonceS, HubSig: c.s.id.Sign(syncproto.HubHelloPayload(c.id, h.NonceD, c.nonceS, c.observed, now)),
		HubIdentitySpki: c.hubK, Rotation: c.s.id.Rotation(), Features: syncproto.Features(),
		ServerOrigin: c.s.cfg.PublicOrigin}, nil
}

func (c *deviceConn) onProve(data json.RawMessage) (any, error) {
	if c.hello == nil || c.proven {
		return nil, syncproto.CodeError("invalid")
	}
	var p syncproto.ProveRequest
	if json.Unmarshal(data, &p) != nil {
		return nil, syncproto.CodeError("invalid")
	}
	if !syncproto.VerifySPKI(c.pubKey, syncproto.DeviceHelloPayload(c.id, c.nonceS, c.hello.NonceD, c.observed), p.DeviceSig) {
		c.s.st.audit("device", "", "device.prove", c.id, "denied", nil)
		c.closeAfterReply(4003, "invalid")
		return nil, syncproto.CodeError("invalid")
	}
	// 撤銷的複查（Hello 之後才撤銷的也擋得到）
	d, err := c.s.st.device(c.id)
	if err != nil || d == nil || d.RevokedAt != 0 || d.Removed {
		c.closeAfterReply(4001, syncproto.CloseRevoked)
		return nil, syncproto.CodeError(syncproto.CloseRevoked)
	}
	resp := syncproto.ProveResponse{}
	now := time.Now()
	if !c.tokCur || now.Sub(time.UnixMilli(d.TokenIssuedAt)) > tokenRotateAfter {
		nt := syncproto.RandomToken("chd_")
		if err := c.s.st.setDeviceToken(c.id, syncproto.HashToken(nt), syncproto.HashToken(c.token), now.Add(prevTokenLifetime).UnixMilli(), now.UnixMilli()); err == nil {
			resp.TokenRotation = nt
		}
	}
	c.proven = true
	pol, _ := json.Marshal(c.hello.Policy)
	_ = c.s.st.setDeviceSeen(c.id, now.UnixMilli(), c.hello.AppVersion, c.hello.MachineName, c.hello.UserName, string(pol))
	c.s.st.audit("device", "", "device.hello", c.id, "ok", map[string]any{"appVersion": c.hello.AppVersion})
	c.g.deviceProven(c)
	return resp, nil
}

// ---- 閘道這一側 ----

func (g *gateway) deviceProven(c *deviceConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.devices[c.id]
	if d == nil {
		go c.peer.Close(4001, syncproto.CloseRevoked)
		return
	}
	if d.conn != nil && d.conn != c {
		go d.conn.peer.Close(4000, syncproto.CloseReplaced)
	}
	d.conn = c
	d.policy = c.hello.Policy
	d.row.AppVersion, d.row.MachineName, d.row.UserName = c.hello.AppVersion, c.hello.MachineName, c.hello.UserName
	d.row.LastSeenAt = time.Now().UnixMilli()
	g.markDevices()
	g.markAccounts()
	g.markList()
	g.refreshOpenHeaders(c.id)
	for _, f := range provenHooks {
		f(g, c)
	}
}

func (g *gateway) deviceGone(c *deviceConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.devices[c.id]
	if d == nil || d.conn != c {
		return
	}
	d.conn = nil
	d.row.LastSeenAt = time.Now().UnixMilli()
	g.s.st.setDeviceLastSeen(c.id, d.row.LastSeenAt)
	g.markDevices()
	g.markAccounts()
	g.markList()
	g.refreshOpenHeaders(c.id)
	for _, f := range goneHooks {
		f(g, c)
	}
}

// refreshOpenHeaders：電腦上線、離線時開著它的對話的標頭要重送（執行中、「電腦離線」）
func (g *gateway) refreshOpenHeaders(deviceID string) {
	for id, c := range g.convs {
		if c.deviceID == deviceID {
			g.sendToOpen(id, map[string]any{"type": "header", "conversationId": id, "header": g.headerView(c)})
		}
	}
}

func (g *gateway) manifest(deviceID string) (any, error) {
	g.mu.Lock()
	type entry struct{ id, local, meta string }
	var list []entry
	for id, c := range g.convs {
		if c.deviceID == deviceID {
			list = append(list, entry{id, c.localID, c.metaHash})
		}
	}
	g.mu.Unlock()
	out := syncproto.ManifestResponse{Conversations: map[string]string{}}
	for _, e := range list {
		rows, err := g.s.st.itemRefs(e.id)
		if err != nil {
			return nil, syncproto.CodeError("unavailable")
		}
		refs := make([]syncproto.ItemRef, len(rows))
		for i, r := range rows {
			refs[i] = syncproto.ItemRef{ID: r.ID, Hash: r.Hash}
		}
		out.Conversations[e.local] = syncproto.ConvDigest(e.meta, refs)
	}
	return out, nil
}

// publishList：整份對話清單（電腦的本機 id）。清單外的、這台的對話在伺服器上刪除；一輪結束或新的等待卡片時標未讀與通知
func (g *gateway) publishList(deviceID string, items []syncproto.ConvSummary) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now().UnixMilli()
	seen := map[string]bool{}
	for _, it := range items {
		if it.ID == "" || len(it.ID) > 128 || len(it.Title) > 4096 || syncproto.HasControl(it.Title) {
			continue
		}
		sid := syncproto.ServerConversationID(deviceID, it.ID)
		seen[sid] = true
		c := g.convs[sid]
		isNew := c == nil
		if isNew {
			c = &convState{id: sid, deviceID: deviceID, localID: it.ID}
		}
		if !isNew && c.sum == it {
			continue
		}
		old := c.sum
		c.sum = it
		c.receivedAt = now
		b, _ := json.Marshal(it)
		if err := g.s.st.upsertConvSummary(&convRow{ID: sid, DeviceID: deviceID, LocalID: it.ID, Summary: string(b), ReceivedAt: now}); err != nil {
			return syncproto.CodeError("unavailable")
		}
		g.convs[sid] = c
		g.markList()
		if isNew {
			g.convAppeared(sid)
			continue
		}
		var kind string
		switch {
		case old.Running && !it.Running:
			kind = "completed"
		case !old.Waiting && it.Waiting:
			kind = "approval"
		}
		if kind != "" {
			g.attention(c, kind)
		}
		if old.Title != it.Title || old.AccountID != it.AccountID {
			g.sendToOpen(sid, map[string]any{"type": "header", "conversationId": sid, "header": g.headerView(c)})
		}
	}
	for id, c := range g.convs {
		if c.deviceID == deviceID && !seen[id] {
			if err := g.s.st.deleteConversation(id); err != nil {
				return syncproto.CodeError("unavailable")
			}
			delete(g.convs, id)
			g.markList()
			g.broadcast(map[string]any{"type": "conversationClosed", "conversationId": id})
		}
	}
	return nil
}

// attention：沒有任何連線看見這個對話就標未讀；看不到它的連線收 notify
func (g *gateway) attention(c *convState, kind string) {
	if !g.seenByAny(c.id) && !c.unread {
		c.unread = true
		g.s.st.setUnread(c.id, true)
	}
	msg := map[string]any{"type": "notify", "conversationId": c.id, "kind": kind, "title": c.sum.Title, "deviceName": g.deviceName(c.deviceID)}
	for bc := range g.browsers {
		if bc.inited && !bc.visibleTo(c.id) {
			bc.send(msg)
		}
	}
}

func (g *gateway) convSync(deviceID string, m *syncproto.ConvSync) error {
	if len(m.Items) > maxItemsPerSync || len(m.Removed) > maxItemsPerSync {
		return syncproto.CodeError("invalid")
	}
	sid := syncproto.ServerConversationID(deviceID, m.ConversationID)
	rows := make([]itemRow, 0, len(m.Items))
	for _, raw := range m.Items {
		if len(raw) > maxItemBytes {
			return syncproto.CodeError("invalid")
		}
		var head struct {
			ID  string `json:"id"`
			Seq int64  `json:"seq"`
		}
		if json.Unmarshal(raw, &head) != nil || head.ID == "" || len(head.ID) > 128 {
			return syncproto.CodeError("invalid")
		}
		rows = append(rows, itemRow{ID: head.ID, Seq: head.Seq, Hash: syncproto.HashBytes(raw), JSON: string(raw)})
	}
	g.mu.Lock()
	c := g.convs[sid]
	g.mu.Unlock()
	if c == nil || c.deviceID != deviceID {
		return syncproto.CodeError("unknown_conversation")
	}
	if err := g.s.st.applyItems(sid, m.Reset, rows, m.Removed); err != nil {
		return syncproto.CodeError("unavailable")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c = g.convs[sid]; c == nil {
		return nil
	}
	for _, hook := range convItemHooks {
		hook(g, deviceID, sid, m)
	}
	metaChanged := len(m.Header) > 0 || len(m.Composer) > 0
	if len(m.Header) > 0 {
		c.header = append(json.RawMessage{}, m.Header...)
	}
	if len(m.Composer) > 0 {
		c.composer = append(json.RawMessage{}, m.Composer...)
	}
	if metaChanged {
		c.metaHash = syncproto.MetaHash(c.header, c.composer)
		if err := g.s.st.setConvMeta(sid, string(c.header), string(c.composer), c.metaHash); err != nil {
			return syncproto.CodeError("unavailable")
		}
	}
	if m.Reset {
		g.sendToOpen(sid, g.conversationSnapshot(c, nil))
		return nil
	}
	for _, r := range rows {
		g.sendToOpen(sid, map[string]any{"type": "item", "conversationId": sid, "item": json.RawMessage(r.JSON)})
	}
	for _, id := range m.Removed {
		g.sendToOpen(sid, map[string]any{"type": "removeItem", "conversationId": sid, "itemId": id})
	}
	if len(m.Header) > 0 {
		g.sendToOpen(sid, map[string]any{"type": "header", "conversationId": sid, "header": g.headerView(c)})
	}
	if len(m.Composer) > 0 {
		g.sendToOpen(sid, map[string]any{"type": "composer", "conversationId": sid, "composer": g.composerView(c)})
	}
	return nil
}

func (g *gateway) deviceState(deviceID string, st *syncproto.DeviceState, raw json.RawMessage) error {
	if err := g.s.st.setDeviceState(deviceID, string(raw)); err != nil {
		return syncproto.CodeError("unavailable")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.devices[deviceID]
	if d == nil {
		return nil
	}
	d.accounts = decodeAccounts(st.Accounts)
	d.cli = st.Cli
	if st.Policy != d.policy {
		d.policy = st.Policy
		pol, _ := json.Marshal(st.Policy)
		_ = g.s.st.setDeviceSeen(deviceID, time.Now().UnixMilli(), d.row.AppVersion, d.row.MachineName, d.row.UserName, string(pol))
		g.markDevices()
	}
	g.markAccounts()
	return nil
}
