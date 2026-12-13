package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 真正的隔離 Hub、裝置與擁有者連線；只有 Ivy HTTP 端換成假服務，不碰正式 Slack。
func TestIvyHubSignedEndToEnd(t *testing.T) {
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	o := newOwner(t, l)
	loginOwner(t, o)
	h, tv := newTestHub(t)
	s := pairAgent(t, l, o, h, tv)
	defer s.stopConnection()
	s.mu.Lock()
	dev := s.cfg.DeviceID
	level := s.cfg.Local.RemoteControlLevel
	s.mu.Unlock()
	if level != "Off" {
		t.Fatal("測試必須維持全域遠端Off")
	}
	var mu sync.Mutex
	seen := map[string]string{}
	executed := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bridge/v1" || r.Host != "127.0.0.1:8787" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("s", 64) {
			t.Error("橋接固定路由或憑證錯誤")
			w.WriteHeader(403)
			return
		}
		var req ivyBridgeRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Actor != "hub-owner" || !syncproto.IsULID(req.RequestID) {
			t.Error("請求身分與編號錯誤")
			w.WriteHeader(400)
			return
		}
		if req.Op == "action" {
			raw, _ := json.Marshal(req)
			mu.Lock()
			prior, ok := seen[req.RequestID]
			if ok && prior != string(raw) {
				mu.Unlock()
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "conflict", "msg": "同一請求內容不同"})
				return
			}
			if !ok {
				seen[req.RequestID] = string(raw)
				executed++
			}
			mu.Unlock()
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"status": map[string]any{"jobs": []any{}, "write_requests": []any{}}}})
	}))
	defer fake.Close()
	addr := strings.TrimPrefix(fake.URL, "http://")
	transport := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "127.0.0.1:8787" {
			t.Errorf("意外連線目標%s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	defer transport.CloseIdleConnections()
	ivyClients.Store(h, &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	defer ivyClients.Delete(h)
	b := o.browser()
	b.cmd(map[string]any{"cmd": "ready", "mode": "main"})
	b.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	read := map[string]any{"cmd": "ivyRead", "deviceId": dev, "resource": "data"}
	_, cid := b.cmd(read)
	if result := b.result(cid); result["code"] != "policy" {
		t.Fatalf("未啟用需被政策拒絕%v", result)
	}
	ivyTestFiles(t, h.root, ivyPolicy{Enabled: true})
	_, cid = b.cmd(read)
	if result := b.result(cid); result["state"] != "done" {
		t.Fatalf("Ivy唯讀在全域Off仍可獨立讀取%v", result)
	}
	data := b.wait("Ivy資料及原始請求編號", func(m map[string]any) bool { return m["type"] == "ivyData" && m["commandId"] == cid })
	if data["deviceId"] != dev || data["data"] == nil || data["capabilities"].(map[string]any)["control"] != false {
		t.Fatal(data)
	}
	action := map[string]any{"cmd": "ivyAction", "deviceId": dev, "action": "start", "jobId": "deadbeef", "body": map[string]any{"version": float64(1)}}
	_, cid = b.cmd(action)
	if result := b.result(cid); result["code"] != "policy" {
		t.Fatalf("唯讀不能操作%v", result)
	}
	ivyTestFiles(t, h.root, ivyPolicy{Enabled: true, Control: true})
	_, cid = b.cmd(action)
	if result := b.result(cid); result["state"] != "done" {
		t.Fatalf("明確允許操作%v", result)
	}
	b.wait("Ivy操作回應", func(m map[string]any) bool { return m["type"] == "ivyResult" && m["commandId"] == cid })
	// 同一個瀏覽器 commandId 重送，Hub 會重新簽封，但 Ivy 仍只執行一次。
	var accepted map[string]any
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.peer.Call(ctx, "Cmd", map[string]any{"commandId": cid, "cmd": action}, &accepted); err != nil || accepted["accepted"] != true {
		t.Fatalf("重送%v %v", accepted, err)
	}
	// 等到第二份結果實際通過後才檢查，不靠舊的快取結果。
	gotSecond := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		n := 0
		for _, m := range b.msgs {
			if m["type"] == "ivyResult" && m["commandId"] == cid {
				n++
			}
		}
		b.mu.Unlock()
		if n >= 2 {
			gotSecond = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !gotSecond {
		t.Fatal("沒有收到重送的實際回應")
	}
	// 同一個請求編號不能換內容。
	changed := map[string]any{"cmd": "ivyAction", "deviceId": dev, "action": "start", "jobId": "deadbeef", "body": map[string]any{"version": float64(2)}}
	if err := b.peer.Call(ctx, "Cmd", map[string]any{"commandId": cid, "cmd": changed}, &accepted); err != nil {
		t.Fatal(err)
	}
	b.wait("不同內容重用編號需衝突", func(m map[string]any) bool {
		return m["type"] == "ivyResult" && m["commandId"] == cid && m["errorCode"] == "conflict"
	})
	mu.Lock()
	n := executed
	mu.Unlock()
	if n != 1 {
		t.Fatalf("重送執行了%d次", n)
	}
	// 在本機暫停遠端操作後，Ivy 的獨立開關也不能繞過。
	s.mu.Lock()
	s.cfg.Local.RemotePaused = true
	s.mu.Unlock()
	_, cid = b.cmd(read)
	if result := b.result(cid); result["code"] != "policy" {
		t.Fatalf("暫停未生效%v", result)
	}
	// 只有 owner session 可建立 browser 通道；沒有登入不能取得 Ivy 的任何資料。
	anonymous := newOwner(t, l)
	_, resp, dialErr := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(l.Origin, "https")+"/ws/v1/browser", &websocket.DialOptions{HTTPClient: anonymous.client, HTTPHeader: http.Header{"Origin": {l.Origin}}})
	if dialErr == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatal("未登入的人不能建立管理通道")
	}
}
