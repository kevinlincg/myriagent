package hubserver

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// token 計數與排程摘要都是可取代的顯示資料：SQLite 留最後一份，不進事件與稽核。
type tallyTarget struct {
	at                time.Time
	tokens, schedules string
}
type tallyBoard struct {
	targets                         map[*deviceConn]*tallyTarget
	dirty                           bool
	last, checked                   time.Time
	browserTokens, browserSchedules string
}

var tallyBoards sync.Map

func talliesOf(g *gateway) *tallyBoard {
	v, _ := tallyBoards.LoadOrStore(g, &tallyBoard{targets: map[*deviceConn]*tallyTarget{}, dirty: true})
	return v.(*tallyBoard)
}
func init() {
	syncproto.RegisterFeature(syncproto.FeatureTokens)
	syncproto.RegisterFeature(syncproto.FeatureTokensOthers)
	registerSchema(`CREATE TABLE IF NOT EXISTS token_tallies(device_id TEXT NOT NULL,logical_account_id TEXT NOT NULL,day TEXT NOT NULL,input INTEGER NOT NULL,cached INTEGER NOT NULL,output INTEGER NOT NULL,PRIMARY KEY(device_id,logical_account_id,day))`)
	registerDeviceCall(syncproto.MTokensPublish, func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		var p syncproto.TokensPublish
		if !connAllows(c, syncproto.FeatureTokens) || json.Unmarshal(data, &p) != nil || syncproto.CheckTokenRows(p.Rows) != nil {
			return nil, syncproto.CodeError("invalid")
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if err := g.storeTokens(c.id, p, time.Now()); err != nil {
			return nil, syncproto.CodeError("unavailable")
		}
		talliesOf(g).dirty = true
		return struct{}{}, nil
	})
	registerBrowserInit("tokens", func(g *gateway, bc *browserConn) any { return g.browserTokens(time.Now()) })
	registerProvenHook(func(g *gateway, c *deviceConn) { talliesOf(g).targets[c] = &tallyTarget{at: time.Now()} })
	registerGoneHook(func(g *gateway, c *deviceConn) { delete(talliesOf(g).targets, c); talliesOf(g).dirty = true })
	registerGatewayTick(func(g *gateway, now time.Time) { g.tickTallies(now) })
}
func (g *gateway) storeTokens(device string, p syncproto.TokensPublish, now time.Time) error {
	tx, e := g.s.st.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if p.Full {
		if _, e = tx.Exec(`DELETE FROM token_tallies WHERE device_id=?`, device); e != nil {
			return e
		}
	}
	for _, r := range p.Rows {
		if _, e = tx.Exec(`INSERT OR REPLACE INTO token_tallies(device_id,logical_account_id,day,input,cached,output) VALUES(?,?,?,?,?,?)`, device, r.LogicalAccountID, r.Day, r.Input, r.Cached, r.Output); e != nil {
			return e
		}
	}
	if _, e = tx.Exec(`DELETE FROM token_tallies WHERE day<?`, syncproto.TokenDay(now.AddDate(0, 0, -29))); e != nil {
		return e
	}
	return tx.Commit()
}
func (g *gateway) readTokenRows(now time.Time) []syncproto.DeviceTokenRow {
	rows, e := g.s.st.db.Query(`SELECT device_id,logical_account_id,day,input,cached,output FROM token_tallies WHERE day>=?`, syncproto.TokenDay(now.AddDate(0, 0, -29)))
	if e != nil {
		return nil
	}
	out := []syncproto.DeviceTokenRow{}
	for rows.Next() {
		var d syncproto.DeviceTokenRow
		if rows.Scan(&d.DeviceID, &d.Row.LogicalAccountID, &d.Row.Day, &d.Row.Input, &d.Row.Cached, &d.Row.Output) == nil {
			out = append(out, d)
		}
	}
	rows.Close()
	// 目錄已刪的帳戶、已撤銷的電腦不再顯示；目錄由 LA 擴充，這裡只讀共同的帳戶檢視。
	valid := map[string]bool{}
	for _, a := range g.accountViews() {
		id, _ := a["logicalId"].(string)
		valid[id] = true
	}
	kept := []syncproto.DeviceTokenRow{}
	for _, d := range out {
		if dev := g.devices[d.DeviceID]; dev != nil && dev.row.RevokedAt == 0 && valid[d.Row.LogicalAccountID] {
			kept = append(kept, d)
		}
	}
	return kept
}
func (g *gateway) browserTokens(now time.Time) map[string]any {
	rows := g.readTokenRows(now)
	flat := make([]syncproto.TokenRow, 0, len(rows))
	for _, d := range rows {
		flat = append(flat, d.Row)
	}
	return syncproto.TokensView(flat, now)
}
func (g *gateway) tickTallies(now time.Time) {
	b := talliesOf(g)
	if !b.last.IsZero() && now.Sub(b.last) < syncproto.TallyFanoutInterval {
		return
	}
	pending := false
	for c, t := range b.targets {
		if d := g.devices[c.id]; d == nil || d.conn != c {
			delete(b.targets, c)
			continue
		}
		if now.Sub(t.at) >= syncproto.TallyFirstSendDelay && (t.tokens == "" || t.schedules == "") {
			pending = true
		}
	}
	if !b.dirty && !pending && !b.checked.IsZero() && now.Sub(b.checked) < syncproto.TokenRecheckInterval {
		return
	}
	b.last, b.checked, b.dirty = now, now, false
	rows := g.readTokenRows(now)
	schedules := g.readScheduleRows()
	for c, t := range b.targets {
		if now.Sub(t.at) < syncproto.TallyFirstSendDelay {
			continue
		}
		if connAllows(c, syncproto.FeatureTokensOthers) {
			u := syncproto.TokensUpdate{Rows: syncproto.AggregateTokens(rows, c.id)}
			raw, _ := json.Marshal(u)
			if string(raw) != t.tokens {
				c.enqueue(syncproto.MTokensUpdate, u)
				t.tokens = string(raw)
			}
		} else {
			t.tokens = "unsupported"
		}
		if connAllows(c, syncproto.FeatureSchedules) {
			u := syncproto.SchedulesUpdate{Devices: syncproto.OtherSchedules(schedules, c.id)}
			raw, _ := json.Marshal(u)
			if string(raw) != t.schedules {
				c.enqueue(syncproto.MSchedulesUpdate, u)
				t.schedules = string(raw)
			}
		} else {
			t.schedules = "unsupported"
		}
	}
	flat := make([]syncproto.TokenRow, 0, len(rows))
	for _, d := range rows {
		flat = append(flat, d.Row)
	}
	tokens := syncproto.TokensView(flat, now)
	raw, _ := json.Marshal(tokens)
	if string(raw) != b.browserTokens {
		g.broadcast(map[string]any{"type": "tokens", "tokens": tokens})
		b.browserTokens = string(raw)
	}
	sv := scheduleBrowserPayload(schedules)
	raw, _ = json.Marshal(sv)
	if string(raw) != b.browserSchedules {
		g.broadcast(map[string]any{"type": "schedules", "schedules": sv})
		b.browserSchedules = string(raw)
	}
}
