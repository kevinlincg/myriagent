package hubserver

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"strings"
	"testing"
	"time"
)

func TestTalliesPersistenceFilteringAndFanout(t *testing.T) {
	l := startHub(t)
	g := l.gw
	now := time.Now()
	a, b := "d_0000000000000000000000000A", "d_0000000000000000000000000B"
	logical := syncproto.LogicalAccountID(a, "acct")
	g.mu.Lock()
	defer g.mu.Unlock()
	ca := peerConn(a, syncproto.FeatureTokensOthers, syncproto.FeatureSchedules)
	ca.out = make(chan deviceOut, 8)
	cb := peerConn(b, syncproto.FeatureTokensOthers, syncproto.FeatureSchedules)
	cb.out = make(chan deviceOut, 8)
	g.devices[a] = &devState{conn: ca, accounts: []map[string]any{{"id": "acct"}}}
	g.devices[b] = &devState{conn: cb}
	defer delete(g.devices, a)
	defer delete(g.devices, b)
	rows := []syncproto.TokenRow{{LogicalAccountID: logical, Day: syncproto.TokenDay(now), Input: 10, Cached: 2, Output: 3}}
	if e := g.storeTokens(a, syncproto.TokensPublish{Full: true, Rows: rows}, now); e != nil {
		t.Fatal(e)
	}
	rows[0].Input = 7
	if e := g.storeTokens(b, syncproto.TokensPublish{Full: true, Rows: rows}, now); e != nil {
		t.Fatal(e)
	}
	if got := g.readTokenRows(now); len(got) != 2 {
		t.Fatalf("存入後讀回 %v", got)
	}
	board := talliesOf(g)
	board.targets[ca] = &tallyTarget{at: now}
	board.targets[cb] = &tallyTarget{at: now}
	board.dirty = true
	g.tickTallies(now.Add(4 * time.Second))
	if len(ca.out) != 0 || len(cb.out) != 0 {
		t.Fatal("Prove 不到 5 秒不該下傳")
	}
	g.tickTallies(now.Add(6 * time.Second))
	var tally syncproto.TokensUpdate
	for len(ca.out) > 0 {
		m := <-ca.out
		if m.method == syncproto.MTokensUpdate {
			tally = m.data.(syncproto.TokensUpdate)
		}
	}
	if len(tally.Rows) != 1 || tally.Rows[0].Input != 7 {
		t.Fatalf("A 應只收到 B 的 7：%v", tally)
	}
	for len(cb.out) > 0 {
		<-cb.out
	}
	g.tickTallies(now.Add(7 * time.Second))
	if len(cb.out) != 0 {
		t.Fatal("不到最短間隔不可重送")
	}
	if e := g.storeTokens(a, syncproto.TokensPublish{Full: true, Rows: []syncproto.TokenRow{}}, now); e != nil {
		t.Fatal(e)
	}
	if got := g.readTokenRows(now); len(got) != 1 || got[0].DeviceID != b {
		t.Fatalf("full 沒有刪舊格：%v", got)
	}
	g.devices[b].row.RevokedAt = 1
	if got := g.readTokenRows(now); len(got) != 0 {
		t.Fatal("撤銷的電腦仍計入")
	}
}
func TestTallyCallsValidateAndSchedulesPersist(t *testing.T) {
	l := startHub(t)
	g := l.gw
	id := "d_0000000000000000000000000A"
	c := peerConn(id)
	empty := []byte(`{"full":true,"rows":[]}`)
	if _, e := deviceCalls[syncproto.MTokensPublish](g, c, empty); e == nil {
		t.Fatal("未協商 tok1 不可上傳")
	}
	c.hello.Features = []string{syncproto.FeatureTokens, syncproto.FeatureSchedules}
	bad := []byte(`{"full":true,"rows":[{"logicalAccountId":"bad","day":"2026-02-30","input":0,"cached":0,"output":0}]}`)
	if _, e := deviceCalls[syncproto.MTokensPublish](g, c, bad); e == nil {
		t.Fatal("不合格格不可存")
	}
	snapshot := map[string]any{"entries": []any{}, "timed": []any{}, "machine": "測試機"}
	raw, _ := json.Marshal(syncproto.SchedulesPublish{Snapshot: snapshot})
	g.mu.Lock()
	g.devices[id] = &devState{}
	g.mu.Unlock()
	defer func() { g.mu.Lock(); delete(g.devices, id); g.mu.Unlock() }()
	if _, e := deviceCalls[syncproto.MSchedulesPublish](g, c, raw); e != nil {
		t.Fatal(e)
	}
	g.mu.Lock()
	got := g.readScheduleRows()
	g.mu.Unlock()
	if len(got) != 1 || got[0].Snapshot["machine"] != "測試機" {
		t.Fatalf("摘要未存：%v", got)
	}
	// 直接從同一個 DB 新 reader 讀，確認不是只留在 fanout 記憶體。
	var stored string
	if e := g.s.st.db.QueryRow(`SELECT snapshot FROM device_schedules WHERE device_id=?`, id).Scan(&stored); e != nil || !strings.Contains(stored, "測試機") {
		t.Fatalf("摘要未持久化：%s %v", stored, e)
	}
}
