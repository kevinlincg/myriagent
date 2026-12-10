package hubserver

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 伺服器草稿（web-protocol 第六節第 9 點）：瀏覽器的 newConversation 開一份只存在伺服器記憶體的草稿（id 是 d＋ULID），
// 第一次 send 時伺服器組成 conversationCreate 轉給那個帳戶所在的電腦；新對話出現在清單時，草稿換成它（conversationClosed 帶 replacedBy）。

const (
	maxDraftsPerSession = 8
	draftGrace          = 2 * time.Minute
	tombstoneTTL        = 10 * time.Minute
)

type draft struct {
	id, session                       string
	accountID, deviceID, provider     string
	model, effort, permission, folder string
	title                             string
	used                              time.Time
	pendingCID                        string // 已送出的 conversationCreate（伺服器的 cid）
	expect                            string // 新對話在伺服器上的 id
	orphanAt                          time.Time
}

type tombstone struct {
	session, replacedBy string
	at                  time.Time
}

// draftCreateHooks：草稿第一次送出、組好 conversationCreate 之後（形狀檢查之前）依序呼叫，可以補欄位；回 code＝拒絕這次送出（持有 g.mu）
var draftCreateHooks []func(g *gateway, d *draft, cmd map[string]any) (code, msg string)

func isDraftID(id string) bool { return len(id) == 27 && id[0] == 'd' && syncproto.IsULID(id[1:]) }

func (g *gateway) newDraft(bc *browserConn, accountID string, paneID any, deviceID string) cmdResult {
	dev, _, acct := g.localAccount(accountID)
	if acct == nil {
		// 沒指定或找不到：用第一個（優先選在線的電腦）
		for _, a := range g.accountViews() {
			id, _ := a["id"].(string)
			d, _, x := g.localAccount(id)
			if x != nil && (acct == nil || g.deviceOnline(d)) {
				accountID, dev, acct = id, d, x
				if g.deviceOnline(d) {
					break
				}
			}
		}
	}
	if acct == nil {
		return cmdResult{Error: "not_available"}
	}
	if syncproto.IsDeviceID(deviceID) && g.devices[deviceID] != nil && deviceID != dev {
		// 選了別台電腦：同一個邏輯帳戶在那台有連結就用它，否則改用那台的第一個同種帳戶（沒有就照帳戶的電腦）
		provider, _ := acct["provider"].(string)
		if _, a := g.localAccountOn(accountID, deviceID); a != nil {
			dev, acct = deviceID, a
		} else {
			for _, a := range g.devices[deviceID].accounts {
				if p, _ := a["provider"].(string); p == provider {
					l, _ := a["id"].(string)
					accountID, dev, acct = g.logicalOf(deviceID, l), deviceID, a
					break
				}
			}
		}
	}
	provider, _ := acct["provider"].(string)
	d := &draft{id: "d" + syncproto.NewULID(time.Now()), session: bc.session, accountID: accountID, deviceID: dev, provider: provider,
		model: "default", effort: "default", permission: "Ask", used: time.Now()}
	// 每個工作階段最多 8 份：超過丟最久沒用的
	var mine []*draft
	for _, x := range g.drafts {
		if x.session == bc.session {
			mine = append(mine, x)
		}
	}
	if len(mine) >= maxDraftsPerSession {
		oldest := mine[0]
		for _, x := range mine {
			if x.used.Before(oldest.used) {
				oldest = x
			}
		}
		g.dropDraft(oldest, "")
	}
	g.drafts[d.id] = d
	bc.open[d.id] = true
	bc.send(g.draftConversation(d, paneID))
	return cmdResult{Accepted: true}
}

func (g *gateway) draftHeader(d *draft) map[string]any {
	return map[string]any{"id": d.id, "accountId": d.accountID, "provider": d.provider, "title": orDefault(d.title, "新對話"),
		"model": d.model, "effort": d.effort, "defaultEffort": nil, "permission": d.permission, "permissionModes": permissionModes(d.provider),
		"models": []map[string]any{{"value": "default", "label": "預設"}}, "commands": []any{}, "workingDirectory": d.folder,
		"customFolder": d.folder != "", "recentFolders": []string{}, "isDraft": true, "running": false, "steer": true, "status": nil,
		"titling": false, "startedAt": nil, "background": nil, "programs": nil, "lastTurn": nil, "turnLive": false, "context": nil,
		"accountMissing": false, "accountDelegation": false, "pendingAccount": nil, "restart": nil, "lastPrompt": nil,
		"deviceId": d.deviceID, "deviceName": nil, "deviceOnline": false}
}

func (g *gateway) draftConversation(d *draft, paneID any) map[string]any {
	return map[string]any{"type": "conversation", "conversationId": d.id, "paneId": paneID, "header": g.draftHeader(d), "items": []any{},
		"hasMore": false, "composer": map[string]any{"attachments": []any{}, "busy": false, "busyText": nil, "queue": []any{}, "steering": nil}, "draft": nil}
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func (g *gateway) sessionConns(session string) []*browserConn {
	var out []*browserConn
	for bc := range g.browsers {
		if bc.session == session && bc.inited {
			out = append(out, bc)
		}
	}
	return out
}

func (g *gateway) sendDraftClosed(bc *browserConn, id string) {
	msg := map[string]any{"type": "conversationClosed", "conversationId": id}
	if t, ok := g.tombstones[id]; ok && t.session == bc.session {
		if g.convs[t.replacedBy] != nil {
			msg["replacedBy"] = t.replacedBy
		}
	}
	bc.send(msg)
}

func (g *gateway) dropDraft(d *draft, replacedBy string) {
	delete(g.drafts, d.id)
	msg := map[string]any{"type": "conversationClosed", "conversationId": d.id}
	if replacedBy != "" {
		msg["replacedBy"] = replacedBy
		g.tombstones[d.id] = tombstone{session: d.session, replacedBy: replacedBy, at: time.Now()}
	}
	for _, bc := range g.sessionConns(d.session) {
		delete(bc.open, d.id)
		bc.send(msg)
	}
}

// draftCommand：草稿上的指令只改伺服器記憶體裡的草稿；第一次 send 才轉給電腦
func (g *gateway) draftCommand(bc *browserConn, browserCID, name, id string, cmd map[string]any) cmdResult {
	d := g.drafts[id]
	if d == nil || d.session != bc.session {
		g.sendDraftClosed(bc, id)
		return cmdResult{Error: "invalid"}
	}
	d.used = time.Now()
	str := func(k string) string { s, _ := cmd[k].(string); return s }
	switch name {
	case "setOption":
		v := str("value")
		if v == "" {
			v = "default"
		}
		switch str("key") {
		case "model":
			d.model = v
		case "effort":
			d.effort = v
		case "permission":
			if v == "default" {
				v = "Ask"
			}
			ok := false
			for _, m := range permissionModes(d.provider) {
				if m["value"] == v {
					ok = true
				}
			}
			if !ok {
				return cmdResult{Error: "invalid"}
			}
			d.permission = v
		default:
			return cmdResult{Error: "invalid"}
		}
	case "setAccount":
		dev, _, acct := g.localAccount(str("accountId"))
		if _, a := g.localAccountOn(str("accountId"), d.deviceID); a != nil {
			dev, acct = d.deviceID, a // 目前這台也有這個帳戶：留在這台
		}
		if acct == nil {
			return cmdResult{Error: "invalid"}
		}
		provider, _ := acct["provider"].(string)
		if provider != d.provider {
			d.model, d.effort, d.permission = "default", "default", "Ask"
		}
		d.accountID, d.deviceID, d.provider = str("accountId"), dev, provider
	case "setFolder":
		p := str("path")
		if !strings.HasPrefix(p, "/") && !(len(p) > 2 && p[1] == ':') {
			return cmdResult{Error: "invalid"}
		}
		d.folder = p
	case "resetFolder":
		d.folder = ""
	case "rename":
		t := strings.TrimSpace(str("title"))
		if t != "" {
			if utf8.RuneCountInString(t) > 80 {
				t = string([]rune(t)[:80])
			}
			d.title = t
		}
	case "send":
		return g.draftSend(bc, browserCID, d, str("text"))
	default:
		return cmdResult{Error: "invalid"}
	}
	hdr := map[string]any{"type": "header", "conversationId": d.id, "header": g.draftHeader(d)}
	for _, x := range g.sessionConns(d.session) {
		x.send(hdr)
	}
	g.resultTo(bc, browserCID, "done", "", "", nil)
	return cmdResult{Accepted: true}
}

func (g *gateway) draftSend(bc *browserConn, browserCID string, d *draft, text string) cmdResult {
	if d.pendingCID != "" {
		g.resultTo(bc, browserCID, "rejected", syncproto.CodeBusy, "新對話還在建立中，請稍候再送", nil)
		bc.send(map[string]any{"type": "sendRejected", "conversationId": d.id, "text": text})
		return cmdResult{Accepted: true}
	}
	local, acct := g.localAccountOn(d.accountID, d.deviceID)
	if acct == nil {
		return cmdResult{Error: "invalid"}
	}
	cmd := map[string]any{"cmd": "conversationCreate", "accountId": local, "permissionMode": d.permission}
	if d.model != "default" {
		cmd["model"] = d.model
	}
	if d.effort != "default" {
		cmd["effort"] = d.effort
	}
	if d.folder != "" {
		cmd["folder"] = d.folder
	}
	if d.title != "" {
		cmd["title"] = d.title
	}
	if text != "" {
		cmd["text"] = text
	}
	for _, f := range draftCreateHooks {
		if code, msg := f(g, d, cmd); code != "" {
			g.resultTo(bc, browserCID, "rejected", code, msg, nil)
			bc.send(map[string]any{"type": "sendRejected", "conversationId": d.id, "text": text})
			return cmdResult{Accepted: true}
		}
	}
	if err := syncproto.CheckShape(cmd); err != nil {
		return cmdResult{Error: "invalid"}
	}
	tier := syncproto.EvaluateTier(cmd, syncproto.TierFacts{}, true)
	before := len(g.pending)
	g.issue(bc, browserCID, d.deviceID, nil, cmd, tier, d.id, text)
	if len(g.pending) > before {
		for cid, p := range g.pending {
			if p.draftID == d.id && p.finishedAt.IsZero() {
				d.pendingCID = cid
				if lid, ok := syncproto.LocalIDForCreated(cid); ok {
					d.expect = syncproto.ServerConversationID(d.deviceID, lid)
				}
			}
		}
	}
	return cmdResult{Accepted: true}
}

// draftRejected：新對話沒建起來，把文字還給草稿的輸入框，之後可以再送
func (g *gateway) draftRejected(draftID, text string) {
	if draftID == "" {
		return
	}
	d := g.drafts[draftID]
	if d == nil {
		return
	}
	d.pendingCID, d.expect = "", ""
	for _, bc := range g.sessionConns(d.session) {
		bc.send(map[string]any{"type": "sendRejected", "conversationId": d.id, "text": text})
	}
}

// convAppeared：新對話出現在清單時，等它的草稿換成它
func (g *gateway) convAppeared(id string) {
	for _, d := range g.drafts {
		if d.expect == id {
			g.dropDraft(d, id)
		}
	}
}

// dropSessionDraftsLater：工作階段的最後一條連線斷了，2 分鐘內沒重連就丟掉草稿
func (g *gateway) dropSessionDraftsLater(session string) {
	if len(g.sessionConns(session)) > 0 {
		return
	}
	for bc := range g.browsers {
		if bc.session == session {
			return
		}
	}
	now := time.Now()
	for _, d := range g.drafts {
		if d.session == session && d.orphanAt.IsZero() {
			d.orphanAt = now
		}
	}
}

func (g *gateway) pruneDrafts(now time.Time) {
	for _, d := range g.drafts {
		if d.orphanAt.IsZero() {
			continue
		}
		alive := false
		for bc := range g.browsers {
			if bc.session == d.session {
				alive = true
			}
		}
		if alive {
			d.orphanAt = time.Time{}
		} else if now.Sub(d.orphanAt) > draftGrace {
			delete(g.drafts, d.id)
		}
	}
	for id, t := range g.tombstones {
		if now.Sub(t.at) > tombstoneTTL {
			delete(g.tombstones, id)
		}
	}
}
