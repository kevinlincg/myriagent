package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

type ivyTestTransport func(*http.Request) (*http.Response, error)

func (f ivyTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func ivyTestFiles(t *testing.T, root string, p ivyPolicy) {
	t.Helper()
	dir := filepath.Join(root, "integrations")
	if e := os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(p)
	if e := os.WriteFile(filepath.Join(dir, "ivy.json"), b, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "ivy.token"), []byte(strings.Repeat("s", 64)), 0600); e != nil {
		t.Fatal(e)
	}
}

func TestIvyPolicyIsIndependentAndFailClosed(t *testing.T) {
	root := t.TempDir()
	local := syncLocal{RemoteControlLevel: "Off"}
	if handled, ok := ivyRemotePolicy(root, "send", "browser", local, syncproto.Tier{}); handled || ok {
		t.Fatal("不能改到其他指令政策")
	}
	if _, ok := ivyRemotePolicy(root, "ivyRead", "browser", local, syncproto.Tier{}); ok {
		t.Fatal("預設關閉")
	}
	if err := os.MkdirAll(filepath.Join(root, "integrations"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "integrations", "ivy.json"), []byte(`{"enabled":true,"control":"invalid"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ivyRemotePolicy(root, "ivyRead", "browser", local, syncproto.Tier{}); ok {
		t.Fatal("部分解析成功的壞設定也必須關閉")
	}
	ivyTestFiles(t, root, ivyPolicy{Enabled: true})
	if _, ok := ivyRemotePolicy(root, "ivyRead", "browser", local, syncproto.Tier{}); !ok {
		t.Fatal("Ivy唯讀應獨立於全域Off")
	}
	if _, ok := ivyRemotePolicy(root, "ivyAction", "browser", local, syncproto.Tier{Level: 2}); ok {
		t.Fatal("唯讀不能操作")
	}
	ivyTestFiles(t, root, ivyPolicy{Enabled: true, Control: true})
	if _, ok := ivyRemotePolicy(root, "ivyAction", "browser", local, syncproto.Tier{Level: 2}); !ok {
		t.Fatal("明確啟用後可操作")
	}
	for _, issuer := range []string{"device", "", "owner"} {
		if _, ok := ivyRemotePolicy(root, "ivyRead", issuer, local, syncproto.Tier{}); ok {
			t.Fatal("僅Hub瀏覽器可用")
		}
	}
	local.RemotePaused = true
	if _, ok := ivyRemotePolicy(root, "ivyRead", "browser", local, syncproto.Tier{}); ok {
		t.Fatal("遠端暫停不可略過")
	}
	local.RemotePaused = false
	local.Paused = true
	if _, ok := ivyRemotePolicy(root, "ivyAction", "browser", local, syncproto.Tier{Level: 2}); ok {
		t.Fatal("同步暫停不可略過")
	}
	local.Paused = false
	if _, ok := ivyRemotePolicy(root, "ivyAction", "browser", local, syncproto.Tier{Level: 2, FullAccess: true}); ok {
		t.Fatal("不能擴大成完全自動")
	}
}
func TestIvyBridgeFixedTargetAuthAndBoundedResponse(t *testing.T) {
	root := t.TempDir()
	ivyTestFiles(t, root, ivyPolicy{Enabled: true, Control: true})
	req := ivyBridgeRequest{RequestID: "01KTEST00000000000000000000", Op: "read", Actor: "hub-owner", Resource: "data"}
	calls := 0
	client := &http.Client{Transport: ivyTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != ivyBridgeURL || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("s", 64) || r.Header.Get("Origin") != "" {
			t.Fatal("目標或驗證錯誤")
		}
		var v ivyBridgeRequest
		if json.NewDecoder(r.Body).Decode(&v) != nil || v.Actor != "hub-owner" || v.RequestID != req.RequestID {
			t.Fatal("橋接內容錯誤")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"data":{"status":{"jobs":[]}}}`)), Header: http.Header{}}, nil
	})}
	if v, e := ivyBridgeCall(context.Background(), root, req, client); e != nil || !v.OK || calls != 1 {
		t.Fatalf("讀取失敗%+v %v", v, e)
	}
	token := filepath.Join(root, "integrations", "ivy.token")
	if e := os.Chmod(token, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e := ivyBridgeCall(context.Background(), root, req, client); e == nil || calls != 1 {
		t.Fatal("過寬憑證權限需先拒絕")
	}
	os.Chmod(token, 0600)
	client.Transport = ivyTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", syncproto.IvyMaxResponse+1)))}, nil
	})
	if _, e := ivyBridgeCall(context.Background(), root, req, client); e == nil {
		t.Fatal("回應上限未生效")
	}
	client.Transport = ivyTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 302, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if _, e := ivyBridgeCall(context.Background(), root, req, client); e == nil {
		t.Fatal("重新導向不應被接受")
	}
}
func TestIvySignedGateHonorsServiceAndPause(t *testing.T) {
	f := newRemoteFixture(t)
	f.s.cfg.Local.RemoteControlLevel = "Off"
	cmd := map[string]any{"cmd": "ivyRead", "deviceId": f.s.cfg.DeviceID, "resource": "data"}
	makeEnvelope := func() *syncproto.CommandDelivery {
		return f.envelope(f.hub, syncproto.NewULID(time.Now()), cmd, func(b *syncproto.EnvelopeBody) { b.Conv = nil; b.Epoch = nil; b.Tier = 0 })
	}
	if result, _ := f.s.rem.execute(f.conn, makeEnvelope()); result.Code != syncproto.CodePolicy {
		t.Fatalf("未啟用需拒絕%+v", result)
	}
	ivyTestFiles(t, f.h.root, ivyPolicy{Enabled: true})
	// 沒有真的連本機Ivy：刪掉憑證後應走到橋接設定錯誤，證明只放行服務政策。
	os.Remove(filepath.Join(f.h.root, "integrations", "ivy.token"))
	if result, _ := f.s.rem.execute(f.conn, makeEnvelope()); result.Code != syncproto.CodePolicy || !strings.Contains(result.Message, "橋接憑證") {
		t.Fatalf("應抵達橋接閘門%+v", result)
	}
	f.s.cfg.Local.RemotePaused = true
	if result, _ := f.s.rem.execute(f.conn, makeEnvelope()); result.Code != syncproto.CodePolicy {
		t.Fatalf("暫停仍需拒絕%+v", result)
	}
}

// 操作已送出之後逾時、斷線或收到損壞的回應，不能當成「沒有執行」再重送。
func TestIvyActionTransportFailureIsUnknownAndNeverRetried(t *testing.T) {
	for _, failure := range []string{"timeout", "too_large", "invalid_json", "http_error"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			ivyTestFiles(t, root, ivyPolicy{Enabled: true, Control: true})
			h := &Hub{root: root}
			s := &syncer{h: h, root: root, cfg: &syncConfig{DeviceID: "d_0000000000000000000000TEST"}}
			r := &syncRemote{s: s}
			v := &View{out: make(chan []byte, 5)}
			calls := 0
			client := &http.Client{Transport: ivyTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				b, _ := io.ReadAll(req.Body)
				if !strings.Contains(string(b), `"op":"action"`) {
					t.Fatal("沒有送出操作內容")
				}
				switch failure {
				case "timeout":
					return nil, context.DeadlineExceeded
				case "too_large":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", syncproto.IvyMaxResponse+1)))}, nil
				case "invalid_json":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"data":`))}, nil
				default:
					return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("failed after accepting action"))}, nil
				}
			})}
			ivyClients.Store(h, client)
			defer ivyClients.Delete(h)
			cid := syncproto.NewULID(time.Now())
			cmd := map[string]any{"cmd": "ivyAction", "deviceId": s.cfg.DeviceID, "action": "start", "jobId": "deadbeef"}
			if code, _ := remoteIvy(r, cid, cmd, v); code != "" {
				t.Fatalf("送出後不能回一般拒絕：%s", code)
			}
			if calls != 1 || len(v.out) != 1 {
				t.Fatalf("不能自動重送，次數%d，回應%d", calls, len(v.out))
			}
			var out map[string]any
			json.Unmarshal(<-v.out, &out)
			if out["type"] != "ivyResult" || out["commandId"] != cid || out["errorCode"] != "unknown" || !strings.Contains(out["error"].(string), "不要直接重送") {
				t.Fatal(out)
			}
			// 憑證不存在則在送出前就拒絕，確定不會呼叫 HTTP。
			os.Remove(filepath.Join(root, "integrations", "ivy.token"))
			if code, _ := remoteIvy(r, syncproto.NewULID(time.Now()), cmd, v); code != syncproto.CodePolicy {
				t.Fatalf("送出前可明確拒絕%s", code)
			}
			if calls != 1 || len(v.out) != 0 {
				t.Fatal("沒有憑證不可送出操作")
			}
		})
	}
}
