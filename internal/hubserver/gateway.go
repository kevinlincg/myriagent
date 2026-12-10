package hubserver

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// gateway 是伺服器的記憶體狀態：裝置名冊與它們的連線、所有電腦的對話（摘要、標頭、輸入區；項目在資料庫）、
// 瀏覽器的連線與伺服器草稿、轉給電腦的指令。所有欄位都在 mu 底下改；送給瀏覽器的訊息排進各連線自己的佇列，不會卡住 mu。
type gateway struct {
	s  *Server
	mu sync.Mutex

	devices    map[string]*devState
	convs      map[string]*convState
	browsers   map[*browserConn]struct{}
	drafts     map[string]*draft
	pending    map[string]*pendingCmd
	tombstones map[string]tombstone
	prefs      map[string]json.RawMessage

	listDirty, accountsDirty, devicesDirty bool
	kick                                   chan struct{}
	stop                                   chan struct{}
}

type devState struct {
	row      deviceRow
	conn     *deviceConn
	policy   syncproto.Policy
	accounts []map[string]any
	cli      map[string]json.RawMessage
}

func (d *devState) online() bool { return d.conn != nil }

type convState struct {
	id, deviceID, localID string
	sum                   syncproto.ConvSummary
	header, composer      json.RawMessage
	metaHash              string
	unread                bool
	receivedAt            int64
}

func newGateway(s *Server) (*gateway, error) {
	g := &gateway{s: s, devices: map[string]*devState{}, convs: map[string]*convState{}, browsers: map[*browserConn]struct{}{},
		drafts: map[string]*draft{}, pending: map[string]*pendingCmd{}, tombstones: map[string]tombstone{}, kick: make(chan struct{}, 1), stop: make(chan struct{})}
	devs, err := s.st.devices()
	if err != nil {
		return nil, err
	}
	for _, d := range devs {
		ds := &devState{row: *d}
		_ = json.Unmarshal([]byte(d.Policy), &ds.policy)
		var st syncproto.DeviceState
		if json.Unmarshal([]byte(d.State), &st) == nil {
			ds.accounts = decodeAccounts(st.Accounts)
			ds.cli = st.Cli
		}
		g.devices[d.ID] = ds
	}
	convs, err := s.st.conversations()
	if err != nil {
		return nil, err
	}
	for _, c := range convs {
		cs := &convState{id: c.ID, deviceID: c.DeviceID, localID: c.LocalID, metaHash: c.MetaHash, unread: c.Unread, receivedAt: c.ReceivedAt}
		_ = json.Unmarshal([]byte(c.Summary), &cs.sum)
		if c.Header != "" {
			cs.header = json.RawMessage(c.Header)
		}
		if c.Composer != "" {
			cs.composer = json.RawMessage(c.Composer)
		}
		g.convs[c.ID] = cs
	}
	g.prefs = s.st.prefs()
	go g.loop()
	return g, nil
}

func decodeAccounts(raw []json.RawMessage) []map[string]any {
	out := []map[string]any{}
	for _, r := range raw {
		var m map[string]any
		if json.Unmarshal(r, &m) == nil && m != nil {
			out = append(out, m)
		}
	}
	return out
}

func (g *gateway) close() {
	select {
	case <-g.stop:
	default:
		close(g.stop)
	}
}

func (g *gateway) markList()     { g.listDirty = true; g.wake() }
func (g *gateway) markAccounts() { g.accountsDirty = true; g.wake() }
func (g *gateway) markDevices()  { g.devicesDirty = true; g.wake() }

func (g *gateway) wake() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

// loop 合併送出清單類的整份取代（最多每 100 ms 一次），每秒檢查指令逾時與跨日
func (g *gateway) loop() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-g.kick:
			time.Sleep(100 * time.Millisecond)
		case <-tick.C:
			g.mu.Lock()
			g.expireCommands(time.Now())
			for _, f := range gatewayTicks {
				f(g, time.Now())
			}
			for bc := range g.browsers {
				if bc.inited && bc.dayChanged(time.Now()) {
					g.listDirty = true
				}
			}
			g.mu.Unlock()
		}
		g.mu.Lock()
		g.flushSnapshots()
		g.mu.Unlock()
	}
}

func (g *gateway) flushSnapshots() {
	if !g.listDirty && !g.accountsDirty && !g.devicesDirty {
		return
	}
	var accounts, devices any
	if g.accountsDirty {
		accounts = map[string]any{"type": "accounts", "accounts": g.accountViews()}
	}
	if g.devicesDirty {
		devices = map[string]any{"type": "devices", "devices": g.deviceViews()}
	}
	for bc := range g.browsers {
		if !bc.inited {
			continue
		}
		if g.listDirty {
			bc.sendSnapshot("conversations", map[string]any{"type": "conversations", "items": g.conversationList(bc)})
		}
		if accounts != nil {
			bc.sendSnapshot("accounts", accounts)
		}
		if devices != nil {
			bc.sendSnapshot("devices", devices)
		}
	}
	g.listDirty, g.accountsDirty, g.devicesDirty = false, false, false
}

// ---- 名冊的變化（配對、撤銷、移除）----

func (g *gateway) deviceAdded(d *deviceRow) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.devices[d.ID] = &devState{row: *d}
	g.markDevices()
	g.markAccounts()
}

func (g *gateway) deviceRevoked(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.devices[id]
	if d == nil {
		return
	}
	d.row.RevokedAt = time.Now().UnixMilli()
	if d.conn != nil {
		go d.conn.peer.Close(4001, syncproto.CloseRevoked)
		d.conn = nil
	}
	g.markDevices()
	g.markAccounts()
	g.markList()
}

func (g *gateway) deviceRemoved(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.devices, id)
	for cid, c := range g.convs {
		if c.deviceID == id {
			delete(g.convs, cid)
			g.broadcast(map[string]any{"type": "conversationClosed", "conversationId": cid})
		}
	}
	g.markDevices()
	g.markAccounts()
	g.markList()
}

func (g *gateway) deviceName(id string) any {
	if d := g.devices[id]; d != nil {
		return d.row.Name
	}
	return nil
}

func (g *gateway) deviceOnline(id string) bool {
	d := g.devices[id]
	return d != nil && d.online() && d.row.RevokedAt == 0
}

// ---- 送給瀏覽器的形狀 ----

func (g *gateway) deviceViews() []map[string]any {
	list := make([]*devState, 0, len(g.devices))
	for _, d := range g.devices {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool {
		ri, rj := list[i].row.RevokedAt != 0, list[j].row.RevokedAt != 0
		if ri != rj {
			return !ri
		}
		return list[i].row.CreatedAt < list[j].row.CreatedAt
	})
	out := []map[string]any{}
	for _, d := range list {
		var revoked any
		if d.row.RevokedAt != 0 {
			revoked = map[string]any{"at": d.row.RevokedAt, "reason": d.row.RevokeReason}
		}
		var lastSeen any
		if d.row.LastSeenAt > 0 {
			lastSeen = d.row.LastSeenAt
		}
		level := d.policy.RemoteControlLevel
		if level == "" {
			level = "Off"
		}
		out = append(out, map[string]any{"id": d.row.ID, "name": d.row.Name, "signedName": d.row.SignedName, "self": false,
			"machineName": nilIfBlank(d.row.MachineName), "appVersion": nilIfBlank(d.row.AppVersion), "fingerprint": syncproto.Fingerprint(d.row.PubKey),
			"keyStorage": d.row.KeyStorage, "online": d.online() && d.row.RevokedAt == 0, "lastSeenAt": lastSeen, "remoteControlLevel": level,
			"allowRemoteFullAccess": d.policy.AllowRemoteFullAccess, "allowRemoteExec": false, "verified": nil, "revoked": revoked})
	}
	return out
}

func nilIfBlank(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// accountViews：瀏覽器版的帳戶一律是邏輯帳戶：先列帳戶目錄裡的（accounts_views.go），再列還沒進目錄的本機帳戶（以推得的 id，一台一列）
func (g *gateway) accountViews() []map[string]any {
	ids := make([]string, 0, len(g.devices))
	active := 0
	for id, d := range g.devices {
		if d.row.RevokedAt == 0 && !d.row.Removed {
			ids = append(ids, id)
			if len(d.accounts) > 0 {
				active++
			}
		}
	}
	sort.Slice(ids, func(i, j int) bool { return g.devices[ids[i]].row.CreatedAt < g.devices[ids[j]].row.CreatedAt })
	out := g.catalogAccountViews()
	for _, id := range ids {
		d := g.devices[id]
		for _, a := range d.accounts {
			local, _ := a["id"].(string)
			if local == "" || g.legacyHidden(id, a) {
				continue
			}
			v := legacyAccountView(a)
			lid := syncproto.LogicalAccountID(id, local)
			v["id"], v["logicalId"], v["remoteOnly"], v["isSystemDefault"], v["configDirectory"] = lid, lid, false, false, nil
			v["safeMode"], v["existingFolder"] = false, false
			if label, _ := a["label"].(string); active > 1 && label != "" {
				v["label"] = label + "（" + d.row.Name + "）"
			}
			if !d.online() {
				v["sessions"] = map[string]any{"open": 0, "running": 0, "waiting": 0, "background": 0, "programs": 0, "subagents": 0}
			}
			delete(v, "programs")
			delete(v, "subagentList")
			delete(v, "otherSessions")
			status, _ := a["status"].(string)
			statusText, _ := a["statusText"].(string)
			v["devices"] = []map[string]any{{"deviceId": id, "deviceName": d.row.Name, "self": false, "status": status, "statusText": statusText,
				"email": a["email"], "plan": a["plan"], "accessExpiresAt": nil, "loginExpiresAt": a["loginExpiresAt"], "identityOk": true,
				"usagePoller": true, "online": d.online(), "checkedAt": nil}}
			v["otherSessions"] = nil
			out = append(out, v)
		}
	}
	return out
}

// localAccount：邏輯帳戶 → (電腦, 本機帳戶)（目錄帳戶挑最適合的那台；不在目錄的以推得的 id 比對）
func (g *gateway) localAccount(logical string) (deviceID, local string, acct map[string]any) {
	if dev, l, a, ok := g.catalogLocal(logical); ok {
		return dev, l, a
	}
	for id, d := range g.devices {
		if d.row.RevokedAt != 0 {
			continue
		}
		for _, a := range d.accounts {
			l, _ := a["id"].(string)
			if l != "" && syncproto.LogicalAccountID(id, l) == logical && !g.legacyHidden(id, a) {
				return id, l, a
			}
		}
	}
	return "", "", nil
}

func groupLabel(updated, now time.Time) string {
	y1, m1, d1 := updated.Date()
	y2, m2, d2 := now.Date()
	loc := now.Location()
	days := time.Date(y2, m2, d2, 0, 0, 0, 0, loc).Sub(time.Date(y1, m1, d1, 0, 0, 0, 0, loc)).Hours() / 24
	switch {
	case days <= 0:
		return "今天"
	case days <= 1:
		return "昨天"
	case days <= 7:
		return "過去 7 天"
	case days <= 30:
		return "過去 30 天"
	case y1 == y2:
		return fmt.Sprintf("%d 月", int(m1))
	default:
		return fmt.Sprintf("%d 年 %d 月", y1, int(m1))
	}
}

// displayUpdated：顯示用的更新時間取電腦送的時間，但不晚於伺服器收到的時間
func (c *convState) displayUpdated() int64 {
	if c.sum.UpdatedAt > 0 && (c.receivedAt == 0 || c.sum.UpdatedAt <= c.receivedAt) {
		return c.sum.UpdatedAt
	}
	return c.receivedAt
}

func (g *gateway) summaryView(c *convState, loc *time.Location) map[string]any {
	online := g.deviceOnline(c.deviceID)
	wd := ""
	if c.sum.CustomFolder {
		wd = c.sum.WorkingDirectory
	}
	updated := c.displayUpdated()
	return map[string]any{"id": c.id, "accountId": g.logicalOf(c.deviceID, c.sum.AccountID), "provider": c.sum.Provider,
		"title": c.sum.Title, "group": groupLabel(time.UnixMilli(updated).In(loc), time.Now().In(loc)), "updatedAt": updated,
		"workingDirectory": wd, "customFolder": c.sum.CustomFolder, "running": online && c.sum.Running, "waiting": c.sum.Waiting,
		"unread": c.unread, "deviceId": c.deviceID, "deviceName": g.deviceName(c.deviceID), "deviceOnline": online}
}

func (g *gateway) conversationList(bc *browserConn) []map[string]any {
	list := make([]*convState, 0, len(g.convs))
	for _, c := range g.convs {
		if d := g.devices[c.deviceID]; d == nil || d.row.Removed {
			continue
		}
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].displayUpdated(), list[j].displayUpdated()
		if a != b {
			return a > b
		}
		return list[i].id < list[j].id
	})
	if len(list) > 1000 {
		list = list[:1000]
	}
	loc := time.Local
	if bc != nil {
		loc = bc.location()
	}
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		out = append(out, g.summaryView(c, loc))
	}
	return out
}

// headerView：電腦送的標頭換成伺服器的 id 與邏輯帳戶，補上電腦的名稱與在線；電腦離線時不是執行中、狀態寫「電腦離線」
func (g *gateway) headerView(c *convState) map[string]any {
	h := map[string]any{}
	if len(c.header) > 0 {
		_ = json.Unmarshal(c.header, &h)
	}
	online := g.deviceOnline(c.deviceID)
	h["id"] = c.id
	h["accountId"] = g.logicalOf(c.deviceID, c.sum.AccountID)
	h["provider"] = c.sum.Provider
	h["title"] = c.sum.Title
	h["deviceId"] = c.deviceID
	h["deviceName"] = g.deviceName(c.deviceID)
	h["deviceOnline"] = online
	h["recentFolders"] = []string{}
	h["commands"] = []any{}
	h["restart"] = nil
	h["context"] = nil
	h["isDraft"] = false
	h["accountMissing"] = false
	if custom, _ := h["customFolder"].(bool); !custom {
		h["workingDirectory"] = ""
	}
	if _, ok := h["models"]; !ok {
		h["models"] = []map[string]any{{"value": "default", "label": "預設"}}
	}
	if _, ok := h["permissionModes"]; !ok {
		h["permissionModes"] = permissionModes(c.sum.Provider)
	}
	if !online {
		h["running"] = false
		h["status"] = "電腦離線"
		h["startedAt"] = nil
	}
	return h
}

func (g *gateway) composerView(c *convState) any {
	var m map[string]any
	if len(c.composer) > 0 && json.Unmarshal(c.composer, &m) == nil && m != nil {
		m["attachments"] = []any{}
		return m
	}
	return map[string]any{"attachments": []any{}, "busy": false, "busyText": nil, "queue": []any{}, "steering": nil}
}

func permissionModes(provider string) []map[string]any {
	if provider == "Codex" {
		return []map[string]any{
			{"value": "Ask", "label": "每步詢問", "description": "沙箱內執行，每個指令先問你"},
			{"value": "Auto", "label": "自動", "description": "沙箱內自動執行，需要更多權限時才問"},
			{"value": "FullAccess", "label": "完全自動", "description": "完全存取、一律放行"},
		}
	}
	return []map[string]any{
		{"value": "Ask", "label": "每步詢問", "description": "執行指令、修改檔案前先問你"},
		{"value": "AcceptEdits", "label": "自動接受編輯", "description": "修改檔案與 mkdir、rm、mv 等檔案指令不再詢問，其他指令仍會問"},
		{"value": "Plan", "label": "規劃模式", "description": "只讀取與分析，先提出計畫給你確認"},
		{"value": "Auto", "label": "自動", "description": "由代理判斷，高風險操作才問"},
		{"value": "FullAccess", "label": "完全自動", "description": "一律放行，不再詢問"},
	}
}

var roamingKeys = []string{"theme", "fontSize", "enterToSend", "notifications"}

func (g *gateway) settingsView() map[string]any {
	out := map[string]any{"theme": "dark", "fontSize": 14, "enterToSend": true, "notifications": true}
	for _, k := range roamingKeys {
		if v, ok := g.prefs[k]; ok {
			var x any
			if json.Unmarshal(v, &x) == nil {
				out[k] = x
			}
		}
	}
	return out
}

func (g *gateway) initMsg(bc *browserConn, mode string) map[string]any {
	m := g.initBase(bc, mode)
	for k, f := range browserInits {
		m[k] = f(g, bc)
	}
	return m
}

func (g *gateway) initBase(bc *browserConn, mode string) map[string]any {
	return map[string]any{
		"type": "init", "mode": mode, "popoutConversationId": nil,
		"app":      map[string]any{"version": g.s.cfg.Version, "build": g.s.cfg.Build, "commitAt": nil},
		"settings": g.settingsView(), "accounts": g.accountViews(), "conversations": g.conversationList(bc),
		"cli": map[string]any{}, "providers": providerViews(), "devicesCli": g.devicesCli(), "appUpdate": nil, "layout": nil,
		"restoredDrafts": []string{}, "remote": map[string]any{"mode": "browser", "deviceId": nil, "devices": g.deviceViews(), "sync": nil},
		"tokens": nil, "health": nil, "schedules": nil, "viewer": map[string]any{"role": "owner"},
	}
}

func (g *gateway) devicesCli() map[string]any {
	out := map[string]any{}
	for id, d := range g.devices {
		if d.row.RevokedAt == 0 && len(d.cli) > 0 {
			out[id] = d.cli
		}
	}
	return out
}

func providerViews() []map[string]any {
	out := []map[string]any{}
	for _, p := range [][2]string{{"Claude", "Claude Code"}, {"Codex", "Codex"}, {"Antigravity", "Antigravity"}, {"Grok", "Grok Build"}} {
		out = append(out, map[string]any{"key": p[0], "name": p[1], "isolatedAccounts": p[0] != "Antigravity", "safeMode": false, "existingFolders": []any{}})
	}
	return out
}

// broadcast 給所有收過 init 的瀏覽器連線（持有 mu）
func (g *gateway) broadcast(msg any) {
	for bc := range g.browsers {
		if bc.inited {
			bc.send(msg)
		}
	}
}

func (g *gateway) sendToOpen(convID string, msg any) {
	for bc := range g.browsers {
		if bc.inited && bc.open[convID] {
			bc.send(msg)
		}
	}
}

func (g *gateway) controlMsg() map[string]any {
	return map[string]any{"type": "control", "tier1Until": nil, "tier2Until": nil, "defaultPassword": g.s.defaultPassword()}
}

// ---- 工作階段的變化 ----

func (g *gateway) sessionRevoked(idHash string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for bc := range g.browsers {
		if bc.session == idHash {
			go bc.peer.Close(4401, "unauthenticated")
		}
	}
}

func (g *gateway) sessionsRevokedExcept(keep string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for bc := range g.browsers {
		if bc.session != keep {
			go bc.peer.Close(4401, "unauthenticated")
		}
	}
}

func (g *gateway) passwordStateChanged() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.broadcast(g.controlMsg())
}

func logf(format string, args ...any) { log.Printf(format, args...) }
