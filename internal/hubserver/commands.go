package hubserver

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 瀏覽器的指令（web-protocol 第六節第 9 點）：伺服器自己處理的（ready、setting、open、close、visible、loadOlder、newConversation、
// deviceRename…）在這裡做完就回；型錄裡由電腦執行的（send、stop、approve…）由伺服器簽信封轉給擁有者電腦，結果另以 commandResult 送回；
// 只在電腦本機的回 desktop_only；其他回 not_available 或 invalid。

// 網頁自己會送的指令：被拒時不另送 toast
var autoCommands = map[string]bool{"ready": true, "visible": true, "open": true, "close": true, "loadOlder": true, "newConversation": true,
	"listFiles": true, "fileSearch": true, "searchConversations": true, "layout": true, "monitor": true, "clientError": true, "draftSnapshot": true,
	"composerDraft": true}

// 只在電腦本機能做的
var desktopOnly = map[string]bool{"codexDoctor": true, "setConversationDefault": true, "cliApplyNow": true, "cliContinue": true, "cliCancelUpdate": true,
	"chooseFolder": true, "attach": true, "addFiles": true, "pasteImage": true, "addPathAttachment": true, "openFolder": true, "openPath": true,
	"revealPath": true, "saveFile": true, "copyMedia": true, "openLink": true, "copyText": true, "popout": true, "newWindow": true,
	"accountOpenFolder": true, "accountResetCredit": true, "autoTitle": true, "setAgent": true, "setOutputStyle": true, "codexControl": true,
	"goalClear": true, "taskDetail": true, "taskStop": true, "backgroundTasks": true, "promptHistory": true, "cancelSteer": true,
	"quotaWaitCancel": true, "rewindPreview": true, "rewind": true, "forkConversation": true, "listExternalConversations": true,
	"importExternalConversation": true, "gitRefresh": true, "launchAction": true, "launchSelect": true, "launchLog": true, "launchRescan": true,
	"programStop": true, "mcpCheck": true, "mcpAction": true, "healthCheck": true, "healthFix": true, "scheduleWatch": true, "scheduleRefresh": true,
	"appUpdateCheck": true, "appUpdateRestartNow": true, "appUpdateForce": true, "appUpdateCancel": true, "appInstallHere": true,
	"speakItem": true, "speakStop": true, "draftSnapshot": true}

func (g *gateway) handleCmd(bc *browserConn, cid string, cmd map[string]any) cmdResult {
	name, _ := cmd["cmd"].(string)
	str := func(k string) string { s, _ := cmd[k].(string); return s }
	if name != "ready" && !bc.inited {
		return cmdResult{Error: "invalid"}
	}
	switch name {
	case "ready":
		bc.mode = "main"
		if str("mode") == "popout" {
			bc.mode = "popout"
		}
		bc.ready, bc.inited = true, true
		bc.open = map[string]bool{}
		bc.day = ""
		bc.send(g.initMsg(bc, bc.mode))
		bc.send(g.controlMsg())
		return cmdResult{Accepted: true}
	case "layout", "clientError": // monitor 由 stats.go 登記（registerBrowserCmd）
		if name == "clientError" {
			logf("網頁錯誤：%v", truncate(str("message"), 500))
		}
		return cmdResult{Accepted: true}
	case "setting":
		return g.setting(bc, str("key"), cmd["value"])
	case "visible":
		bc.visibleList = map[string]bool{}
		ids, _ := cmd["conversationIds"].([]any)
		for i, x := range ids {
			if s, ok := x.(string); ok && syncproto.IsConversationID(s) && i < 100 {
				bc.visibleList[s] = true
			}
		}
		g.clearSeen(bc)
		return cmdResult{Accepted: true}
	case "open":
		return g.openConv(bc, str("conversationId"))
	case "close":
		id := str("conversationId")
		delete(bc.open, id)
		return cmdResult{Accepted: true}
	case "loadOlder":
		return g.loadOlder(bc, str("conversationId"), str("beforeId"))
	case "newConversation", "quickChat":
		return g.newDraft(bc, str("accountId"), cmd["paneId"], str("deviceId"))
	case "deviceRename":
		return g.deviceRename(bc, str("deviceId"), str("name"))
	}
	if f := browserCmds[name]; f != nil {
		return f(g, bc, cid, cmd)
	}
	if _, ok := syncproto.LookupCommand(name); ok && name != "conversationCreate" {
		if cid == "" {
			return cmdResult{Error: "invalid"}
		}
		if id := str("conversationId"); isDraftID(id) {
			return g.draftCommand(bc, cid, name, id, cmd)
		}
		return g.forward(bc, cid, cmd)
	}
	var res cmdResult
	switch {
	case desktopOnly[name] || strings.HasPrefix(name, "sync"):
		res = cmdResult{Error: "desktop_only"}
		if !autoCommands[name] {
			bc.toast("error", "這個動作只能在那台電腦上做")
		}
	case name == "":
		res = cmdResult{Error: "invalid"}
	default:
		res = cmdResult{Error: "not_available"}
		if !autoCommands[name] {
			bc.toast("error", "網頁版還不支援這個動作")
		}
	}
	return res
}

func (g *gateway) setting(bc *browserConn, key string, value any) cmdResult {
	ok := false
	switch key {
	case "theme":
		s, _ := value.(string)
		ok = s == "dark" || s == "light" || s == "system"
	case "fontSize":
		f, isNum := value.(float64)
		ok = isNum && f == float64(int(f)) && f >= 12 && f <= 18
	case "enterToSend", "notifications":
		_, ok = value.(bool)
	}
	if !ok {
		return cmdResult{Error: "invalid"}
	}
	b, _ := json.Marshal(value)
	if err := g.s.st.setPref(key, b); err != nil {
		return cmdResult{Error: "unavailable"}
	}
	g.prefs[key] = b
	g.broadcast(map[string]any{"type": "settings", "settings": g.settingsView()})
	return cmdResult{Accepted: true}
}

func (g *gateway) deviceRename(bc *browserConn, id, name string) cmdResult {
	d := g.devices[id]
	clean := syncproto.CleanLabel(name, syncproto.MaxDeviceNameRunes)
	if d == nil || d.row.RevokedAt != 0 || clean == "" {
		return cmdResult{Error: "invalid"}
	}
	if err := g.s.st.renameDevice(id, clean); err != nil {
		return cmdResult{Error: "unavailable"}
	}
	d.row.Name = clean
	g.markDevices()
	g.markAccounts()
	g.markList()
	return cmdResult{Accepted: true}
}

const pageSize = 80
const maxPageBytes = 1 << 20

// itemsJSON 把資料庫的項目組成陣列（合計超過 1 MB 時從舊的那一端少放，至少一筆）
func itemsJSON(rows []itemRow) ([]json.RawMessage, bool) {
	total := 0
	start := len(rows)
	for start > 0 {
		n := len(rows[start-1].JSON)
		if total+n > maxPageBytes && start < len(rows) {
			break
		}
		total += n
		start--
	}
	out := make([]json.RawMessage, 0, len(rows)-start)
	for _, r := range rows[start:] {
		out = append(out, json.RawMessage(r.JSON))
	}
	return out, start > 0
}

func (g *gateway) conversationSnapshot(c *convState, paneID any) map[string]any {
	rows, more, err := g.s.st.lastItems(c.id, 0, pageSize)
	if err != nil {
		logf("讀對話 %s 的項目失敗：%v", c.id, err)
	}
	items, trimmed := itemsJSON(rows)
	return map[string]any{"type": "conversation", "conversationId": c.id, "paneId": paneID, "header": g.headerView(c), "items": items,
		"hasMore": more || trimmed, "composer": g.composerView(c), "draft": nil}
}

func (g *gateway) openConv(bc *browserConn, id string) cmdResult {
	if isDraftID(id) {
		if d := g.drafts[id]; d != nil && d.session == bc.session {
			bc.open[id] = true
			bc.send(g.draftConversation(d, nil))
			return cmdResult{Accepted: true}
		}
		g.sendDraftClosed(bc, id)
		return cmdResult{Accepted: true}
	}
	if !syncproto.IsConversationID(id) {
		return cmdResult{Accepted: true}
	}
	c := g.convs[id]
	if c == nil {
		bc.send(map[string]any{"type": "conversationClosed", "conversationId": id})
		return cmdResult{Error: "invalid"}
	}
	bc.open[id] = true
	bc.send(g.conversationSnapshot(c, nil))
	return cmdResult{Accepted: true}
}

func (g *gateway) loadOlder(bc *browserConn, id, before string) cmdResult {
	c := g.convs[id]
	if c == nil {
		return cmdResult{Accepted: true}
	}
	seq := g.s.st.itemSeq(id, before)
	if seq == 0 {
		bc.send(map[string]any{"type": "olderItems", "conversationId": id, "beforeId": before, "items": []any{}, "hasMore": false})
		return cmdResult{Accepted: true}
	}
	rows, more, _ := g.s.st.lastItems(id, seq, pageSize)
	items, trimmed := itemsJSON(rows)
	bc.send(map[string]any{"type": "olderItems", "conversationId": id, "beforeId": before, "items": items, "hasMore": more || trimmed})
	return cmdResult{Accepted: true}
}

// ---- 轉給電腦 ----

// pendingCmd 是送出去、還沒有結果的遠端指令
type pendingCmd struct {
	cid        string
	browser    *browserConn
	browserCID string
	name       string
	deviceID   string
	created    time.Time
	finishedAt time.Time
	draftID    string
	text       string
	toasted    bool
	peerDev    string // 發起的是另一台電腦（PeerCmd）時它的 deviceId；結果與輸出以 PeerReply 送回它（browser 為 nil）
}

// cmdOrigin 是指令的發起者：瀏覽器的連線，或另一台電腦（PeerCmd）；cid 是發起者自己的 commandId
type cmdOrigin struct {
	bc      *browserConn
	peerDev string
	cid     string
}

func (g *gateway) forward(bc *browserConn, browserCID string, cmd map[string]any) cmdResult {
	name, _ := cmd["cmd"].(string)
	convID, _ := cmd["conversationId"].(string)
	c := g.convs[convID]
	if c == nil {
		bc.send(map[string]any{"type": "conversationClosed", "conversationId": convID})
		return cmdResult{Error: "invalid"}
	}
	projected, _ := syncproto.Project(cmd)
	if name == "setAccount" {
		logical, _ := projected["accountId"].(string)
		local, acct := g.localAccountOn(logical, c.deviceID)
		if acct == nil {
			g.resultTo(bc, browserCID, "rejected", syncproto.CodeInvalid, "那台電腦沒有這個帳戶", nil)
			return cmdResult{Accepted: true}
		}
		projected["accountId"] = local
	}
	if err := syncproto.CheckShape(projected); err != nil {
		return cmdResult{Error: "invalid"}
	}
	var mode *string
	var h map[string]any
	if json.Unmarshal(c.header, &h) == nil {
		if p, ok := h["permission"].(string); ok {
			mode = &p
		}
	}
	tier := syncproto.EvaluateTier(projected, syncproto.TierFacts{Mode: mode}, true)
	text, _ := projected["text"].(string)
	g.issue(bc, browserCID, c.deviceID, &c.id, projected, tier, "", text)
	return cmdResult{Accepted: true}
}

// issue 簽信封、記下指令、送給電腦（電腦不在線時直接回 offline）
func (g *gateway) issue(bc *browserConn, browserCID, deviceID string, conv *string, cmd map[string]any, tier syncproto.Tier, draftID, text string) {
	g.issueFrom(cmdOrigin{bc: bc, cid: browserCID}, deviceID, conv, cmd, tier, draftID, text)
}

// issueFrom：issue 的通用版，發起者可以是瀏覽器或另一台電腦
func (g *gateway) issueFrom(o cmdOrigin, deviceID string, conv *string, cmd map[string]any, tier syncproto.Tier, draftID, text string) {
	if (cmd["cmd"] == "ivyRead" || cmd["cmd"] == "ivyAction") && (o.bc == nil || o.peerDev != "") {
		g.resultToOrigin(o, "rejected", syncproto.CodePolicy, "Ivy 只接受 Hub 擁有者的管理頁操作", nil)
		return
	}
	d := g.devices[deviceID]
	if d == nil || d.row.RevokedAt != 0 || d.conn == nil {
		g.resultToOrigin(o, "rejected", syncproto.CodeOffline, "那台電腦目前沒有連線", nil)
		g.draftRejected(draftID, text)
		return
	}
	// 所有發起者都必須在簽發前驗證上傳，PeerCmd 不能略過瀏覽器的檢查。
	if raw, ok := cmd["uploads"]; ok && raw != nil {
		claims, err := syncproto.ParseUploadClaims(raw)
		name, _ := cmd["cmd"].(string)
		if err != nil || name == "voiceMessage" && len(claims) != 1 || !mediaOf(g.s).uploads.tryVerify(claims) {
			g.resultToOrigin(o, "rejected", syncproto.CodeInvalid, uploadsMissingText, nil)
			g.draftRejected(draftID, text)
			return
		}
	}
	// 共享帳戶可能連到多台；簽發前依目標電腦轉成本機 id（瀏覽器已轉過的保留）。
	if logical, _ := cmd["accountId"].(string); strings.HasPrefix(logical, "la_") {
		local, account := g.localAccountOn(logical, deviceID)
		if local == "" || account == nil {
			g.resultToOrigin(o, "rejected", syncproto.CodeInvalid, "那台電腦沒有這個帳戶", nil)
			return
		}
		mapped := make(map[string]any, len(cmd))
		for key, value := range cmd {
			mapped[key] = value
		}
		mapped["accountId"] = local
		cmd = mapped
	}
	if name, _ := cmd["cmd"].(string); requiredDeviceFeature(name) != "" && !connAllows(d.conn, requiredDeviceFeature(name)) {
		g.resultToOrigin(o, "rejected", syncproto.CodeUnsupported, "那台電腦的版本太舊，還不支援這個動作", nil)
		return
	}
	issuer := syncproto.Issuer{Kind: syncproto.IssuerBrowser}
	if o.bc != nil {
		issuer.Label = o.bc.label
	}
	if o.peerDev != "" {
		// 另一台電腦發起：目標那條連線要協商出 peer1（舊版桌面不認得 issuer.kind = device）
		if !connAllows(d.conn, syncproto.FeaturePeer) {
			g.resultToOrigin(o, "rejected", syncproto.CodeUnsupported, peerTargetTooOld(d.row.Name), nil)
			return
		}
		issuer = syncproto.Issuer{Kind: syncproto.IssuerDevice, Label: syncproto.DeviceLabel(g.deviceNameStr(o.peerDev))}
	}
	conn := d.conn
	now := time.Now()
	cid := syncproto.NewULID(now)
	raw, _ := json.Marshal(cmd)
	body := syncproto.EnvelopeBody{Aud: g.s.cfg.PublicOrigin, CID: cid, Dev: deviceID, Conn: conn.nonceS, Cmd: raw, Tier: tier.Level,
		FullAccess: tier.FullAccess, Created: now.UnixMilli(), Iat: now.UnixMilli(), Exp: now.UnixMilli() + syncproto.MaxLifetimeMs,
		Issuer: issuer, Auth: syncproto.EnvelopeAuth{DefaultPassword: g.s.defaultPassword()}}
	if o.bc != nil && o.bc.uvAt > 0 {
		uv := o.bc.uvAt
		body.Auth.UvAt = &uv
	}
	if conv != nil {
		epoch := int64(1)
		body.Conv, body.Epoch = conv, &epoch
	}
	env, err := syncproto.SignEnvelope(g.s.id.Key(), body)
	if err == nil {
		// 自驗：以自己的公鑰照電腦的規則驗一次，驗不過不送
		if v := syncproto.VerifyEnvelope(&env, cid, &g.s.id.Key().PublicKey, syncproto.EnvelopeTarget{Aud: body.Aud, Dev: deviceID, Conn: conn.nonceS, AcceptsDeviceKind: issuer.Kind == syncproto.IssuerDevice},
			now.UnixMilli(), now.UnixMilli(), true); !v.OK() {
			logf("信封自驗失敗（%s）：%s", v.Step, v.Detail)
			err = errTooLarge
		}
	}
	if err != nil {
		g.resultToOrigin(o, "rejected", syncproto.CodeInvalid, "", nil)
		g.draftRejected(draftID, text)
		return
	}
	g.pending[cid] = &pendingCmd{cid: cid, browser: o.bc, browserCID: o.cid, name: cmd["cmd"].(string), deviceID: deviceID, created: now,
		draftID: draftID, text: text, peerDev: o.peerDev}
	conn.enqueue(syncproto.MCommand, syncproto.CommandDelivery{CommandID: cid, Envelope: env})
	actor, detail := "owner", map[string]any{"cid": cid, "cmd": cmd["cmd"], "tier": tier.Level}
	if o.peerDev != "" {
		actor, detail["from"] = "device", o.peerDev
	}
	g.s.st.audit(actor, "", "command.issued", deviceID, "ok", detail)
}

type constError string

func (e constError) Error() string { return string(e) }

const errTooLarge = constError("信封太大")

// resultTo 給發起的連線一則 commandResult；被拒時照條件另送 toast
func (g *gateway) resultTo(bc *browserConn, browserCID, state, code, message string, tier *int) {
	g.resultToOrigin(cmdOrigin{bc: bc, cid: browserCID}, state, code, message, tier)
}

// originSend 把一則網頁訊息送給發起者（瀏覽器直接送；另一台電腦以 PeerReply 送給它最新的連線）
func (g *gateway) originSend(bc *browserConn, peerDev, cid string, msg map[string]any) {
	if bc != nil {
		bc.send(msg)
	} else if peerDev != "" {
		g.peerReply(peerDev, cid, msg)
	}
}

func (g *gateway) originToast(o cmdOrigin, level, text string) {
	if o.bc != nil {
		o.bc.toast(level, text)
	} else if o.peerDev != "" {
		g.peerReply(o.peerDev, o.cid, map[string]any{"type": "toast", "level": level, "text": text})
	}
}

// resultToOrigin：resultTo 的通用版
func (g *gateway) resultToOrigin(o cmdOrigin, state, code, message string, tier *int) {
	if (o.bc == nil && o.peerDev == "") || o.cid == "" {
		return
	}
	var c, m any
	if code != "" {
		c = code
	}
	if message != "" {
		m = message
	}
	g.originSend(o.bc, o.peerDev, o.cid, map[string]any{"type": "commandResult", "commandId": o.cid, "state": state, "code": c, "message": m, "tier": tier})
	if state != "done" {
		text := message
		if text == "" {
			text = resultText(state, code)
		}
		g.originToast(o, "error", text)
	}
}

func resultText(state, code string) string {
	if state == "unknown" {
		return "那台電腦沒有回報結果，請看對話內容確認有沒有執行"
	}
	switch code {
	case syncproto.CodeOffline:
		return "那台電腦目前沒有連線"
	case syncproto.CodePolicy:
		return "那台電腦的設定不允許遠端操作（在那台電腦的設定中允許）"
	case syncproto.CodeStale:
		return "這張卡片已在其他地方處理或內容變了"
	case syncproto.CodeNotOwner:
		return "那台電腦已不是這個對話的擁有者"
	case syncproto.CodeBusy:
		return "那台電腦正忙，請稍後再試"
	case syncproto.CodeExpired:
		return "指令在途中過期，沒有執行"
	case syncproto.CodeConflict:
		return "那台電腦目前的狀態不允許這個操作"
	case syncproto.CodeUnsupported:
		return "那台電腦的程式不支援這個遠端操作，或沒有連線"
	}
	return "那台電腦拒絕了這個操作"
}

// commandResult：電腦回報結果（只收目標電腦送來的）
func (g *gateway) commandResult(deviceID string, r syncproto.CommandResult) {
	p := g.pending[r.CommandID]
	if p == nil || p.deviceID != deviceID || !p.finishedAt.IsZero() {
		return
	}
	switch r.State {
	case "done", "rejected", "unknown":
	default:
		return
	}
	if r.State == "rejected" && r.Code == "" {
		r.Code = syncproto.CodeInvalid
	}
	if r.State != "rejected" {
		r.Code = ""
	}
	p.finishedAt = time.Now()
	if !p.toasted {
		g.resultToOrigin(cmdOrigin{bc: p.browser, peerDev: p.peerDev, cid: p.browserCID}, r.State, r.Code, truncate(r.Message, 1000), r.Tier)
	} else {
		g.originSend(p.browser, p.peerDev, p.browserCID, map[string]any{"type": "commandResult", "commandId": p.browserCID, "state": r.State, "code": nilIfBlank(r.Code), "message": nilIfBlank(r.Message), "tier": r.Tier})
	}
	if r.State != "done" {
		g.draftRejected(p.draftID, p.text)
	}
	g.s.st.audit("device", "", "command.result", deviceID, r.State, map[string]any{"cid": r.CommandID, "code": r.Code})
}

// commandOutput：指令執行後中樞回給「這個檢視」的網頁訊息，照白名單轉給發起的連線（指令結束後 30 秒內）
func (g *gateway) commandOutput(deviceID string, o syncproto.CommandOutput) {
	p := g.pending[o.CommandID]
	if p == nil || p.deviceID != deviceID || (p.browser == nil && p.peerDev == "") {
		return
	}
	if !p.finishedAt.IsZero() && time.Since(p.finishedAt) > 30*time.Second {
		return
	}
	var msg map[string]any
	if json.Unmarshal(o.Message, &msg) != nil || msg == nil {
		return
	}
	typ, _ := msg["type"].(string)
	if !syncproto.OutputAllowed(p.name, typ) {
		return
	}
	if rw := outputRewriters[p.name]; rw != nil {
		var keep bool
		if msg, keep = rw(g, deviceID, msg); !keep {
			return
		}
		typ, _ = msg["type"].(string)
	}
	if p.name == "ivyRead" || p.name == "ivyAction" {
		msg["commandId"] = p.browserCID
		msg["deviceId"] = p.deviceID
	}
	if local, ok := msg["conversationId"].(string); ok {
		if p.draftID != "" {
			msg["conversationId"] = p.draftID
		} else {
			msg["conversationId"] = syncproto.ServerConversationID(deviceID, local)
		}
	}
	if typ == "toast" {
		p.toasted = true
	}
	g.originSend(p.browser, p.peerDev, p.browserCID, msg)
}

// expireCommands：電腦 100 秒內沒回結果就當成 unknown；結束 30 秒後忘掉
func (g *gateway) expireCommands(now time.Time) {
	for cid, p := range g.pending {
		if p.finishedAt.IsZero() && now.Sub(p.created) > 100*time.Second {
			p.finishedAt = now
			g.resultToOrigin(cmdOrigin{bc: p.browser, peerDev: p.peerDev, cid: p.browserCID}, "unknown", "", "", nil)
		}
		if !p.finishedAt.IsZero() && now.Sub(p.finishedAt) > 30*time.Second {
			delete(g.pending, cid)
		}
	}
	g.pruneDrafts(now)
}

// deviceDisconnected：連線斷了，還在等結果的指令維持到逾時（電腦重連後會補送結果）
func (g *gateway) forgetBrowser(bc *browserConn) {
	for _, p := range g.pending {
		if p.browser == bc {
			p.browser = nil
		}
	}
}
