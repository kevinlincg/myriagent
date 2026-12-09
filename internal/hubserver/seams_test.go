package hubserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 每個擴充點各一個測試：登記的處理函式真的會被呼叫。測試結束把登記表還原。

func TestRegisterBrowserCmdDispatched(t *testing.T) {
	saved := browserCmds
	browserCmds = map[string]func(*gateway, *browserConn, string, map[string]any) cmdResult{}
	t.Cleanup(func() { browserCmds = saved })
	var called atomic.Int32
	registerBrowserCmd("w2TestCmd", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		called.Add(1)
		return cmdResult{Accepted: true}
	})
	l := startHub(t)
	c := newClient(t, l)
	c.loginChanged()
	ws, _, err := c.dialBrowser()
	if err != nil {
		t.Fatal(err)
	}
	p := syncproto.NewPeer(ws, nil)
	go func() { _ = p.Run(context.Background()) }()
	t.Cleanup(func() { p.Close(1000, "") })
	var res cmdResult
	if err := p.Call(context.Background(), "Cmd", map[string]any{"commandId": syncproto.NewULID(time.Now()), "cmd": map[string]any{"cmd": "ready"}}, &res); err != nil || !res.Accepted {
		t.Fatalf("ready：%v %+v", err, res)
	}
	res = cmdResult{}
	if err := p.Call(context.Background(), "Cmd", map[string]any{"commandId": syncproto.NewULID(time.Now()), "cmd": map[string]any{"cmd": "w2TestCmd"}}, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || called.Load() != 1 {
		t.Fatalf("登記的瀏覽器指令沒被呼叫：%+v 次數 %d", res, called.Load())
	}
}

func TestRegisterDeviceCallProvenAndGoneHooksAndTick(t *testing.T) {
	sc, sp, sg, st := deviceCalls, provenHooks, goneHooks, gatewayTicks
	deviceCalls = map[string]func(*gateway, *deviceConn, json.RawMessage) (any, error){}
	provenHooks, goneHooks, gatewayTicks = nil, nil, nil
	t.Cleanup(func() { deviceCalls, provenHooks, goneHooks, gatewayTicks = sc, sp, sg, st })
	var proven, gone, ticks atomic.Int32
	registerDeviceCall("W2Test", func(g *gateway, c *deviceConn, data json.RawMessage) (any, error) {
		return map[string]any{"echo": string(data), "dev": c.id}, nil
	})
	registerProvenHook(func(g *gateway, c *deviceConn) { proven.Add(1) })
	registerGoneHook(func(g *gateway, c *deviceConn) { gone.Add(1) })
	registerGatewayTick(func(g *gateway, now time.Time) { ticks.Add(1) })

	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	dev, token, key := pairDevice(t, l, owner)
	p, observed := deviceDial(t, l, token)
	// Prove 之前登記的 call 也要擋
	if err := p.Call(context.Background(), "W2Test", struct{}{}, nil); syncproto.ErrorCode(err) != "not_proven" {
		t.Fatalf("交握前要 not_proven：%v", err)
	}
	hr, nd, err := hello(t, p, dev, observed)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Call(context.Background(), syncproto.MProve, syncproto.ProveRequest{DeviceSig: syncproto.Sign(key, syncproto.DeviceHelloPayload(dev, hr.NonceS, nd, observed))}, nil); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := p.Call(context.Background(), "W2Test", map[string]any{"a": 1}, &out); err != nil || out["dev"] != dev {
		t.Fatalf("登記的 call 沒被呼叫：%v %v", err, out)
	}
	if proven.Load() != 1 {
		t.Fatalf("proven hook 次數 %d", proven.Load())
	}
	deadline := time.Now().Add(4 * time.Second)
	for ticks.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if ticks.Load() == 0 {
		t.Fatal("gateway tick 沒被呼叫")
	}
	p.Close(1000, "bye")
	for gone.Load() == 0 && time.Now().Before(deadline.Add(4*time.Second)) {
		time.Sleep(50 * time.Millisecond)
	}
	if gone.Load() != 1 {
		t.Fatalf("gone hook 次數 %d", gone.Load())
	}
}

func TestRegisterRoute(t *testing.T) {
	saved := routes
	routes = nil
	t.Cleanup(func() { routes = saved })
	registerRoute("GET /api/v1/w2test", func(s *Server) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{"hello": "w2"}) }
	})
	l := startHub(t)
	c := newClient(t, l)
	if st, m := c.get("/api/v1/w2test"); st != 200 || m["hello"] != "w2" {
		t.Fatalf("登記的路由沒生效：%d %v", st, m)
	}
}

func TestRegisterBrowserInitAndOutputRewriter(t *testing.T) {
	si, sr := browserInits, outputRewriters
	browserInits = map[string]func(*gateway, *browserConn) any{}
	outputRewriters = map[string]func(*gateway, string, map[string]any) (map[string]any, bool){}
	t.Cleanup(func() { browserInits, outputRewriters = si, sr })
	registerBrowserInit("w2Field", func(g *gateway, bc *browserConn) any { return "從登記來的" })
	registerOutputRewriter("w2cmd", func(g *gateway, dev string, msg map[string]any) (map[string]any, bool) {
		if msg["drop"] == true {
			return nil, false
		}
		msg["rewritten"] = dev
		return msg, true
	})
	syncproto.RegisterOutputs("w2cmd", "w2out")
	l := startHub(t)
	g := l.gw
	bc := &browserConn{g: g, out: make(chan []byte, 8), open: map[string]bool{}, visibleList: map[string]bool{}, toastAt: map[string]time.Time{}}
	g.mu.Lock()
	m := g.initMsg(bc, "main")
	g.pending = map[string]*pendingCmd{"C1": {cid: "C1", browser: bc, name: "w2cmd", deviceID: "d_x"}}
	g.commandOutput("d_x", syncproto.CommandOutput{CommandID: "C1", Message: json.RawMessage(`{"type":"w2out"}`)})
	g.commandOutput("d_x", syncproto.CommandOutput{CommandID: "C1", Message: json.RawMessage(`{"type":"w2out","drop":true}`)})
	g.mu.Unlock()
	if m["w2Field"] != "從登記來的" {
		t.Fatal("init 沒帶登記的欄位")
	}
	if len(bc.out) != 1 {
		t.Fatalf("改寫器要留一則丟一則，實得 %d", len(bc.out))
	}
	if b := <-bc.out; !strings.Contains(string(b), `"rewritten":"d_x"`) {
		t.Fatalf("改寫器沒改到：%s", b)
	}
}

// 版本 1 的資料庫（沒有登記的資料表、schema=1）開啟後要能用，版本升到 2，登記的資料表建立起來
func TestSchemaV1MigratesToV2(t *testing.T) {
	saved := schemaExtra
	schemaExtra = nil
	t.Cleanup(func() { schemaExtra = saved })
	registerSchema(`CREATE TABLE IF NOT EXISTS w2_test(id TEXT PRIMARY KEY)`)
	path := filepath.Join(t.TempDir(), "hub.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range schema {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = db.Exec(`INSERT INTO kv(key,value) VALUES('schema','1')`)
	_, _ = db.Exec(`INSERT INTO prefs(key,value) VALUES('theme','"dark"')`)
	_ = db.Close()
	s, err := openStore(path)
	if err != nil {
		t.Fatalf("舊資料庫開不起來：%v", err)
	}
	defer s.close()
	if v := s.kvGet("schema"); v != "2" {
		t.Fatalf("版本應升到 2，實得 %q", v)
	}
	if _, err := s.db.Exec(`INSERT INTO w2_test(id) VALUES('x')`); err != nil {
		t.Fatalf("登記的資料表沒建：%v", err)
	}
	var v string
	if err := s.db.QueryRow(`SELECT value FROM prefs WHERE key='theme'`).Scan(&v); err != nil || v != `"dark"` {
		t.Fatalf("舊資料不見了：%v %q", err, v)
	}
}
