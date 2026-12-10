package hubserver

import (
	"fmt"
	"net/http"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 瀏覽器版的帳戶（C# 的 AccountViewRules、AccountViewBuilder、AccountOrderRules）：目錄裡每個邏輯帳戶一筆，devices 是「邏輯帳戶 × 電腦」矩陣的一列
// （每台未撤銷的電腦一格，沒連結的是「尚未加入」）。還沒進目錄的本機帳戶（電腦送了 State、沒有連結，例如沒登入、身分未知）由 gateway.accountViews
// 照舊以推得的 id 列出。另有瀏覽器的 accountReorder、accountUpdate（名稱、顏色）與擁有者的「從目錄刪除」。

func init() {
	registerBrowserCmd("accountReorder", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		ids, _ := cmd["ids"].([]any)
		var list []string
		for i, x := range ids {
			if s, ok := x.(string); ok && i < 1000 {
				list = append(list, s)
			}
		}
		if err := g.reorderCatalog(list); err != nil {
			bc.toast("error", "無法儲存帳戶順序，請稍後再試")
			return cmdResult{Error: "unavailable"}
		}
		return cmdResult{Accepted: true}
	})
	registerBrowserCmd("accountUpdate", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		id, _ := cmd["accountId"].(string)
		label, _ := cmd["label"].(string)
		color, _ := cmd["color"].(string)
		cs := g.cat()
		a := cs.live(id)
		if a == nil {
			bc.toast("error", "這個帳戶還沒進帳戶目錄，只能在那台電腦上改")
			return cmdResult{Error: "not_available"}
		}
		changed := false
		if l := syncproto.CleanLabel(label, syncproto.MaxCatalogLabel); l != "" && l != a.label {
			a.label, changed = l, true
		}
		if color != "" && syncproto.IsCatalogColor(color) && color != a.color {
			a.color, changed = color, true
		}
		if !changed {
			return cmdResult{Accepted: true}
		}
		a.version++
		if err := g.saveAccount(a); err != nil {
			return cmdResult{Error: "unavailable"}
		}
		g.catalogChanged()
		return cmdResult{Accepted: true}
	})
	registerRoute("POST /api/v1/accounts/{id}/delete", func(s *Server) http.HandlerFunc {
		return s.ownerAPI(true, true, func(w http.ResponseWriter, r *http.Request, _ *session) {
			id := r.PathValue("id")
			g := s.gw
			g.mu.Lock()
			defer g.mu.Unlock()
			cs := g.cat()
			if !syncproto.IsLogicalAccountID(id) || cs.live(id) == nil {
				apiError(w, http.StatusNotFound, "not_found")
				return
			}
			if err := g.deleteLogicalAccount(cs, id, time.Now().UnixMilli()); err != nil {
				apiError(w, http.StatusServiceUnavailable, "unavailable")
				return
			}
			s.st.audit("owner", clientIP(r), "account.deleted", id, "ok", nil)
			g.reassessUsage(time.Now().UnixMilli())
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		})
	})
}

// reorderCatalog：瀏覽器拖曳排序（C# 的 AccountOrderRules.Plan）：列到的依序排前面、沒列到的照原順序接在後面，未知 id 略過；
// sort_order 重新編成 0,1,2…，有變的才寫
func (g *gateway) reorderCatalog(ids []string) error {
	cs := g.cat()
	cur := cs.orderedAccounts()
	seen := map[string]bool{}
	var order []*laAccount
	for _, id := range ids {
		if a := cs.live(id); a != nil && !seen[id] && syncproto.IsCatalogProvider(a.provider) {
			seen[id] = true
			order = append(order, a)
		}
	}
	for _, a := range cur {
		if !seen[a.id] {
			order = append(order, a)
		}
	}
	changed := false
	for i, a := range order {
		if a.sortOrder == i {
			continue
		}
		old := a.sortOrder
		a.sortOrder = i
		a.version++
		if err := g.saveAccount(a); err != nil {
			a.sortOrder = old
			a.version--
			return err
		}
		changed = true
	}
	if changed {
		g.catalogChanged()
	}
	return nil
}

// logicalOf：(電腦, 本機帳戶) 在瀏覽器上的帳戶 id：有連結取它的邏輯帳戶，沒有取推得的 id
func (g *gateway) logicalOf(deviceID, local string) string {
	if local == "" {
		return syncproto.LogicalAccountID(deviceID, local)
	}
	if l := g.cat().linkOf(deviceID, local); l != nil && g.cat().live(l.logical) != nil {
		return l.logical
	}
	return syncproto.LogicalAccountID(deviceID, local)
}

// localAccountOn：邏輯帳戶在某台電腦上的本機帳戶（連結優先；沒有連結的以推得的 id 比對）
func (g *gateway) localAccountOn(logical, deviceID string) (local string, acct map[string]any) {
	d := g.devices[deviceID]
	if d == nil || d.row.RevokedAt != 0 {
		return "", nil
	}
	find := func(id string) map[string]any {
		for _, a := range d.accounts {
			if l, _ := a["id"].(string); l == id {
				return a
			}
		}
		return nil
	}
	if cs := g.cat(); cs.live(logical) != nil {
		if l := cs.links[logical][deviceID]; l != nil {
			return l.local, find(l.local)
		}
		return "", nil
	}
	for _, a := range d.accounts {
		l, _ := a["id"].(string)
		if l != "" && syncproto.LogicalAccountID(deviceID, l) == logical && g.cat().linkOf(deviceID, l) == nil {
			return l, a
		}
	}
	return "", nil
}

// catalogLocal：目錄帳戶 → 最適合開新對話的那台（連結正常、身分相符、在線優先，再來在線，再來任何一台）
func (g *gateway) catalogLocal(logical string) (deviceID, local string, acct map[string]any, ok bool) {
	cs := g.cat()
	if cs.live(logical) == nil {
		return "", "", nil, false
	}
	best, rank := (*laLink)(nil), -1
	for _, l := range g.activeLinks(logical) {
		r := 0
		if d := g.devices[l.device]; d != nil && d.online() {
			r = 1
			if l.status == syncproto.LinkStatusReady && l.identityOK {
				r = 2
			}
		}
		if r > rank {
			best, rank = l, r
		}
	}
	if best == nil {
		return "", "", nil, true
	}
	local, acct = g.localAccountOn(logical, best.device)
	return best.device, local, acct, true
}

var zeroSessions = map[string]any{"open": 0, "running": 0, "waiting": 0, "background": 0, "programs": 0, "subagents": 0}

// aggregateStatus：一個邏輯帳戶各台連結合起來的狀態（C# 的 AccountViewRules.Status）
func aggregateStatus(links []*laLink, online func(string) bool) (string, string) {
	if len(links) == 0 {
		return "notLoggedIn", "沒有電腦使用這個帳戶"
	}
	ready, readyOnline := 0, 0
	has := map[string]bool{}
	for _, l := range links {
		switch {
		case l.status == syncproto.LinkStatusReady && l.identityOK:
			ready++
			if online(l.device) {
				readyOnline++
			}
		case l.status == syncproto.LinkStatusReady:
			has["error"] = true // 登入的帳號不是這個帳戶
		default:
			has[l.status] = true
		}
	}
	if ready > 0 {
		return "ready", fmt.Sprintf("%d 台已登入（%d 台在線）", ready, readyOnline)
	}
	for _, s := range []string{"checking", "error", "apiKey", "notLoggedIn", "notInstalled"} {
		if has[s] {
			return s, statusTextOf(s)
		}
	}
	return "notLoggedIn", statusTextOf("notLoggedIn")
}

func statusTextOf(s string) string {
	switch s {
	case "checking":
		return "檢查中"
	case "error":
		return "有電腦登入的帳號不是這個帳戶，或狀態檢查失敗"
	case "apiKey":
		return "以 API 金鑰使用"
	case "notInstalled":
		return "沒有安裝 CLI"
	}
	return "沒有電腦登入這個帳戶"
}

func usageSeverity(percent float64, locked bool) string {
	switch {
	case locked || percent >= 95:
		return "max"
	case percent >= 80:
		return "high"
	case percent >= 50:
		return "warn"
	}
	return "ok"
}

// sharedUsageView：共享用量 → AccountView.usage（時間窗鍵還原、加上嚴重度與 7 天走勢）
func (g *gateway) sharedUsageView(id string, u *syncproto.CatalogUsage, now int64) map[string]any {
	if u == nil {
		return nil
	}
	keys := make([]string, len(u.Usage.Windows))
	for i, w := range u.Usage.Windows {
		keys[i] = w.Key
	}
	dec := syncproto.UsageKeyDecodeAll(keys)
	wins := []map[string]any{}
	for i, w := range u.Usage.Windows {
		hist := downsampleUsage(g.cat().points[id][w.Key], now)
		wins = append(wins, map[string]any{"key": dec[i], "label": w.Label, "percent": w.Percent, "resetsAt": w.ResetsAt,
			"severity": usageSeverity(w.Percent, w.Locked), "history": hist})
	}
	return map[string]any{"fetchedAt": u.Usage.FetchedAt, "stale": u.Usage.Stale, "source": u.Usage.Source, "error": u.Usage.Error,
		"windows": wins, "credits": u.Usage.Credits, "note": u.Usage.Note, "resetCredits": u.Usage.ResetCredits,
		"resetCreditExpiresAt": u.Usage.ResetCreditExpiresAt}
}

// catalogAccountViews：目錄裡的邏輯帳戶（依目錄順序）
func (g *gateway) catalogAccountViews() []map[string]any {
	cs := g.cat()
	now := time.Now().UnixMilli()
	online := func(dev string) bool { d := g.devices[dev]; return d != nil && d.online() }
	devs := g.activeDevices()
	out := []map[string]any{}
	for _, a := range cs.orderedAccounts() {
		links := g.activeLinks(a.id)
		byDev := map[string]*laLink{}
		for _, l := range links {
			byDev[l.device] = l
		}
		poller := ""
		if p := cs.pollers[a.id]; p != nil {
			poller = p.device
		}
		status, text := aggregateStatus(links, online)
		var email, plan any = a.expectedEmail, a.planHint
		busy := false
		sess := map[string]int{"open": 0, "running": 0, "waiting": 0, "background": 0, "programs": 0, "subagents": 0}
		var loginExp any
		for _, l := range links {
			busy = busy || l.loginBusy
			if email == (*string)(nil) && l.identityOK && l.email != nil {
				email = l.email
			}
			if plan == (*string)(nil) && l.identityOK && l.plan != nil {
				plan = l.plan
			}
			if a.provider == "Claude" && l.identityOK && l.status == syncproto.LinkStatusReady && l.loginExp != nil && loginExp == nil {
				loginExp = *l.loginExp
			}
			if online(l.device) && l.sessions != nil {
				s := l.sessions
				sess["open"] += s.Open
				sess["running"] += s.Running
				sess["waiting"] += s.Waiting
				sess["background"] += s.Background
				if s.Programs != nil {
					sess["programs"] += *s.Programs
				}
				if s.Subagents != nil {
					sess["subagents"] += *s.Subagents
				}
			}
		}
		cells := []map[string]any{}
		for _, d := range devs {
			l := byDev[d.row.ID]
			if l == nil {
				cells = append(cells, map[string]any{"deviceId": d.row.ID, "deviceName": d.row.Name, "self": false, "status": "absent",
					"statusText": "尚未加入", "email": nil, "plan": nil, "accessExpiresAt": nil, "loginExpiresAt": nil, "identityOk": true,
					"usagePoller": false, "online": d.online(), "checkedAt": nil})
				continue
			}
			st := ""
			if l.statusText != nil {
				st = *l.statusText
			}
			if !l.identityOK {
				st = "身分不符：這台登入的不是這個帳戶"
			}
			cells = append(cells, map[string]any{"deviceId": l.device, "deviceName": d.row.Name, "self": false, "status": l.status,
				"statusText": st, "email": l.email, "plan": l.plan, "accessExpiresAt": l.accessExp, "loginExpiresAt": l.loginExp,
				"identityOk": l.identityOK, "usagePoller": l.device == poller, "online": d.online(), "checkedAt": l.checkedAt})
		}
		v := map[string]any{"id": a.id, "logicalId": a.id, "provider": a.provider, "label": a.label, "color": a.color,
			"isSystemDefault": false, "existingFolder": false, "configDirectory": nil, "email": email, "plan": plan, "status": status,
			"statusText": text, "safeMode": false, "shareCustomizations": false, "resetCreditBusy": false, "loginBusy": busy,
			"deviceCodeLogin": false, "loginExpiresAt": loginExp, "usage": g.sharedUsageView(a.id, cs.usage[a.id], now), "sessions": sess,
			"remoteOnly": false, "devices": cells, "otherSessions": nil}
		out = append(out, v)
	}
	return out
}

// legacyHidden：電腦送的本機帳戶要不要從「還沒進目錄」的清單略過：已有連結的（由目錄那筆代表）與電腦端的 remoteOnly（目錄帳戶在那台的投影）
func (g *gateway) legacyHidden(deviceID string, a map[string]any) bool {
	if ro, _ := a["remoteOnly"].(bool); ro {
		return true
	}
	local, _ := a["id"].(string)
	l := g.cat().linkOf(deviceID, local)
	return l != nil && g.cat().live(l.logical) != nil
}

// legacyAccountView：還沒進目錄的舊裝置資料也只傳 AccountView 的公開欄位。
// 用量與對話數同樣逐層投影，避免舊的 State 裡多出憑證欄位時跟著送到瀏覽器。
func legacyAccountView(a map[string]any) map[string]any {
	v := catalogPick(a, "id", "provider", "label", "color", "email", "plan", "status", "statusText", "shareCustomizations", "resetCreditBusy", "loginBusy", "deviceCodeLogin", "loginExpiresAt")
	if u, ok := a["usage"].(map[string]any); ok {
		usage := catalogPick(u, "fetchedAt", "stale", "source", "error", "credits", "note", "resetCredits", "resetCreditExpiresAt")
		wins := []map[string]any{}
		if ws, ok := u["windows"].([]any); ok {
			for _, w := range ws {
				if m, ok := w.(map[string]any); ok {
					wins = append(wins, catalogPick(m, "key", "label", "percent", "resetsAt", "severity", "history"))
				}
			}
		}
		usage["windows"] = wins
		v["usage"] = usage
	} else {
		v["usage"] = nil
	}
	if s, ok := a["sessions"].(map[string]any); ok {
		v["sessions"] = catalogPick(s, "open", "running", "waiting", "background", "programs", "subagents")
	} else {
		v["sessions"] = zeroSessions
	}
	return v
}

func catalogPick(m map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}
