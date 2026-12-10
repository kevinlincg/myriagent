package hubserver

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"path/filepath"
	"strings"
	"testing"
)

func laTestGateway(t *testing.T) *gateway {
	t.Helper()
	st, err := openStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.db.Close() })
	return &gateway{s: &Server{st: st}, devices: map[string]*devState{}, convs: map[string]*convState{}, browsers: map[*browserConn]struct{}{}, kick: make(chan struct{}, 1)}
}
func laTestLink(local, key string) syncproto.LinkUpsert {
	return syncproto.LinkUpsert{LocalAccountID: local, Provider: "Claude", ConfigKind: syncproto.ConfigKindIsolated, IdentityKey: &key, Status: "ready", Label: "測試", Color: "#888888"}
}
func TestCatalogMatchingClaimsAndPersistence(t *testing.T) {
	g := laTestGateway(t)
	cs := g.cat()
	d1, d2 := syncproto.NewDeviceID(), syncproto.NewDeviceID()
	p := laTestLink("a_first", "claude:org:me@example.com")
	if why := syncproto.ValidateLink(&p); why != "" {
		t.Fatal(why)
	}
	if err := g.linkUpsert(cs, d1, &p, 1000); err != nil {
		t.Fatal(err)
	}
	id := cs.linkOf(d1, p.LocalAccountID).logical
	if id != syncproto.LogicalAccountID(d1, p.LocalAccountID) {
		t.Fatal("既有 id 改變")
	}
	q := laTestLink("a_second", *p.IdentityKey)
	if err := g.linkUpsert(cs, d2, &q, 1001); err != nil {
		t.Fatal(err)
	}
	if len(cs.accounts) != 1 || cs.linkOf(d2, q.LocalAccountID).logical != id {
		t.Fatal("同身分未合併")
	}
	// 既有連結優先於衝突的宣告（不能靠新宣告把已連好的帳戶換掉）。
	other := laTestLink("a_other", "claude:org:other@example.com")
	otherDev := syncproto.NewDeviceID()
	if err := g.linkUpsert(cs, otherDev, &other, 1001); err != nil {
		t.Fatal(err)
	}
	otherID := cs.linkOf(otherDev, other.LocalAccountID).logical
	p.LogicalAccountID = &otherID
	if err := g.linkUpsert(cs, d1, &p, 1002); err != nil {
		t.Fatal(err)
	}
	if cs.linkOf(d1, p.LocalAccountID).logical != id {
		t.Fatal("宣告覆蓋既有連結")
	}
	// 未登入先宣告，然後登入不同信箱：連結保留，身分標成不符。
	d3 := syncproto.NewDeviceID()
	claim := q
	claim.LocalAccountID = "a_claim"
	claim.IdentityKey = nil
	claim.LogicalAccountID = &id
	claim.Status = "notLoggedIn"
	if err := g.linkUpsert(cs, d3, &claim, 1002); err != nil {
		t.Fatal(err)
	}
	if l := cs.linkOf(d3, claim.LocalAccountID); l == nil || !l.identityOK {
		t.Fatal("宣告失敗")
	}
	wrong := "claude:org:wrong@example.com"
	claim.IdentityKey = &wrong
	claim.Status = "ready"
	if err := g.linkUpsert(cs, d3, &claim, 1003); err != nil {
		t.Fatal(err)
	}
	if l := cs.linkOf(d3, claim.LocalAccountID); l.logical != id || l.identityOK {
		t.Fatal("身分不符未保留")
	}
	// 同一台不能用第二個宣告覆蓋原本那格。
	claim.LocalAccountID = "a_duplicate"
	if err := g.linkUpsert(cs, d3, &claim, 1004); err != nil {
		t.Fatal(err)
	}
	if cs.linkOf(d3, "a_claim") == nil || cs.linkOf(d3, "a_duplicate") != nil {
		t.Fatal("重複宣告搶走連結")
	}
	// 重開從 SQLite 還原，對應與身分不符都必須保留。
	catalogs.Delete(g)
	loaded := g.cat()
	if loaded.linkOf(d3, "a_claim").identityOK || loaded.linkOf(d1, p.LocalAccountID).logical != id {
		t.Fatal("未持久化")
	}
	wire, _ := json.Marshal(g.catalogFor(d1))
	for _, s := range []string{"access_token", "refresh_token", "Bearer ", "credentials"} {
		if strings.Contains(string(wire), s) {
			t.Fatal("敏感欄位", s)
		}
	}
}

func TestCatalogPollElectionAndTakeover(t *testing.T) {
	now := int64(1_000_000)
	a := pollerCandidate{deviceID: "a", status: "ready", identityOK: true, online: true, lastBeat: now}
	b := a
	b.deviceID = "b"
	if got := chooseUsagePoller([]pollerCandidate{b, a}, "", "Claude", now); got != "a" {
		t.Fatal(got)
	}
	if got := chooseUsagePoller([]pollerCandidate{b, a}, "b", "Claude", now); got != "b" {
		t.Fatal("沒有沿用現任", got)
	}
	b.online = false
	if got := chooseUsagePoller([]pollerCandidate{b, a}, "b", "Claude", now); got != "a" {
		t.Fatal("離線未接手", got)
	}
	a.identityOK = false
	if got := chooseUsagePoller([]pollerCandidate{b, a}, "", "Claude", now); got != "" {
		t.Fatal("身分不符仍查詢", got)
	}
	a.identityOK = true
	a.lastBeat = now - syncproto.UsageHeartbeatMs - 1
	if got := chooseUsagePoller([]pollerCandidate{a}, "a", "Claude", now); got != "" {
		t.Fatal("逾時仍查詢", got)
	}
}

func TestCatalogUsageTermsAndRateLimit(t *testing.T) {
	g := laTestGateway(t)
	cs := g.cat()
	d1, d2 := syncproto.NewDeviceID(), syncproto.NewDeviceID()
	g.devices[d1] = &devState{row: deviceRow{ID: d1}, conn: &deviceConn{}}
	g.devices[d2] = &devState{row: deviceRow{ID: d2}, conn: &deviceConn{}}
	p := laTestLink("a_first", "claude:org:me@example.com")
	if err := g.linkUpsert(cs, d1, &p, 1000); err != nil {
		t.Fatal(err)
	}
	id := cs.linkOf(d1, p.LocalAccountID).logical
	p.LocalAccountID = "a_second"
	if err := g.linkUpsert(cs, d2, &p, 1000); err != nil {
		t.Fatal(err)
	}
	cs.beats[d1] = 1000
	cs.beats[d2] = 1000
	g.reassessUsage(1000)
	elected := cs.pollers[id].device
	other := d1
	if other == elected {
		other = d2
	}
	term := cs.pollers[id].term
	u := syncproto.UsagePublish{LogicalAccountID: id, Term: &term, Usage: syncproto.SharedUsage{FetchedAt: 900, Source: "api", Windows: []syncproto.SharedUsageWindow{{Key: "five_hour", Label: "五小時", Percent: 42}}}}
	if ok, err := g.publishUsage(elected, &u, 1001); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := g.publishUsage(other, &u, 1002); err != nil || ok {
		t.Fatal("未指派者上傳被接受", ok, err)
	}
	g.devices[elected].conn = nil
	delete(cs.beats, elected)
	g.reassessUsage(1003)
	if cs.pollers[id].device != other || cs.pollers[id].term <= term {
		t.Fatal("未換指派或 term")
	}
	if ok, err := g.publishUsage(elected, &u, 1004); err != nil || ok {
		t.Fatal("舊 term 被接受", ok, err)
	}
	u.Term = nil
	u.Usage.Source = "session"
	if ok, err := g.publishUsage(other, &u, 1005); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := g.publishUsage(other, &u, 1006); err != nil || ok {
		t.Fatal("session 超頻被接受", ok, err)
	}
	if ok, err := g.publishUsage(other, &u, 1005+syncproto.UsageSessionMinMs); err != nil || !ok {
		t.Fatal("間隔已到仍拒絕", ok, err)
	}
}

func TestCatalogLegacyViewDropsCredentialFields(t *testing.T) {
	const marker = "private-credential-must-never-cross-sync"
	a := map[string]any{"id": "a_old", "provider": "Claude", "label": "舊帳戶", "credentials": marker, "accessToken": marker,
		"usage":    map[string]any{"fetchedAt": 1, "source": "api", "accessToken": marker, "windows": []any{map[string]any{"key": "five_hour", "percent": 42, "refreshToken": marker}}},
		"sessions": map[string]any{"running": 1, "credentials": marker}}
	b, _ := json.Marshal(legacyAccountView(a))
	if strings.Contains(string(b), marker) || strings.Contains(string(b), "accessToken") || strings.Contains(string(b), "refreshToken") {
		t.Fatal(string(b))
	}
	if !strings.Contains(string(b), `"percent":42`) || !strings.Contains(string(b), `"running":1`) {
		t.Fatal("合法欄位被丟掉", string(b))
	}
}
