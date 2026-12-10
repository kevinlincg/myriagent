package agent

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func catalogWait(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("等不到：", what)
}

func catalogFakeIdentity(h *Hub) *Account {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.accounts[0]
	a.status = "ready"
	a.email = "me@example.com"
	return a
}
func catalogSetOrg(s *syncer, a *Account) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	e := catOf(s).linkEntry(s.root, a.ID)
	e.OrgID = "org"
	e.OrgEmail = a.email
}
func catalogAssignment(s *syncer) (string, bool, bool) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	cs := catOf(s)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.catalog == nil || len(cs.catalog.Accounts) != 1 {
		return "", false, false
	}
	a := cs.catalog.Accounts[0]
	return a.LogicalAccountID, cs.assign[a.LogicalAccountID].On, len(a.Links) == 2
}

func TestCatalogTwoAgentsSharedUsageAndOfflineTakeover(t *testing.T) {
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	o := newOwner(t, l)
	loginOwner(t, o)
	h1, v1 := newTestHub(t)
	a1 := catalogFakeIdentity(h1)
	s1 := pairAgent(t, l, o, h1, v1)
	defer s1.stopConnection()
	catalogSetOrg(s1, a1)
	h2, v2 := newTestHub(t)
	a2 := catalogFakeIdentity(h2)
	s2 := pairAgent(t, l, o, h2, v2)
	defer s2.stopConnection()
	catalogSetOrg(s2, a2)
	catalogWait(t, "同身分兩台合成一個邏輯帳戶且只指派一台", func() bool {
		id, on, both := catalogAssignment(s1)
		id2, on2, both2 := catalogAssignment(s2)
		return id != "" && id == id2 && both && both2 && on != on2
	})
	_, first, _ := catalogAssignment(s1)
	leader, follower, leadAcct, followAcct := s1, s2, a1, a2
	if !first {
		leader, follower, leadAcct, followAcct = s2, s1, a2, a1
	}
	leader.h.mu.Lock()
	if !shouldPollUsage(leader.h, leadAcct) {
		t.Fatal("查詢者被擋")
	}
	snap := &usageSnapshot{FetchedAt: 1234567, Source: "api", Windows: []usageWindow{{Key: "five_hour", Label: "五小時", Percent: 42}}}
	leader.h.storeUsage(leadAcct, snap)
	leader.h.mu.Unlock()
	catalogWait(t, "另一台重用共享用量", func() bool {
		follower.h.mu.Lock()
		defer follower.h.mu.Unlock()
		return !shouldPollUsage(follower.h, followAcct) && followAcct.rt.usage != nil && followAcct.rt.usage.Source == "shared" && followAcct.rt.usage.Windows[0].Percent == 42
	})
	// 伺服器的順序才是依據：另一台時鐘較慢的新快照也要取代舊快照。
	leader.h.mu.Lock()
	next := *snap
	next.FetchedAt = 1234500
	next.Windows = []usageWindow{{Key: "five_hour", Label: "五小時", Percent: 43}}
	leader.h.storeUsage(leadAcct, &next)
	leader.h.mu.Unlock()
	catalogWait(t, "時鐘較慢的新快照", func() bool {
		follower.h.mu.Lock()
		defer follower.h.mu.Unlock()
		return followAcct.rt.usage != nil && followAcct.rt.usage.Windows[0].Percent == 43
	})
	cs := catOf(follower)
	cs.mu.Lock()
	wire, _ := json.Marshal(cs.catalog)
	cs.mu.Unlock()
	for _, secret := range []string{"access_token", "refresh_token", "Bearer ", "credentials"} {
		if strings.Contains(string(wire), secret) {
			t.Fatal("敏感欄位", secret)
		}
	}
	leader.stopConnection()
	catalogWait(t, "查詢者斷線後另一台接手", func() bool { _, on, _ := catalogAssignment(follower); return on })
	follower.h.mu.Lock()
	can := shouldPollUsage(follower.h, followAcct)
	follower.h.mu.Unlock()
	if !can {
		t.Fatal("接手後仍未能查用量")
	}
}

func TestCatalogUsageGateAndClaimGuard(t *testing.T) {
	h, _ := newTestHub(t)
	a := catalogFakeIdentity(h)
	s := &syncer{h: h, root: h.root, cfg: &syncConfig{DeviceID: syncproto.NewDeviceID()}, state: "online"}
	syncers.Store(h, s)
	t.Cleanup(func() { syncers.Delete(h) })
	id := syncproto.NewLogicalAccountID()
	c := &syncproto.Catalog{Accounts: []syncproto.CatalogAccount{{LogicalAccountID: id, Provider: "Claude", IdentityKey: "claude:org:me@example.com", Links: []syncproto.AccountLinkView{{DeviceID: s.deviceID(), LocalAccountID: a.ID, Status: "ready", IdentityOK: true}}}}, Assignments: []syncproto.UsageAssign{{LogicalAccountID: id, Term: 1, On: false}}}
	cs := catOf(s)
	cs.online = true
	s.storeCatalog(c)
	h.mu.Lock()
	defer h.mu.Unlock()
	if shouldPollUsage(h, a) {
		t.Fatal("未被指派仍查詢")
	}
	cs.mu.Lock()
	cs.online = false
	cs.disconnectedAt = nowMs()
	cs.mu.Unlock()
	if shouldPollUsage(h, a) {
		t.Fatal("剛斷線就查詢")
	}
	cs.mu.Lock()
	cs.disconnectedAt = nowMs() - syncproto.UsageOfflineTakeover
	cs.mu.Unlock()
	if !shouldPollUsage(h, a) {
		t.Fatal("五分鐘後仍不查詢")
	}
	// 先有連結：不可再宣告同一個邏輯帳戶。
	if code, _ := h.checkCatalogClaim(id); code != "AlreadyLinkedHere" {
		t.Fatal(code)
	}
	cs.mu.Lock()
	cs.catalog.Accounts[0].Links = nil
	cs.mu.Unlock()
	cs.linkEntry(h.root, a.ID).Claim = id
	if code, _ := h.checkCatalogClaim(id); code != "AlreadyClaimedHere" {
		t.Fatal(code)
	}
}

func TestCatalogLoginEmailAndUsageConversion(t *testing.T) {
	for _, s := range []string{"me+tag@example.com", "me_first@example.com"} {
		if args := catalogClaudeLoginArgs(s); len(args) != 5 || args[4] != s {
			t.Fatal(s, args)
		}
	}
	for _, s := range []string{"", "-flag@example.com", "a@b@c", "a;cmd@example.com", "a@example.com\n", "中文@example.com"} {
		if args := catalogClaudeLoginArgs(s); len(args) != 3 {
			t.Fatal(s, args)
		}
	}
	u := toSharedUsage(&usageSnapshot{FetchedAt: 1, Windows: []usageWindow{{Key: "nan", Label: "略過", Percent: math.NaN()}, {Key: "large", Label: "", Percent: 2000}, {Key: "negative", Label: "小於零", Percent: -1}}}, "api")
	if len(u.Windows) != 2 || u.Windows[0].Percent != 1000 || u.Windows[0].Label != "large" || u.Windows[1].Percent != 0 {
		t.Fatalf("%+v", u)
	}
	if got := claudeAuthOrgID(`{"loggedIn":true,"orgId":"org-one"}`); got != "org-one" {
		t.Fatal(got)
	}
	if got := claudeAuthOrgID(`{"loggedIn":true,"orgId":"bad org"}`); got != "" {
		t.Fatal(got)
	}
}

func TestCatalogPayloadHasNoCredentials(t *testing.T) {
	h, _ := newTestHub(t)
	a := catalogFakeIdentity(h)
	h.mu.Lock()
	defer h.mu.Unlock()
	a.IsSystemDefault = false
	a.ConfigDir = t.TempDir()
	const marker = "private-credential-must-never-cross-sync"
	if err := os.WriteFile(filepath.Join(a.ConfigDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"`+marker+`","refreshToken":"`+marker+`"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.ConfigDir, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"me@example.com","organizationUuid":"hint-org"},"accessToken":"`+marker+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := &syncer{h: h, root: h.root, cfg: &syncConfig{DeviceID: syncproto.NewDeviceID()}}
	cs := catOf(s)
	e := cs.linkEntry(s.root, a.ID)
	e.OrgID = "org"
	e.OrgEmail = a.email
	payload, _ := s.buildLinks()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Links) != 1 {
		t.Fatalf("沒有實際的發布內容：%s", b)
	}
	for _, secret := range []string{marker, "accessToken", "refreshToken", ".credentials.json", a.ConfigDir} {
		if strings.Contains(string(b), secret) {
			t.Fatal("敏感內容外洩", secret)
		}
	}
	// orgHint 只能協助判別宣告的組織不符，不能拿來建立確定身分。
	if hint := claudeOrgHint(a, ""); hint != "hint-org" {
		t.Fatal(hint)
	}
	if got := identityKeyOf(a, nil, "claude:other-org:me@example.com"); got != "claude:me@example.com" {
		t.Fatal(got)
	}
}
