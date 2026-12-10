package hubserver

import (
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 帳戶目錄（docs/sync-protocol.md 6.1～6.4、13；C# 的 MyriagentHub/Sync/Catalog.cs）：logical_accounts（邏輯帳戶）與
// account_links（「邏輯帳戶 × 電腦」的一格）。電腦以 LinksPublish 送每個本機帳戶的摘要，伺服器依 6.1 的順序（這個本機帳戶已有的連結 →
// 電腦宣告的 logicalAccountId → identityKey）連到邏輯帳戶，對不上就以這台的名稱與顏色新建一個（identityKey 是 null 時不新建）。
// 結果以整份的 Catalog 推給每台在線的電腦（電腦從中取自己的對應與用量指派）。
//
// 記憶體裡的目錄（catalogState）只在 g.mu 底下讀寫；每次修改同步寫進資料庫（write-through），重開伺服器時從資料庫讀回。
// 既有的推得 id（W2-LA 之前一台電腦的一個本機帳戶就是一個邏輯帳戶）：本機帳戶第一次建立邏輯帳戶時沿用 LogicalAccountID(電腦, 本機帳戶)，
// 伺服器上既有對話的 accountId 不變；之後別台同一個身分的連結加入它（擁有者 2026-12-10 的決定）。

func init() {
	registerSchema(
		`CREATE TABLE IF NOT EXISTS logical_accounts(logical_account_id TEXT PRIMARY KEY, provider TEXT NOT NULL, identity_key TEXT NOT NULL UNIQUE,
			label TEXT NOT NULL, color TEXT NOT NULL, sort_order INTEGER NOT NULL, expected_email TEXT, expected_org_id TEXT, plan_hint TEXT,
			version INTEGER NOT NULL, created_at INTEGER NOT NULL, deleted_at INTEGER)`,
		`CREATE TABLE IF NOT EXISTS account_links(logical_account_id TEXT NOT NULL, device_id TEXT NOT NULL, local_account_id TEXT NOT NULL,
			config_kind TEXT NOT NULL, status TEXT NOT NULL, status_text TEXT, email TEXT, org_id TEXT, plan TEXT, access_expires_at INTEGER,
			login_expires_at INTEGER, login_busy INTEGER NOT NULL, identity_ok INTEGER NOT NULL, sessions_json TEXT, checked_at INTEGER,
			version INTEGER NOT NULL, PRIMARY KEY(logical_account_id, device_id))`,
		`CREATE INDEX IF NOT EXISTS account_links_device ON account_links(device_id, local_account_id)`,
		`CREATE TABLE IF NOT EXISTS usage_pollers(logical_account_id TEXT PRIMARY KEY, device_id TEXT NOT NULL, term INTEGER NOT NULL, assigned_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS usage_latest(logical_account_id TEXT PRIMARY KEY, snapshot_json TEXT NOT NULL, source_device_id TEXT NOT NULL,
			term INTEGER, received_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS usage_points(logical_account_id TEXT NOT NULL, window_key TEXT NOT NULL, at INTEGER NOT NULL, percent REAL NOT NULL,
			PRIMARY KEY(logical_account_id, window_key, at))`,
	)
	registerDeviceCall(syncproto.MLinksPublish, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		var p syncproto.LinksPublish
		if json.Unmarshal(data, &p) != nil || len(p.Links) > syncproto.MaxLinksPerDevice || len(p.Present) > syncproto.MaxLinksPerDevice {
			return nil, syncproto.CodeError("invalid")
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		return struct{}{}, g.applyLinks(c.id, &p, time.Now().UnixMilli())
	})
	registerDeviceCall(syncproto.MHeartbeat, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.cat().beats[c.id] = time.Now().UnixMilli()
		return struct{}{}, nil
	})
	registerProvenHook(func(g *gateway, c *deviceConn) {
		cs := g.cat()
		cs.beats[c.id] = time.Now().UnixMilli()
		g.reassessUsage(time.Now().UnixMilli())
		c.enqueue(syncproto.MCatalog, g.catalogFor(c.id))
	})
	registerGoneHook(func(g *gateway, c *deviceConn) {
		delete(g.cat().beats, c.id)
		g.reassessUsage(time.Now().UnixMilli())
	})
	registerGatewayTick(func(g *gateway, now time.Time) {
		cs := g.cat()
		ms := now.UnixMilli()
		g.dropGoneLinks()
		if ms-cs.lastReassess >= usageReassessMs {
			g.reassessUsage(ms)
		}
		if cs.dirty {
			cs.dirty = false
			for id, d := range g.devices {
				if d.conn != nil && d.row.RevokedAt == 0 {
					d.conn.enqueue(syncproto.MCatalog, g.catalogFor(id))
				}
			}
		}
	})
}

// usageReassessMs：用量指派每 15 秒重算一次（心跳逾時 60 秒，15 秒內會發現）
const usageReassessMs = 15_000

type laAccount struct {
	id, provider, identityKey, label, color string
	sortOrder                               int
	expectedEmail, expectedOrg, planHint    *string
	version, createdAt, deletedAt           int64
}

type laLink struct {
	logical, device, local, configKind, status string
	statusText, email, org, plan               *string
	accessExp, loginExp, checkedAt             *int64
	loginBusy, identityOK                      bool
	sessions                                   *syncproto.LinkSessions
	version                                    int64
}

type laPoller struct {
	device     string
	term       int64
	assignedAt int64
}

type usagePoint struct {
	at      int64
	percent float64
}

// catalogState：記憶體裡的目錄（g.mu 保護）
type catalogState struct {
	accounts     map[string]*laAccount
	links        map[string]map[string]*laLink // 邏輯帳戶 → 電腦 → 連結
	pollers      map[string]*laPoller
	usage        map[string]*syncproto.CatalogUsage
	points       map[string]map[string][]usagePoint // 邏輯帳戶 → 線上的時間窗鍵 → 點（時間遞增）
	beats        map[string]int64                   // 電腦 → 最後一次心跳（伺服器時間；只在記憶體）
	lastSession  map[[2]string]int64                // (電腦, 邏輯帳戶) → 上次採用不帶 term 的上傳
	polls        map[string][]int64                 // 被採用的帶 term 上傳（usagePollsPerHour）
	dirty        bool                               // 要重推 Catalog
	lastReassess int64
}

var catalogs sync.Map // *gateway → *catalogState

// cat：這個閘道的目錄（第一次用時從資料庫讀；持有 g.mu）
func (g *gateway) cat() *catalogState {
	if v, ok := catalogs.Load(g); ok {
		return v.(*catalogState)
	}
	cs := &catalogState{accounts: map[string]*laAccount{}, links: map[string]map[string]*laLink{}, pollers: map[string]*laPoller{},
		usage: map[string]*syncproto.CatalogUsage{}, points: map[string]map[string][]usagePoint{}, beats: map[string]int64{},
		lastSession: map[[2]string]int64{}, polls: map[string][]int64{}}
	g.loadCatalog(cs)
	catalogs.Store(g, cs)
	return cs
}

func nullStr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	s := ns.String
	return &s
}

func nullInt(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func (g *gateway) loadCatalog(cs *catalogState) {
	db := g.s.st.db
	var renamed []*laAccount
	if rows, err := db.Query(`SELECT logical_account_id, provider, identity_key, label, color, sort_order, expected_email, expected_org_id, plan_hint,
		version, created_at, deleted_at FROM logical_accounts`); err == nil {
		for rows.Next() {
			a := &laAccount{}
			var email, org, plan sql.NullString
			var deleted sql.NullInt64
			if rows.Scan(&a.id, &a.provider, &a.identityKey, &a.label, &a.color, &a.sortOrder, &email, &org, &plan, &a.version, &a.createdAt, &deleted) == nil {
				a.expectedEmail, a.expectedOrg, a.planHint, a.deletedAt = nullStr(email), nullStr(org), nullStr(plan), deleted.Int64
				if cleaned := stripLegacyLocalSuffix(a.label); cleaned != a.label {
					a.label = cleaned
					renamed = append(renamed, a)
				}
				cs.accounts[a.id] = a
			}
		}
		rows.Close()
	}
	for _, a := range renamed {
		_, _ = db.Exec(`UPDATE logical_accounts SET label=? WHERE logical_account_id=?`, a.label, a.id)
	}
	if rows, err := db.Query(`SELECT logical_account_id, device_id, local_account_id, config_kind, status, status_text, email, org_id, plan,
		access_expires_at, login_expires_at, login_busy, identity_ok, sessions_json, checked_at, version FROM account_links`); err == nil {
		for rows.Next() {
			l := &laLink{}
			var text, email, org, plan, sess sql.NullString
			var access, login, checked sql.NullInt64
			var busy, ok int
			if rows.Scan(&l.logical, &l.device, &l.local, &l.configKind, &l.status, &text, &email, &org, &plan, &access, &login, &busy, &ok, &sess, &checked, &l.version) == nil {
				l.statusText, l.email, l.org, l.plan = nullStr(text), nullStr(email), nullStr(org), nullStr(plan)
				l.accessExp, l.loginExp, l.checkedAt = nullInt(access), nullInt(login), nullInt(checked)
				l.loginBusy, l.identityOK = busy != 0, ok != 0
				if sess.Valid {
					var s syncproto.LinkSessions
					if json.Unmarshal([]byte(sess.String), &s) == nil {
						l.sessions = &s
					}
				}
				cs.putLink(l)
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT logical_account_id, device_id, term, assigned_at FROM usage_pollers`); err == nil {
		for rows.Next() {
			var id string
			p := &laPoller{}
			if rows.Scan(&id, &p.device, &p.term, &p.assignedAt) == nil {
				cs.pollers[id] = p
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT logical_account_id, snapshot_json, source_device_id, term, received_at FROM usage_latest`); err == nil {
		for rows.Next() {
			var id, js string
			var term sql.NullInt64
			u := &syncproto.CatalogUsage{}
			if rows.Scan(&id, &js, &u.SourceDeviceID, &term, &u.ReceivedAt) == nil && json.Unmarshal([]byte(js), &u.Usage) == nil {
				u.Term = nullInt(term)
				cs.usage[id] = u
			}
		}
		rows.Close()
	}
	cut := time.Now().UnixMilli() - syncproto.UsagePointsKeepMs
	if rows, err := db.Query(`SELECT logical_account_id, window_key, at, percent FROM usage_points WHERE at >= ? ORDER BY at`, cut); err == nil {
		for rows.Next() {
			var id, key string
			var p usagePoint
			if rows.Scan(&id, &key, &p.at, &p.percent) == nil {
				cs.addPoint(id, key, p)
			}
		}
		rows.Close()
	}
}

func (cs *catalogState) putLink(l *laLink) {
	m := cs.links[l.logical]
	if m == nil {
		m = map[string]*laLink{}
		cs.links[l.logical] = m
	}
	m[l.device] = l
}

func (cs *catalogState) addPoint(id, key string, p usagePoint) {
	m := cs.points[id]
	if m == nil {
		m = map[string][]usagePoint{}
		cs.points[id] = m
	}
	list := m[key]
	if n := len(list); n > 0 && list[n-1].at == p.at {
		list[n-1] = p // 同一毫秒的兩點：後到的取代先到的
	} else {
		list = append(list, p)
	}
	m[key] = list
}

// linkOf：(電腦, 本機帳戶) 目前的連結
func (cs *catalogState) linkOf(device, local string) *laLink {
	for _, m := range cs.links {
		if l := m[device]; l != nil && l.local == local {
			return l
		}
	}
	return nil
}

func (cs *catalogState) live(id string) *laAccount {
	if a := cs.accounts[id]; a != nil && a.deletedAt == 0 {
		return a
	}
	return nil
}

func (cs *catalogState) byIdentity(key string) *laAccount {
	for _, a := range cs.accounts {
		if a.identityKey == key {
			return a
		}
	}
	return nil
}

// ---- 寫入（持有 g.mu；同步寫進資料庫）----

func (g *gateway) saveAccount(a *laAccount) error {
	var deleted any
	if a.deletedAt != 0 {
		deleted = a.deletedAt
	}
	_, err := g.s.st.db.Exec(`INSERT INTO logical_accounts(logical_account_id, provider, identity_key, label, color, sort_order, expected_email,
		expected_org_id, plan_hint, version, created_at, deleted_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(logical_account_id) DO UPDATE SET label=excluded.label, color=excluded.color, sort_order=excluded.sort_order,
		version=excluded.version, deleted_at=excluded.deleted_at`,
		a.id, a.provider, a.identityKey, a.label, a.color, a.sortOrder, a.expectedEmail, a.expectedOrg, a.planHint, a.version, a.createdAt, deleted)
	return err
}

func (g *gateway) saveLink(l *laLink) error {
	var sess any
	if l.sessions != nil {
		b, _ := json.Marshal(l.sessions)
		sess = string(b)
	}
	_, err := g.s.st.db.Exec(`INSERT INTO account_links(logical_account_id, device_id, local_account_id, config_kind, status, status_text, email, org_id,
		plan, access_expires_at, login_expires_at, login_busy, identity_ok, sessions_json, checked_at, version) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(logical_account_id, device_id) DO UPDATE SET local_account_id=excluded.local_account_id, config_kind=excluded.config_kind,
		status=excluded.status, status_text=excluded.status_text, email=excluded.email, org_id=excluded.org_id, plan=excluded.plan,
		access_expires_at=excluded.access_expires_at, login_expires_at=excluded.login_expires_at, login_busy=excluded.login_busy,
		identity_ok=excluded.identity_ok, sessions_json=excluded.sessions_json, checked_at=excluded.checked_at, version=excluded.version`,
		l.logical, l.device, l.local, l.configKind, l.status, l.statusText, l.email, l.org, l.plan, l.accessExp, l.loginExp, b2i(l.loginBusy),
		b2i(l.identityOK), sess, l.checkedAt, l.version)
	return err
}

func (g *gateway) deleteLink(cs *catalogState, l *laLink) error {
	if m := cs.links[l.logical]; m != nil && m[l.device] == l {
		delete(m, l.device)
		if len(m) == 0 {
			delete(cs.links, l.logical)
		}
	}
	g.markList() // 對話清單與標頭的 accountId 跟著連結換算
	_, err := g.s.st.db.Exec(`DELETE FROM account_links WHERE logical_account_id=? AND device_id=?`, l.logical, l.device)
	return err
}

// catalogChanged：目錄變了：重推 Catalog、瀏覽器的 accounts 重送、用量指派重算
func (g *gateway) catalogChanged() {
	cs := g.cat()
	cs.dirty = true
	cs.lastReassess = 0
	g.markAccounts()
}

// applyLinks：一台電腦的 LinksPublish（持有 g.mu）。每筆照 linkUpsert；Present 不是 nil 時刪掉這台清單外的連結（link.removed）
func (g *gateway) applyLinks(deviceID string, p *syncproto.LinksPublish, now int64) error {
	d := g.devices[deviceID]
	if d == nil || d.row.RevokedAt != 0 {
		return nil
	}
	cs := g.cat()
	cs.beats[deviceID] = now
	for i := range p.Links {
		if syncproto.ValidateLink(&p.Links[i]) != "" {
			continue // 不合格的那一筆不採用（不回錯誤，同 C# 的 rejected：裝置不重送）
		}
		if err := g.linkUpsert(cs, deviceID, &p.Links[i], now); err != nil {
			return syncproto.CodeError("unavailable")
		}
	}
	if p.Present != nil {
		keep := map[string]bool{}
		for _, id := range p.Present {
			keep[id] = true
		}
		for _, m := range cs.links {
			if l := m[deviceID]; l != nil && !keep[l.local] {
				if err := g.deleteLink(cs, l); err != nil {
					return syncproto.CodeError("unavailable")
				}
				g.catalogChanged()
			}
		}
	}
	return nil
}

// linkUpsert：一個本機帳戶的狀態摘要（sync-protocol 6.1，C# 的 Catalog.LinkUpsert）。對應的邏輯帳戶依序取：
//  1. 這個本機帳戶已有的連結（目錄裡、沒刪除）
//  2. 電腦宣告的 logicalAccountId（「在這台登入」：目錄裡、沒刪除、種類相同）
//  3. identityKey 相同的邏輯帳戶（被刪除的恢復）→ 都沒有就以這台的名稱與顏色新建（identityKey 是 null 時不新建）
//
// 連結後身分不同標 identityOk=false；但改登的帳號在目錄裡已經有（種類相同、這台還沒連到它）就把這一格搬過去，原本的邏輯帳戶因此一台都沒有
// 連結時從目錄刪除（2026-12-08）。
func (g *gateway) linkUpsert(cs *catalogState, deviceID string, p *syncproto.LinkUpsert, now int64) error {
	existing := cs.linkOf(deviceID, p.LocalAccountID)
	var account *laAccount
	if existing != nil {
		account = cs.live(existing.logical)
	}
	if account == nil && p.LogicalAccountID != nil {
		if claimed := cs.live(*p.LogicalAccountID); claimed != nil && claimed.provider == p.Provider {
			account = claimed
		}
	}
	created := false
	if account == nil && p.IdentityKey != nil {
		account = cs.byIdentity(*p.IdentityKey)
		if account != nil && account.deletedAt != 0 {
			// 被刪除的邏輯帳戶又有電腦回報同一個身分：恢復它（identity_key 唯一，不能另建）
			account.deletedAt = 0
			account.version++
			if err := g.saveAccount(account); err != nil {
				return err
			}
		}
		if account == nil {
			account = g.newLogicalAccount(cs, deviceID, p, now)
			if err := g.saveAccount(account); err != nil {
				delete(cs.accounts, account.id)
				return err
			}
			created = true
		}
	}
	if account == nil {
		return nil
	}
	if occupied := cs.links[account.id][deviceID]; occupied != nil && occupied.local != p.LocalAccountID {
		return nil
	}
	moved := false
	if target := cs.relinkTarget(deviceID, account, p); target != nil {
		if target.deletedAt != 0 {
			target.deletedAt = 0
			target.version++
			if err := g.saveAccount(target); err != nil {
				return err
			}
		}
		account, moved = target, true
	}
	if existing != nil && existing.logical != account.id {
		old := existing.logical
		if err := g.deleteLink(cs, existing); err != nil {
			return err
		}
		if cs.live(old) != nil && moved && len(cs.links[old]) == 0 {
			// 搬走之後一台都沒有連結：這個帳號已經被換掉了，從目錄刪除（之後有電腦回報這個身分會再恢復）
			if err := g.deleteLogicalAccount(cs, old, now); err != nil {
				return err
			}
			g.s.st.audit("device", "", "account.deleted", old, "ok", map[string]any{"reason": "relinked", "deviceId": deviceID, "to": account.id})
		}
	}
	prev := cs.links[account.id][deviceID]
	firstLink := prev == nil
	identityOK := p.IdentityKey == nil || *p.IdentityKey == account.identityKey
	l := &laLink{logical: account.id, device: deviceID, local: p.LocalAccountID, configKind: p.ConfigKind, status: p.Status,
		statusText: syncproto.CleanCatalogText(p.StatusText, syncproto.MaxCatalogText), email: syncproto.CleanCatalogText(p.Email, syncproto.MaxCatalogEmail),
		org: syncproto.CleanCatalogText(p.OrgID, syncproto.MaxCatalogShortText), plan: syncproto.CleanCatalogText(p.Plan, syncproto.MaxCatalogShortText),
		accessExp: p.AccessExpiresAt, loginExp: p.LoginExpiresAt, loginBusy: p.LoginBusy, identityOK: identityOK, version: 1}
	sess := p.Sessions
	l.sessions = &sess
	if p.CheckedAt != 0 {
		c := p.CheckedAt
		l.checkedAt = &c
	}
	if prev != nil {
		l.version = prev.version + 1
		if sameLink(prev, l) {
			return nil
		}
	}
	if err := g.saveLink(l); err != nil {
		return err
	}
	cs.putLink(l)
	g.catalogChanged()
	if firstLink {
		g.markList()
		g.refreshOpenHeaders(deviceID)
		g.s.st.audit("device", "", "account.linked", account.id, "ok", map[string]any{"deviceId": deviceID, "created": created, "identityOk": identityOK})
	}
	return nil
}

func stripLegacyLocalSuffix(label string) string {
	if strings.HasSuffix(label, "（本機）") {
		if trimmed := strings.TrimSpace(strings.TrimSuffix(label, "（本機）")); trimmed != "" {
			return trimmed
		}
	}
	return label
}

// newLogicalAccount：以這台的名稱、顏色與順序新建邏輯帳戶。id 沿用這個本機帳戶推得的 id（既有對話的 accountId 不變）；已被用掉時另配亂數
func (g *gateway) newLogicalAccount(cs *catalogState, deviceID string, p *syncproto.LinkUpsert, now int64) *laAccount {
	id := syncproto.LogicalAccountID(deviceID, p.LocalAccountID)
	for cs.accounts[id] != nil {
		id = syncproto.NewLogicalAccountID()
	}
	a := &laAccount{id: id, provider: p.Provider, identityKey: *p.IdentityKey, label: stripLegacyLocalSuffix(syncproto.CleanLabel(p.Label, syncproto.MaxCatalogLabel)),
		color: p.Color, sortOrder: p.SortOrder, expectedEmail: syncproto.CleanCatalogText(p.Email, syncproto.MaxCatalogEmail),
		expectedOrg: syncproto.CleanCatalogText(p.OrgID, syncproto.MaxCatalogShortText), planHint: syncproto.CleanCatalogText(p.Plan, syncproto.MaxCatalogShortText),
		version: 1, createdAt: now}
	cs.accounts[id] = a
	return a
}

// relinkTarget：連結要不要搬到另一個邏輯帳戶：這台回報的身分（不是 null）和 current 的不同，目錄裡已經有這個身分、種類相同的邏輯帳戶
// （被刪除的也算），而且這台還沒有連到它。回 nil＝不搬
func (cs *catalogState) relinkTarget(deviceID string, current *laAccount, p *syncproto.LinkUpsert) *laAccount {
	if p.IdentityKey == nil || *p.IdentityKey == current.identityKey {
		return nil
	}
	t := cs.byIdentity(*p.IdentityKey)
	if t == nil || t.id == current.id || t.provider != p.Provider || cs.links[t.id][deviceID] != nil {
		return nil
	}
	return t
}

func sameLink(a, b *laLink) bool {
	x, y := *a, *b
	x.version, y.version = 0, 0
	x.checkedAt, y.checkedAt = nil, nil
	xs, _ := json.Marshal(x.sessions)
	ys, _ := json.Marshal(y.sessions)
	x.sessions, y.sessions = nil, nil
	return string(xs) == string(ys) && x.logical == y.logical && x.device == y.device && x.local == y.local && x.configKind == y.configKind &&
		x.status == y.status && eqStr(x.statusText, y.statusText) && eqStr(x.email, y.email) && eqStr(x.org, y.org) && eqStr(x.plan, y.plan) &&
		eqInt(x.accessExp, y.accessExp) && eqInt(x.loginExp, y.loginExp) && x.loginBusy == y.loginBusy && x.identityOK == y.identityOK
}

func eqStr(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func eqInt(a, b *int64) bool  { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// deleteLogicalAccount：從目錄刪除（各台解除連結、本機帳戶保留）
func (g *gateway) deleteLogicalAccount(cs *catalogState, id string, now int64) error {
	a := cs.live(id)
	if a == nil {
		return nil
	}
	a.deletedAt = now
	a.version++
	if err := g.saveAccount(a); err != nil {
		a.deletedAt = 0
		return err
	}
	for _, l := range cs.links[id] {
		if err := g.deleteLink(cs, l); err != nil {
			return err
		}
	}
	g.catalogChanged()
	return nil
}

// dropGoneLinks：已撤銷或移除的電腦的連結解除（C# 在撤銷時解除；這裡每秒補一次）
func (g *gateway) dropGoneLinks() {
	cs := g.cat()
	for _, m := range cs.links {
		for dev, l := range m {
			if d := g.devices[dev]; d == nil || d.row.RevokedAt != 0 || d.row.Removed {
				if g.deleteLink(cs, l) == nil {
					g.catalogChanged()
				}
			}
		}
	}
}

// activeDevices：未撤銷的電腦（依配對時間、id）
func (g *gateway) activeDevices() []*devState {
	list := []*devState{}
	for _, d := range g.devices {
		if d.row.RevokedAt == 0 && !d.row.Removed {
			list = append(list, d)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].row.CreatedAt != list[j].row.CreatedAt {
			return list[i].row.CreatedAt < list[j].row.CreatedAt
		}
		return list[i].row.ID < list[j].row.ID
	})
	return list
}

func (g *gateway) deviceActive(id string) bool {
	d := g.devices[id]
	return d != nil && d.row.RevokedAt == 0 && !d.row.Removed
}

// orderedAccounts：未刪除、同步的邏輯帳戶，依 sort_order → created_at → id（C# 的 AccountOrderRules.Sort）
func (cs *catalogState) orderedAccounts() []*laAccount {
	list := []*laAccount{}
	for _, a := range cs.accounts {
		if a.deletedAt == 0 && syncproto.IsCatalogProvider(a.provider) {
			list = append(list, a)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.sortOrder != b.sortOrder {
			return a.sortOrder < b.sortOrder
		}
		if a.createdAt != b.createdAt {
			return a.createdAt < b.createdAt
		}
		return a.id < b.id
	})
	return list
}

// activeLinks：這個邏輯帳戶在未撤銷電腦上的連結（依 deviceId）
func (g *gateway) activeLinks(id string) []*laLink {
	out := []*laLink{}
	for dev, l := range g.cat().links[id] {
		if g.deviceActive(dev) {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].device < out[j].device })
	return out
}

// catalogFor：推給某台電腦的整份目錄（持有 g.mu）
func (g *gateway) catalogFor(deviceID string) syncproto.Catalog {
	cs := g.cat()
	out := syncproto.Catalog{Accounts: []syncproto.CatalogAccount{}, Devices: []syncproto.CatalogDevice{}, Assignments: []syncproto.UsageAssign{}}
	for _, a := range cs.orderedAccounts() {
		poller := ""
		if p := cs.pollers[a.id]; p != nil {
			poller = p.device
		}
		ca := syncproto.CatalogAccount{LogicalAccountID: a.id, Provider: a.provider, IdentityKey: a.identityKey, Label: a.label, Color: a.color,
			SortOrder: a.sortOrder, ExpectedEmail: a.expectedEmail, ExpectedOrgID: a.expectedOrg, PlanHint: a.planHint, Version: a.version,
			Links: []syncproto.AccountLinkView{}, Usage: cs.usage[a.id]}
		mine := false
		for _, l := range g.activeLinks(a.id) {
			ca.Links = append(ca.Links, syncproto.AccountLinkView{DeviceID: l.device, LocalAccountID: l.local, ConfigKind: l.configKind, Status: l.status,
				StatusText: l.statusText, Email: l.email, OrgID: l.org, Plan: l.plan, AccessExpiresAt: l.accessExp, LoginExpiresAt: l.loginExp,
				LoginBusy: l.loginBusy, IdentityOK: l.identityOK, Sessions: l.sessions, CheckedAt: l.checkedAt, UsagePoller: l.device == poller})
			mine = mine || l.device == deviceID
		}
		out.Accounts = append(out.Accounts, ca)
		if p := cs.pollers[a.id]; p != nil && p.term > 0 && (mine || p.device == deviceID) {
			out.Assignments = append(out.Assignments, syncproto.UsageAssign{LogicalAccountID: a.id, Term: p.term, On: p.device == deviceID})
		}
	}
	for _, d := range g.activeDevices() {
		out.Devices = append(out.Devices, syncproto.CatalogDevice{DeviceID: d.row.ID, Name: d.row.Name, Online: d.online()})
	}
	return out
}
