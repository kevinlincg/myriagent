package agent

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 帳戶目錄的電腦端（docs/sync-protocol.md 6、12.5～12.7、13；C# 的 CatalogSync、CatalogSyncRules、SyncViewRules、AccountIdentityRules）：
//   - 連上之後每秒檢查一次這台本機帳戶的摘要（LinkUpsert），摘要有變才送 LinksPublish；每 20 秒送一次 Heartbeat（用量指派要心跳）
//   - 伺服器推來的 Catalog（整份）記在記憶體：本機帳戶對到哪個邏輯帳戶、各台的狀態、共享用量、這台的用量指派
//   - 帳戶清單加上目錄的欄位（logicalId、devices、otherSessions），目錄裡有、這台沒有的帳戶列成 remoteOnly
//   - 「在這台登入」（accountAdd 帶 logicalAccountId）：檢查過後新增本機帳戶並記下宣告，登入完成後由伺服器連到那個邏輯帳戶
//
// 代理種類：Claude、Codex 一律送；Grok、Antigravity 要 prov1（C# 的 SyncProviderRules）。Go 版的伺服器一定支援 prov1，
// 而電腦端讀不到 Hello 協商的功能（sync_conn.go 不屬於這個套件），所以視為已協商（見 catalogProv1）。
//
// 鎖的順序：h.mu → s.mu → cs.mu；持有 cs.mu 時不拿別的鎖、不等網路。

// catalogProv1：Grok、Antigravity 進目錄（Go 版伺服器一律登記 syncproto.FeatureProv1）
const catalogProv1 = true

const catalogHeartbeat = 20 * time.Second

type catState struct {
	links map[string]*accountLinkEntry // sync/account-links.json（h.mu 保護）

	mu             sync.Mutex
	catalog        *syncproto.Catalog
	assign         map[string]syncproto.UsageAssign
	online         bool
	disconnectedAt int64
	conn           *syncConn
	ctx            context.Context
	sent           map[string]string // 本機帳戶 → 上次送出的摘要
	present        string
	lastSession    map[string]int64 // 邏輯帳戶 → 上次送不帶 term 的用量
	lastTermed     map[string]int64 // 邏輯帳戶 → 上次送帶 term 的用量的 fetchedAt
}

var catStates sync.Map // *syncer → *catState

func catOf(s *syncer) *catState {
	if v, ok := catStates.Load(s); ok {
		return v.(*catState)
	}
	v, _ := catStates.LoadOrStore(s, &catState{assign: map[string]syncproto.UsageAssign{}, lastSession: map[string]int64{}, lastTermed: map[string]int64{}})
	return v.(*catState)
}

func init() {
	registerSyncOnline(func(ctx context.Context, s *syncer, conn *syncConn) error {
		cs := catOf(s)
		cs.mu.Lock()
		cs.online, cs.conn, cs.ctx, cs.sent, cs.present = true, conn, ctx, nil, ""
		cs.mu.Unlock()
		if err := s.publishLinks(ctx, conn); err != nil {
			return err
		}
		go s.catalogLoop(ctx, conn)
		return nil
	})
	registerSyncMsg(syncproto.MCatalog, func(s *syncer, conn *syncConn, data json.RawMessage) {
		var c syncproto.Catalog
		if json.Unmarshal(data, &c) != nil {
			return
		}
		turnedOn := s.storeCatalog(&c)
		go s.applyCatalog(turnedOn)
	})
	accountViewsHook = decorateAccountViews
	usagePollGate = shouldPollUsage
	usageObserverHooks = append(usageObserverHooks, uploadUsage)
	probeObserverHook = func(h *Hub, a *Account, r *probeResult) {
		if r.orgID == "" || r.email == "" {
			return
		}
		s := syncerOf(h)
		if s == nil {
			return
		}
		cs := catOf(s)
		e := cs.linkEntry(s.root, a.ID)
		if e.OrgID != r.orgID || e.OrgEmail != r.email {
			e.OrgID, e.OrgEmail = r.orgID, r.email
			cs.saveAccountLinks(s.root)
		}
	}
	accountRemovedHooks = append(accountRemovedHooks, func(h *Hub, a *Account) {
		if s := syncerOf(h); s != nil {
			catOf(s).forgetAccountLink(s.root, a.ID)
		}
	})
}

// catalogLoop：連線期間每秒檢查連結、定時送心跳；連線結束時記下斷線時間（用量閘門 5 分鐘後回到各自查詢）
func (s *syncer) catalogLoop(ctx context.Context, conn *syncConn) {
	cs := catOf(s)
	defer func() {
		cs.mu.Lock()
		if cs.conn == conn {
			cs.online, cs.conn, cs.disconnectedAt = false, nil, nowMs()
		}
		cs.mu.Unlock()
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	lastBeat := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.peer.Done():
			return
		case <-tick.C:
		}
		if s.publishLinks(ctx, conn) != nil {
			return
		}
		if time.Since(lastBeat) >= catalogHeartbeat {
			lastBeat = time.Now()
			var ack struct{}
			if s.callCtx(ctx, conn, syncproto.MHeartbeat, struct{}{}, &ack) != nil {
				return
			}
		}
	}
}

func (s *syncer) deviceID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return ""
	}
	return s.cfg.DeviceID
}

// catalogLogicalOf：(這台, 本機帳戶) 在目錄裡對到的邏輯帳戶；沒有回空字串
func catalogLogicalOf(s *syncer, dev, local string) string {
	cs := catOf(s)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.mappedLocked(dev)[local]
}

// mappedLocked：這台的本機帳戶 → 邏輯帳戶（持有 cs.mu）
func (cs *catState) mappedLocked(dev string) map[string]string {
	m := map[string]string{}
	if cs.catalog == nil || dev == "" {
		return m
	}
	for _, a := range cs.catalog.Accounts {
		for _, l := range a.Links {
			if l.DeviceID == dev {
				m[l.LocalAccountID] = a.LogicalAccountID
			}
		}
	}
	return m
}

func (cs *catState) accountLocked(id string) *syncproto.CatalogAccount {
	if cs.catalog == nil {
		return nil
	}
	for i := range cs.catalog.Accounts {
		if cs.catalog.Accounts[i].LogicalAccountID == id {
			return &cs.catalog.Accounts[i]
		}
	}
	return nil
}

func (cs *catState) linkLocked(dev, local string) (*syncproto.CatalogAccount, *syncproto.AccountLinkView) {
	if cs.catalog == nil {
		return nil, nil
	}
	for i := range cs.catalog.Accounts {
		a := &cs.catalog.Accounts[i]
		for j := range a.Links {
			if l := &a.Links[j]; l.DeviceID == dev && l.LocalAccountID == local {
				return a, l
			}
		}
	}
	return nil, nil
}

// ---- 送連結 ----

// identityKeyOf：本機帳戶的身分鍵（sync-protocol 13.2；回空字串＝null）
func identityKeyOf(a *Account, e *accountLinkEntry, catalogKey string) string {
	switch a.Provider {
	case "Claude":
		org, published := "", ""
		if e != nil {
			published = e.Published
			if e.OrgID != "" && a.email != "" && strings.EqualFold(e.OrgEmail, a.email) {
				org = e.OrgID
			}
		}
		return syncproto.ClaudeIdentityKey(a.email, org, published, catalogKey, claudeOrgHint(a, org))
	case "Codex":
		return syncproto.EmailIdentityKey("codex:", a.email)
	case "Grok":
		return syncproto.EmailIdentityKey("grok:", a.email)
	case "Antigravity":
		return syncproto.EmailIdentityKey("antigravity:", a.email)
	}
	return ""
}

// buildLinks：這台要送的連結（持有 h.mu）。回傳連結、各本機帳戶的摘要、目前所有本機帳戶 id
func (s *syncer) buildLinks() (syncproto.LinksPublish, map[string]string) {
	h := s.h
	dev := s.deviceID()
	cs := catOf(s)
	cs.mu.Lock()
	mapped := cs.mappedLocked(dev)
	providers := map[string]string{}
	keys := map[string]string{}
	if cs.catalog != nil {
		for _, a := range cs.catalog.Accounts {
			providers[a.LogicalAccountID], keys[a.LogicalAccountID] = a.Provider, a.IdentityKey
		}
	}
	cs.mu.Unlock()
	linkedHere := map[string]bool{}
	for _, l := range mapped {
		linkedHere[l] = true
	}
	views := map[string]AccountView{}
	for _, v := range h.baseAccountViews() {
		views[v.ID] = v
	}
	entries := cs.accountLinks(s.root)
	claimedEarlier := map[string]bool{}
	out := syncproto.LinksPublish{Links: []syncproto.LinkUpsert{}, Present: []string{}}
	for i, a := range h.accounts {
		out.Present = append(out.Present, a.ID)
		if !syncproto.ProviderPublishable(a.Provider, catalogProv1) || a.status == "" || a.status == syncproto.LinkStatusChecking ||
			!syncproto.IsLocalAccountID(a.ID) {
			continue
		}
		e := entries[a.ID]
		claim := ""
		if e != nil {
			claim = e.Claim
		}
		same := map[string]bool{}
		for id, p := range providers {
			same[id] = p == a.Provider
		}
		logical := syncproto.ResolveLinkLogical(mapped[a.ID], claim, same, linkedHere, claimedEarlier)
		key := identityKeyOf(a, e, keys[logical])
		if key == "" && logical == "" {
			continue
		}
		p := syncproto.LinkUpsert{LocalAccountID: a.ID, Provider: a.Provider, ConfigKind: syncproto.ConfigKindIsolated, IdentityKey: strPtr(key),
			LogicalAccountID: strPtr(logical), Status: a.status, StatusText: syncproto.CleanCatalogText(strPtr(a.statusText()), syncproto.MaxCatalogText),
			Email: strPtr(a.email), Plan: strPtr(a.plan), LoginBusy: a.rt.loginBusy, SortOrder: i}
		if a.IsSystemDefault {
			p.ConfigKind = syncproto.ConfigKindSystem
		}
		if a.Provider == "Claude" && e != nil && e.OrgID != "" && strings.EqualFold(e.OrgEmail, a.email) {
			p.OrgID = strPtr(e.OrgID)
		}
		if a.rt.accessExpiresAt > 0 && a.rt.accessExpiresAt <= syncproto.MaxUnixMs {
			x := a.rt.accessExpiresAt
			p.AccessExpiresAt = &x
		}
		// sync-protocol 13.3：只有 Claude、狀態 ready 時送登入期限
		if a.Provider == "Claude" && a.status == syncproto.LinkStatusReady && a.rt.loginExpiresAt > 0 && a.rt.loginExpiresAt <= syncproto.MaxUnixMs {
			x := a.rt.loginExpiresAt
			p.LoginExpiresAt = &x
		}
		if v, ok := views[a.ID]; ok {
			p.Sessions = syncproto.LinkSessions{Open: v.Sessions.Open, Running: v.Sessions.Running, Waiting: v.Sessions.Waiting, Background: v.Sessions.Background}
			if n := v.Sessions.Programs; n > 0 {
				p.Sessions.Programs = &n
			}
			if n := v.Sessions.Subagents; n > 0 {
				p.Sessions.Subagents = &n
			}
		}
		p.Label = syncproto.CleanLabel(a.Label, syncproto.MaxCatalogLabel)
		if p.Label == "" {
			p.Label = providerShortName(a.Provider)
		}
		p.Color = a.Color
		if !syncproto.IsCatalogColor(p.Color) {
			p.Color = "#888888"
		}
		if !syncproto.IsOptionalText(p.Email, syncproto.MaxCatalogEmail) || !syncproto.IsOptionalText(p.Plan, syncproto.MaxCatalogShortText) {
			continue
		}
		out.Links = append(out.Links, p)
	}
	dup := syncproto.DuplicateIdentity(out.Links)
	kept := out.Links[:0]
	digests := map[string]string{}
	changed := false
	for _, p := range out.Links {
		if dup[p.LocalAccountID] {
			continue
		}
		kept = append(kept, p)
		d := p
		d.CheckedAt = 0
		if mapped[p.LocalAccountID] != "" {
			// 已連好的：名稱、顏色、順序與對應以目錄為準，不因本機的變動重送
			d.LogicalAccountID, d.Label, d.Color, d.SortOrder = nil, "", "", 0
		}
		b, _ := json.Marshal(d)
		digests[p.LocalAccountID] = string(b)
		if p.IdentityKey != nil {
			if e := cs.linkEntry(s.root, p.LocalAccountID); e.Published != *p.IdentityKey {
				e.Published, changed = *p.IdentityKey, true
			}
		}
	}
	out.Links = kept
	if _, err := os.ReadFile(accountsFile(s.root)); err != nil && !os.IsNotExist(err) {
		out.Present = nil // 讀不到本機清單時，不能把別的連結當成已移除
	}
	if changed {
		cs.saveAccountLinks(s.root)
	}
	return out, digests
}

// publishLinks：連結的摘要或本機帳戶清單有變才送
func (s *syncer) publishLinks(ctx context.Context, conn *syncConn) error {
	s.h.mu.Lock()
	p, digests := s.buildLinks()
	s.h.mu.Unlock()
	present := strings.Join(p.Present, ",")
	cs := catOf(s)
	cs.mu.Lock()
	same := cs.sent != nil && cs.present == present && len(cs.sent) == len(digests)
	if same {
		for k, v := range digests {
			if cs.sent[k] != v {
				same = false
				break
			}
		}
	}
	cs.mu.Unlock()
	if same {
		return nil
	}
	var ack struct{}
	if err := s.callCtx(ctx, conn, syncproto.MLinksPublish, p, &ack); err != nil {
		if syncproto.ErrorCode(err) != "invalid" {
			return err
		}
		// 伺服器不收這一份：照樣記摘要，下次內容有變才再送，不每秒重送。
	}
	cs.mu.Lock()
	cs.sent, cs.present = digests, present
	cs.mu.Unlock()
	return nil
}

// ---- 收目錄 ----

// storeCatalog：記下整份目錄與指派（讀取迴圈裡呼叫，只拿 cs.mu）。回傳這次由 off 變 on 的邏輯帳戶
func (s *syncer) storeCatalog(c *syncproto.Catalog) []string {
	dev := s.deviceID()
	cs := catOf(s)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.catalog = c
	next := cs.assign
	listed := map[string]bool{}
	for _, a := range c.Assignments {
		next = syncproto.MergeAssign(next, a)
		listed[a.LogicalAccountID] = true
	}
	// 這台連著、卻不在指派清單裡的：伺服器已經沒有指派給這台（C# 的 FromProve：on 改 off）
	var turnedOn []string
	out := map[string]syncproto.UsageAssign{}
	for id, a := range next {
		if !listed[id] && a.On {
			a.On = false
		}
		if cs.accountLocked(id) == nil {
			continue
		}
		if old, ok := cs.assign[id]; a.On && (!ok || !old.On) {
			turnedOn = append(turnedOn, id)
		}
		out[id] = a
	}
	cs.assign = out
	_ = dev
	sort.Strings(turnedOn)
	return turnedOn
}

// applyCatalog：共享用量套用到不負責查詢的本機帳戶、剛被指派的帳戶馬上查一次、帳戶清單重送
func (s *syncer) applyCatalog(turnedOn []string) {
	h := s.h
	h.mu.Lock()
	defer h.mu.Unlock()
	dev := s.deviceID()
	cs := catOf(s)
	cs.mu.Lock()
	mapped := cs.mappedLocked(dev)
	shared := map[string]*syncproto.CatalogUsage{}
	if cs.catalog != nil {
		for _, a := range cs.catalog.Accounts {
			if a.Usage != nil && a.Usage.SourceDeviceID != dev {
				shared[a.LogicalAccountID] = a.Usage
			}
		}
	}
	cs.mu.Unlock()
	on := map[string]bool{}
	for _, id := range turnedOn {
		on[id] = true
	}
	for _, a := range h.accounts {
		logical := mapped[a.ID]
		if logical == "" {
			continue
		}
		if on[logical] {
			h.pollSoon(a, 0) // 改由這台負責：馬上查一次（其他台已經停了，不會一起查）
			continue
		}
		u := shared[logical]
		if u == nil || shouldPollUsage(h, a) {
			continue
		}
		snapshot := fromSharedUsage(&u.Usage)
		if !reflect.DeepEqual(a.rt.usage, snapshot) {
			h.storeUsage(a, snapshot)
		}
	}
	h.pushAccounts()
	s.pub.markState()
	h.kick()
}

// ---- 帳戶清單 ----

func rawJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// deviceCells：一個目錄帳戶的「電腦」矩陣（每台未撤銷的電腦一格；沒連結的是「尚未加入」）
func deviceCells(c *syncproto.Catalog, a *syncproto.CatalogAccount, dev string) []map[string]any {
	byDev := map[string]*syncproto.AccountLinkView{}
	for i := range a.Links {
		byDev[a.Links[i].DeviceID] = &a.Links[i]
	}
	cells := []map[string]any{}
	for _, d := range c.Devices {
		l := byDev[d.DeviceID]
		if l == nil {
			cells = append(cells, map[string]any{"deviceId": d.DeviceID, "deviceName": d.Name, "self": d.DeviceID == dev, "status": "absent",
				"statusText": "尚未加入", "email": nil, "plan": nil, "accessExpiresAt": nil, "loginExpiresAt": nil, "identityOk": true,
				"usagePoller": false, "online": d.Online, "checkedAt": nil})
			continue
		}
		text := ""
		if l.StatusText != nil {
			text = *l.StatusText
		}
		if !l.IdentityOK {
			text = "身分不符：這台登入的不是這個帳戶"
		}
		cells = append(cells, map[string]any{"deviceId": l.DeviceID, "deviceName": d.Name, "self": d.DeviceID == dev, "status": l.Status,
			"statusText": text, "email": l.Email, "plan": l.Plan, "accessExpiresAt": l.AccessExpiresAt, "loginExpiresAt": l.LoginExpiresAt,
			"identityOk": l.IdentityOK, "usagePoller": l.UsagePoller, "online": d.Online, "checkedAt": l.CheckedAt})
	}
	return cells
}

// otherSessions：別台（在線的）的對話數合計
func otherSessions(c *syncproto.Catalog, a *syncproto.CatalogAccount, dev string) Sessions {
	online := map[string]bool{}
	for _, d := range c.Devices {
		online[d.DeviceID] = d.Online
	}
	var s Sessions
	for _, l := range a.Links {
		if l.DeviceID == dev || !online[l.DeviceID] || l.Sessions == nil {
			continue
		}
		s.Open += l.Sessions.Open
		s.Running += l.Sessions.Running
		s.Waiting += l.Sessions.Waiting
		s.Background += l.Sessions.Background
		if l.Sessions.Programs != nil {
			s.Programs += *l.Sessions.Programs
		}
		if l.Sessions.Subagents != nil {
			s.Subagents += *l.Sessions.Subagents
		}
	}
	return s
}

// decorateAccountViews：配對後的帳戶清單（C# 的 SyncViewRules.Decorate、RemoteOnlyAccount；持有 h.mu）
func decorateAccountViews(h *Hub, views []AccountView) []AccountView {
	s := syncerOf(h)
	if s == nil {
		return views
	}
	dev := s.deviceID()
	if dev == "" {
		return views
	}
	cs := catOf(s)
	claimed := map[string]bool{}
	for _, a := range h.accounts {
		if e := cs.accountLinks(s.root)[a.ID]; e != nil && e.Claim != "" {
			claimed[e.Claim] = true
		}
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	f := false
	mapped := cs.mappedLocked(dev)
	here := map[string]bool{}
	for i := range views {
		v := &views[i]
		v.RemoteOnly = &f
		logical := mapped[v.ID]
		a := cs.accountLocked(logical)
		if a == nil {
			v.LogicalID, v.Devices, v.OtherSessions = json.RawMessage("null"), json.RawMessage("[]"), json.RawMessage("null")
			continue
		}
		here[logical] = true
		v.LogicalID = rawJSON(logical)
		v.Devices = rawJSON(deviceCells(cs.catalog, a, dev))
		v.OtherSessions = rawJSON(otherSessions(cs.catalog, a, dev))
	}
	if cs.catalog == nil {
		return views
	}
	t := true
	for i := range cs.catalog.Accounts {
		a := &cs.catalog.Accounts[i]
		if here[a.LogicalAccountID] || claimed[a.LogicalAccountID] || !syncproto.ProviderPublishable(a.Provider, catalogProv1) {
			continue
		}
		if _, ok := providerNames[a.Provider]; !ok {
			continue
		}
		v := AccountView{ID: a.LogicalAccountID, Provider: a.Provider, Label: a.Label, Color: a.Color, Email: a.ExpectedEmail, Plan: a.PlanHint,
			Status: "notLoggedIn", StatusText: "這台未登入", RemoteOnly: &t, LogicalID: rawJSON(a.LogicalAccountID),
			Devices: rawJSON(deviceCells(cs.catalog, a, dev)), OtherSessions: rawJSON(otherSessions(cs.catalog, a, dev))}
		if a.Usage != nil {
			v.Usage = sharedUsageView(fromSharedUsage(&a.Usage.Usage))
		}
		views = append(views, v)
	}
	return views
}

// sharedUsageView：共享用量快照 → 畫面（只在別台登入的帳戶沒有本機的走勢）
func sharedUsageView(s *usageSnapshot) *Usage {
	u := &Usage{Stale: s.Stale, Source: s.Source, Windows: []UsageWindow{}, Error: strPtr(s.Error), Credits: strPtr(s.Credits), Note: strPtr(s.Note),
		ResetCredits: s.ResetCredits}
	if s.FetchedAt > 0 {
		x := s.FetchedAt
		u.FetchedAt = &x
	}
	if s.ResetCreditExpiresAt > 0 {
		x := s.ResetCreditExpiresAt
		u.ResetCreditExpiresAt = &x
	}
	for _, w := range s.Windows {
		v := UsageWindow{Key: w.Key, Label: w.Label, Percent: w.Percent, Severity: usageSeverity(w.Percent, w.Locked), History: [][2]float64{}}
		if w.ResetsAt > 0 {
			r := w.ResetsAt
			v.ResetsAt = &r
		}
		u.Windows = append(u.Windows, v)
	}
	return u
}

// ---- 在這台登入 ----

// claimFailureText：C# 的 AccountIdentityRules.DescribeClaimFailure
var claimFailureText = map[string]string{
	"InvalidId":           "帳戶目錄的識別碼格式不對，無法在這台登入",
	"NotPaired":           "這台還沒配對，不能在這台登入目錄裡的帳戶",
	"NotInCatalog":        "帳戶目錄裡找不到這個帳戶（可能已被刪除），請稍後再試",
	"UnsupportedProvider": "Antigravity 一台電腦只有一個登入，不能從帳戶目錄在這台登入（請在那台的 agy 登入）",
	"AlreadyLinkedHere":   "這台已經登入這個帳戶了",
	"AlreadyClaimedHere":  "這台已經有一個本機帳戶要登入這個帳戶，請在那個帳戶上登入",
}

// checkCatalogClaim：「在這台登入」的檢查（C# 的 CheckCatalogClaim，順序照它）；通過回空字串與目錄帳戶的複本
func (h *Hub) checkCatalogClaim(logical string) (string, *syncproto.CatalogAccount) {
	if !syncproto.IsLogicalAccountID(logical) {
		return "InvalidId", nil
	}
	s := syncerOf(h)
	dev := ""
	if s != nil {
		dev = s.deviceID()
	}
	if dev == "" {
		return "NotPaired", nil
	}
	cs := catOf(s)
	entries := cs.accountLinks(s.root)
	cs.mu.Lock()
	a := cs.accountLocked(logical)
	var cp syncproto.CatalogAccount
	if a != nil {
		cp = *a
	}
	mapped := cs.mappedLocked(dev)
	cs.mu.Unlock()
	if a == nil {
		return "NotInCatalog", nil
	}
	if !syncproto.CanClaimProvider(cp.Provider) {
		return "UnsupportedProvider", nil
	}
	for _, l := range mapped {
		if l == logical {
			return "AlreadyLinkedHere", nil
		}
	}
	for _, x := range h.accounts {
		if e := entries[x.ID]; e != nil && e.Claim == logical && mapped[x.ID] == "" {
			return "AlreadyClaimedHere", nil
		}
	}
	return "", &cp
}

// claimCatalogAccount：accountAdd 帶 logicalAccountId（持有 h.mu）。失敗只提示發出的畫面，不改成一般新增
func (h *Hub) claimCatalogAccount(v *View, logical, label, color string) {
	code, a := h.checkCatalogClaim(logical)
	if code != "" {
		h.toastLevel(v, claimFailureText[code], "error")
		return
	}
	acct := h.createAccount(v, a.Provider, a.Label, a.Color, false)
	if acct == nil {
		return
	}
	s := syncerOf(h)
	cs := catOf(s)
	cs.linkEntry(s.root, acct.ID).Claim = logical
	cs.saveAccountLinks(s.root)
	h.startLogin(acct)
	s.pub.markState()
}

// ---- 共享用量的格式轉換（C# 的 UsageSyncRules.ToShared／FromShared）----

func clampText(s string, max int) *string {
	c := syncproto.CleanLabel(s, 1<<20)
	if c == "" {
		return nil
	}
	if r := []rune(c); len(r) > max {
		c = string(r[:max])
	}
	return &c
}

// toSharedUsage：本機快照 → 上傳格式（鍵跳脫、最多 8 個時間窗、數值夾在範圍內；鍵編不出來的時間窗略過）
func toSharedUsage(s *usageSnapshot, source string) syncproto.SharedUsage {
	out := syncproto.SharedUsage{FetchedAt: s.FetchedAt, Source: source, Windows: []syncproto.SharedUsageWindow{}, Stale: s.Stale,
		Credits: clampText(s.Credits, syncproto.MaxCatalogShortText), Note: clampText(s.Note, syncproto.MaxCatalogText),
		Error: clampText(s.Error, syncproto.MaxCatalogText)}
	seen := map[string]bool{}
	for _, w := range s.Windows {
		k := syncproto.UsageKeyEncode(w.Key)
		if k == "" || seen[k] || len(out.Windows) >= syncproto.MaxUsageWindows || math.IsNaN(w.Percent) || math.IsInf(w.Percent, 0) {
			continue
		}
		seen[k] = true
		p := w.Percent
		if p < 0 {
			p = 0
		}
		if p > syncproto.MaxUsagePercent {
			p = syncproto.MaxUsagePercent
		}
		sw := syncproto.SharedUsageWindow{Key: k, Label: syncproto.CleanLabel(w.Label, syncproto.MaxCatalogLabel), Percent: p, Locked: w.Locked}
		if sw.Label == "" {
			sw.Label = k
		}
		if w.ResetsAt > 0 {
			r := w.ResetsAt
			sw.ResetsAt = &r
		}
		out.Windows = append(out.Windows, sw)
	}
	if s.ResetCredits != nil {
		n := *s.ResetCredits
		if n < 0 {
			n = 0
		}
		if n > syncproto.MaxResetCredits {
			n = syncproto.MaxResetCredits
		}
		out.ResetCredits = &n
		if s.ResetCreditExpiresAt > 0 {
			x := s.ResetCreditExpiresAt
			out.ResetCreditExpiresAt = &x
		}
	}
	return out
}

// fromSharedUsage：別台查到的 → 本機快照（source 改成 shared，鍵還原）
func fromSharedUsage(u *syncproto.SharedUsage) *usageSnapshot {
	keys := make([]string, len(u.Windows))
	for i, w := range u.Windows {
		keys[i] = w.Key
	}
	dec := syncproto.UsageKeyDecodeAll(keys)
	s := &usageSnapshot{FetchedAt: u.FetchedAt, Source: syncproto.UsageSourceShared, Windows: []usageWindow{}, Stale: u.Stale, ResetCredits: u.ResetCredits}
	if u.Credits != nil {
		s.Credits = *u.Credits
	}
	if u.Note != nil {
		s.Note = *u.Note
	}
	if u.Error != nil {
		s.Error = *u.Error
	}
	if u.ResetCreditExpiresAt != nil {
		s.ResetCreditExpiresAt = *u.ResetCreditExpiresAt
	}
	for i, w := range u.Windows {
		x := usageWindow{Key: dec[i], Label: w.Label, Percent: w.Percent, Locked: w.Locked}
		if w.ResetsAt != nil {
			x.ResetsAt = *w.ResetsAt
		}
		s.Windows = append(s.Windows, x)
	}
	return s
}
