package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 瀏覽器通道（wss://伺服器/ws/v1/browser，擁有者 cookie，Origin 必須是本站）：網頁的 transport-hub.js 以
//   call Cmd {commandId, cmd}     → {accepted, commandId?, error?}
//   call ClientState {visible, focused, openConversationIds, tzOffsetMinutes, features?}
// 送指令與狀態；伺服器以 msg Msg {…} 推第一節的宿主訊息（init、conversations、conversation、item…）。
// 上限同 web-protocol 第六節第 11 點：單則 128 KB、每條連線每秒 20 次（突發 50）、每個工作階段 8 條、全部 32 條。

const (
	maxBrowserFrame      = 128 * 1024
	maxBrowserPerSession = 8
	maxBrowsers          = 32
	browserQueue         = 2048
)

type browserConn struct {
	g       *gateway
	peer    *syncproto.Peer
	session string
	label   string
	uvAt    int64
	out     chan []byte
	closed  bool

	// 以下在 g.mu 底下
	ready, inited bool
	mode          string
	open          map[string]bool
	visibleList   map[string]bool
	vis, focused  bool
	openIDs       map[string]bool
	tz            int
	day           string
	tokens        float64
	refill        time.Time
	toastAt       map[string]time.Time
}

func (bc *browserConn) location() *time.Location {
	return time.FixedZone("client", -bc.tz*60)
}

func (bc *browserConn) dayChanged(now time.Time) bool {
	d := now.In(bc.location()).Format("2006-01-02")
	if d == bc.day {
		return false
	}
	changed := bc.day != ""
	bc.day = d
	return changed
}

// send 排一則訊息（持有 g.mu）；佇列滿了（慢用戶端）就關掉這條連線，網頁重連後拿新的 init
func (bc *browserConn) send(msg any) {
	if bc.closed {
		return
	}
	b, err := json.Marshal(msg)
	if err != nil {
		logf("瀏覽器訊息轉 JSON 失敗：%v", err)
		return
	}
	select {
	case bc.out <- b:
	default:
		bc.closed = true
		go bc.peer.Close(4000, "slow_client")
	}
}

func (bc *browserConn) sendSnapshot(_ string, msg any) { bc.send(msg) }

// allow：每條連線每秒 20 次、突發 50
func (bc *browserConn) allow(now time.Time) bool {
	if bc.refill.IsZero() {
		bc.tokens, bc.refill = 50, now
	}
	bc.tokens += now.Sub(bc.refill).Seconds() * 20
	if bc.tokens > 50 {
		bc.tokens = 50
	}
	bc.refill = now
	if bc.tokens < 1 {
		return false
	}
	bc.tokens--
	return true
}

func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request) {
	ss := s.sessionFrom(r)
	if ss == nil {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	if s.defaultPassword() {
		apiError(w, http.StatusForbidden, "password_change_required")
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionNoContextTakeover})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxBrowserFrame + 1024)
	g := s.gw
	bc := &browserConn{g: g, session: ss.idHash, label: issuerLabel(r.UserAgent()), uvAt: ss.row.LastUvAt, out: make(chan []byte, browserQueue),
		open: map[string]bool{}, visibleList: map[string]bool{}, openIDs: map[string]bool{}, toastAt: map[string]time.Time{}, vis: true}
	bc.peer = syncproto.NewPeer(conn, bc)
	g.mu.Lock()
	perSession := 0
	for x := range g.browsers {
		if x.session == ss.idHash {
			perSession++
		}
	}
	tooMany := perSession >= maxBrowserPerSession || len(g.browsers) >= maxBrowsers
	if !tooMany && !s.draining() {
		g.browsers[bc] = struct{}{}
	}
	g.mu.Unlock()
	if tooMany {
		_ = conn.Close(4429, "too_many_connections")
		return
	}
	if s.draining() {
		_ = conn.Close(websocket.StatusTryAgainLater, "draining")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go bc.writer(ctx)
	_ = bc.peer.Run(ctx)
	g.mu.Lock()
	delete(g.browsers, bc)
	bc.closed = true
	close(bc.out)
	g.dropSessionDraftsLater(bc.session)
	g.mu.Unlock()
}

// writer 依序寫出佇列裡的訊息；閒置 15 秒送一則 Ping（網頁以它判斷連線還活著）
func (bc *browserConn) writer(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case b, ok := <-bc.out:
			if !ok {
				return
			}
			if err := bc.peer.SendRaw(ctx, "Msg", b); err != nil {
				return
			}
		case <-t.C:
			if err := bc.peer.Send(ctx, "Ping", struct{}{}); err != nil {
				return
			}
		case <-bc.peer.Done():
			return
		}
	}
}

// issuerLabel：信封的 issuer.label（瀏覽器與作業系統，≤64 字、沒有控制字元）
func issuerLabel(ua string) string {
	browser := "瀏覽器"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	os := ""
	switch {
	case strings.Contains(ua, "Windows"):
		os = "Windows"
	case strings.Contains(ua, "Android"):
		os = "Android"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"):
		os = "iOS"
	case strings.Contains(ua, "Mac OS X"):
		os = "macOS"
	case strings.Contains(ua, "Linux"):
		os = "Linux"
	}
	if os == "" {
		return browser
	}
	return browser + "・" + os
}

// ---- 呼叫 ----

type cmdResult struct {
	Accepted  bool   `json:"accepted"`
	CommandID string `json:"commandId,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (bc *browserConn) HandleMsg(context.Context, string, json.RawMessage) {}

func (bc *browserConn) HandleCall(_ context.Context, method string, data json.RawMessage) (any, error) {
	g := bc.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if !bc.allow(time.Now()) {
		if method == "Cmd" {
			return cmdResult{Accepted: false, Error: "rate_limited"}, nil
		}
		return nil, syncproto.CodeError("rate_limited")
	}
	switch method {
	case "Cmd":
		if len(data) > maxBrowserFrame || syncproto.StrictJSON(data, 9) != nil {
			return cmdResult{Error: "invalid"}, nil
		}
		var top map[string]json.RawMessage
		if json.Unmarshal(data, &top) != nil {
			return cmdResult{Error: "invalid"}, nil
		}
		for k := range top {
			if k != "commandId" && k != "envelope" && k != "cmd" {
				return cmdResult{Error: "invalid"}, nil
			}
		}
		var cid string
		if raw, ok := top["commandId"]; ok && string(raw) != "null" {
			if json.Unmarshal(raw, &cid) != nil || !syncproto.IsULID(cid) {
				return cmdResult{Error: "invalid"}, nil
			}
		}
		if _, ok := top["envelope"]; ok {
			return cmdResult{CommandID: cid, Error: "not_available"}, nil
		}
		var cmd map[string]any
		if json.Unmarshal(top["cmd"], &cmd) != nil || cmd == nil {
			return cmdResult{CommandID: cid, Error: "invalid"}, nil
		}
		if !withinShape(cmd) {
			return cmdResult{CommandID: cid, Error: "invalid"}, nil
		}
		res := g.handleCmd(bc, cid, cmd)
		res.CommandID = cid
		return res, nil
	case "ClientState":
		var st struct {
			Visible             *bool    `json:"visible"`
			Focused             *bool    `json:"focused"`
			OpenConversationIDs []string `json:"openConversationIds"`
			TzOffsetMinutes     *float64 `json:"tzOffsetMinutes"`
		}
		if json.Unmarshal(data, &st) != nil || st.Visible == nil || st.Focused == nil || st.TzOffsetMinutes == nil ||
			*st.TzOffsetMinutes != float64(int(*st.TzOffsetMinutes)) || *st.TzOffsetMinutes < -840 || *st.TzOffsetMinutes > 840 ||
			len(st.OpenConversationIDs) > 100 {
			return nil, syncproto.CodeError("invalid")
		}
		tz := int(*st.TzOffsetMinutes)
		if tz != bc.tz {
			bc.tz = tz
			bc.day = ""
			g.markList()
		}
		bc.vis, bc.focused = *st.Visible, *st.Focused
		bc.openIDs = map[string]bool{}
		for _, id := range st.OpenConversationIDs {
			if syncproto.IsConversationID(id) {
				bc.openIDs[id] = true
			}
		}
		g.clearSeen(bc)
		return map[string]any{}, nil
	}
	return nil, syncproto.CodeError("invalid")
}

// withinShape：讀名稱之前的第一段上限（深度 8、節點 4096、字串 16,000、屬性名 4096）
func withinShape(v any) bool {
	count := 0
	var walk func(x any, depth int) bool
	walk = func(x any, depth int) bool {
		count++
		if count > 4096 || depth > 8 {
			return false
		}
		switch t := x.(type) {
		case map[string]any:
			for k, y := range t {
				if len(k) > 4096 {
					return false
				}
				d := depth
				if isContainer(y) {
					d++
				}
				if !walk(y, d) {
					return false
				}
			}
		case []any:
			for _, y := range t {
				d := depth
				if isContainer(y) {
					d++
				}
				if !walk(y, d) {
					return false
				}
			}
		case string:
			return len([]rune(t)) <= 16000
		}
		return true
	}
	return walk(v, 1)
}

func isContainer(x any) bool {
	switch x.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}

// ---- 看得到、看見、未讀（web-protocol 第六節第 8 點）----

func (bc *browserConn) visibleTo(conv string) bool {
	return bc.inited && bc.vis && (bc.visibleList[conv] || bc.openIDs[conv])
}

func (bc *browserConn) sees(conv string) bool { return bc.visibleTo(conv) && bc.focused }

// clearSeen：這條連線看見的對話清掉未讀
func (g *gateway) clearSeen(bc *browserConn) {
	for id, c := range g.convs {
		if c.unread && bc.sees(id) {
			c.unread = false
			g.s.st.setUnread(id, false)
			g.markList()
		}
	}
}

func (g *gateway) seenByAny(conv string) bool {
	for bc := range g.browsers {
		if bc.sees(conv) {
			return true
		}
	}
	return false
}

// toast 給一條連線（同一則 10 秒內只送一次）
func (bc *browserConn) toast(level, text string) {
	now := time.Now()
	if t, ok := bc.toastAt[text]; ok && now.Sub(t) < 10*time.Second {
		return
	}
	bc.toastAt[text] = now
	bc.send(map[string]any{"type": "toast", "level": level, "text": text})
}
