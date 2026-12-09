package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 端到端測試共用的小工具（擁有者的 HTTP 用戶端、假瀏覽器、配對一台 agent）：新功能的整合測試放自己的 *_e2e_test.go 並重用這裡。

// 端到端：同一個測試程序裡跑一個 hub（127.0.0.1、自簽憑證）與一個 agent（假 Claude CLI），
// 走配對（擁有者在「瀏覽器」核准、對照指紋）→ 上傳對話 → 瀏覽器看到即時更新 → 從瀏覽器送訊息、核准、停止，
// 以及本機政策 Off 時遠端指令一律被拒。

type owner struct {
	t      *testing.T
	origin string
	client *http.Client
}

func newOwner(t *testing.T, l *hubserver.Local) *owner {
	ca, err := os.ReadFile(l.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	jar, _ := cookiejar.New(nil)
	return &owner{t: t, origin: l.Origin, client: &http.Client{Jar: jar, Timeout: 20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}}
}

func (o *owner) call(method, path string, body any) (int, map[string]any) {
	o.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, o.origin+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Myriagent-Csrf", "1")
	req.Header.Set("Origin", o.origin)
	resp, err := o.client.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// browser 是一條瀏覽器通道（transport-hub.js 的 Go 版替身）
type browser struct {
	t    *testing.T
	peer *syncproto.Peer
	mu   sync.Mutex
	msgs []map[string]any
}

func (b *browser) HandleCall(context.Context, string, json.RawMessage) (any, error) { return nil, nil }
func (b *browser) HandleMsg(_ context.Context, m string, d json.RawMessage) {
	if m != "Msg" {
		return
	}
	var x map[string]any
	_ = json.Unmarshal(d, &x)
	b.mu.Lock()
	b.msgs = append(b.msgs, x)
	b.mu.Unlock()
}

func (o *owner) browser() *browser {
	o.t.Helper()
	ws, _, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(o.origin, "https")+"/ws/v1/browser",
		&websocket.DialOptions{HTTPClient: o.client, HTTPHeader: http.Header{"Origin": {o.origin}}})
	if err != nil {
		o.t.Fatal(err)
	}
	ws.SetReadLimit(32 << 20)
	b := &browser{t: o.t}
	b.peer = syncproto.NewPeer(ws, b)
	go func() { _ = b.peer.Run(context.Background()) }()
	o.t.Cleanup(func() { b.peer.Close(websocket.StatusNormalClosure, "") })
	return b
}

func (b *browser) cmd(cmd map[string]any) (map[string]any, string) {
	b.t.Helper()
	cid := syncproto.NewULID(time.Now())
	var res map[string]any
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.peer.Call(ctx, "Cmd", map[string]any{"commandId": cid, "cmd": cmd}, &res); err != nil {
		b.t.Fatal(err)
	}
	return res, cid
}

func (b *browser) wait(what string, ok func(map[string]any) bool) map[string]any {
	b.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		for _, m := range b.msgs {
			if ok(m) {
				b.mu.Unlock()
				return m
			}
		}
		b.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	b.t.Fatalf("瀏覽器等不到：%s", what)
	return nil
}

func (b *browser) result(cid string) map[string]any {
	b.t.Helper()
	return b.wait("commandResult "+cid, func(m map[string]any) bool { return m["type"] == "commandResult" && m["commandId"] == cid })
}

func itemHTML(m map[string]any, kind, contains string) bool {
	it := itemOf(m)
	if it == nil {
		return false
	}
	html, _ := it["html"].(string)
	return it["kind"] == kind && strings.Contains(html, contains)
}

// pairAgent：從 agent 的設定頁開始配對，擁有者在瀏覽器對照指紋後核准，等到連上
func pairAgent(t *testing.T, l *hubserver.Local, o *owner, h *Hub, tv *testView) *syncer {
	t.Helper()
	startSyncer(h)
	s := syncerOf(h)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.send(map[string]any{"cmd": "syncPair", "server": l.Origin, "deviceName": "測試機", "ca": l.CAFile})
	var code string
	for i := 0; i < 200 && code == ""; i++ {
		if c := l.PairPending(); len(c) > 0 {
			code = c[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code == "" {
		t.Fatal("伺服器沒有等待核准的配對")
	}
	st, pend := o.call("GET", "/api/v1/pair/pending?code="+code, nil)
	if st != 200 {
		t.Fatalf("pending %d %v", st, pend)
	}
	s.mu.Lock()
	fp := syncproto.Fingerprint(syncproto.SPKI(&s.key.PublicKey))
	s.mu.Unlock()
	if pend["fingerprint"] != fp || pend["deviceName"] != "測試機" {
		t.Fatalf("核准頁的指紋 %v 和這台的 %s 不同", pend["fingerprint"], fp)
	}
	if st, m := o.call("POST", "/api/v1/pair/approve", map[string]any{"userCode": code}); st != 200 {
		t.Fatalf("核准 %d %v", st, m)
	}
	tv.wait("同步上線", func(m map[string]any) bool {
		sy, _ := m["sync"].(map[string]any)
		return m["type"] == "sync" && sy != nil && sy["state"] == "online"
	})
	return s
}

// convHas：item 增量或整份 conversation 裡有這段回覆（回覆可能在 open 之前就完成，只出現在快照裡）
func convHas(m map[string]any, text string) bool {
	if itemHTML(m, "Assistant", text) {
		return true
	}
	if m["type"] != "conversation" {
		return false
	}
	items, _ := m["items"].([]any)
	for _, x := range items {
		if it, _ := x.(map[string]any); it != nil && it["kind"] == "Assistant" && strings.Contains(it["html"].(string), text) {
			return true
		}
	}
	return false
}
