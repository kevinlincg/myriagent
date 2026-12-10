package hubserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func peerConn(id string, features ...string) *deviceConn {
	return &deviceConn{id: id, proven: true, hello: &syncproto.HelloRequest{Features: features}}
}

func peerCall(t *testing.T, g *gateway, c *deviceConn, cmd map[string]any) syncproto.PeerCmdResult {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"commandId": syncproto.NewULID(time.Now()), "cmd": cmd})
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.handlePeerCmd(c, b)
}

// hub.json 沒寫 peerControl：預設關閉（安全決定）；寫了才開
func TestPeerControlDefaultOff(t *testing.T) {
	cfg, err := loadConfig(t.TempDir())
	if err != nil || cfg.PeerControl {
		t.Fatalf("沒有 hub.json 時 peerControl 必須是關的：%v %v", cfg, err)
	}
	dir := t.TempDir()
	cfg = &Config{DataDir: dir}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = loadConfig(dir); cfg.PeerControl {
		t.Fatal("存檔再讀回來也必須是關的")
	}
	_ = writeFileAtomic(configPath(dir), []byte(`{"peerControl":true}`), 0o600)
	if cfg, _ = loadConfig(dir); !cfg.PeerControl {
		t.Fatal("hub.json 寫 peerControl:true 應該開")
	}
	l := startHub(t)
	c := peerConn("d_A", syncproto.FeatureCmd, syncproto.FeaturePeer)
	if r := peerCall(t, l.gw, c, map[string]any{"cmd": "stop", "conversationId": strings.Repeat("a", 32)}); r.Accepted || r.Error != "disabled" {
		t.Fatalf("預設要回 disabled：%+v", r)
	}
}

func TestPeerRejects(t *testing.T) {
	l := startHub(t)
	l.SetPeerControl(true)
	g := l.gw
	a := peerConn("d_A", syncproto.FeatureCmd, syncproto.FeaturePeer)
	selfConv, otherConv := strings.Repeat("1", 32), strings.Repeat("2", 32)
	g.mu.Lock()
	g.convs[selfConv] = &convState{id: selfConv, deviceID: "d_A"}
	g.convs[otherConv] = &convState{id: otherConv, deviceID: "d_B"}
	g.devices["d_A"] = &devState{}
	syncproto.RegisterCommand("peerTestDev", syncproto.DeviceCommandSpec("deviceId"))
	g.mu.Unlock()

	cases := []struct {
		name string
		c    *deviceConn
		cmd  map[string]any
		want string
	}{
		{"自己的對話", a, map[string]any{"cmd": "stop", "conversationId": selfConv}, "invalid"},
		{"自己的電腦（Device 路由）", a, map[string]any{"cmd": "peerTestDev", "deviceId": "d_A"}, "invalid"},
		{"不存在的電腦", a, map[string]any{"cmd": "peerTestDev", "deviceId": "d_NOPE"}, "invalid"},
		{"伺服器草稿", a, map[string]any{"cmd": "stop", "conversationId": "d" + syncproto.NewULID(time.Now())}, "invalid"},
		{"不存在的對話", a, map[string]any{"cmd": "stop", "conversationId": strings.Repeat("9", 32)}, "invalid"},
		{"不在型錄", a, map[string]any{"cmd": "noSuchCmd"}, "not_available"},
		{"伺服器自己處理的", a, map[string]any{"cmd": "setting", "key": "theme", "value": "dark"}, "not_available"},
		{"遠端建立對話不做", a, map[string]any{"cmd": "conversationCreate"}, "not_available"},
		{"多餘的鍵", a, map[string]any{"cmd": "stop", "conversationId": otherConv, "x": 1}, "invalid"},
		{"沒有協商出 peer1", peerConn("d_A", syncproto.FeatureCmd), map[string]any{"cmd": "stop", "conversationId": otherConv}, "not_available"},
	}
	for _, c := range cases {
		if r := peerCall(t, g, c.c, c.cmd); r.Accepted || r.Error != c.want {
			t.Errorf("%s：%+v，要 %s", c.name, r, c.want)
		}
	}
	// 別台的對話：接受（目標不在線時結果走 PeerReply，這裡沒有連線就丟掉）
	if r := peerCall(t, g, a, map[string]any{"cmd": "stop", "conversationId": otherConv}); !r.Accepted || r.CommandID == "" {
		t.Fatalf("別台的對話應該接受：%+v", r)
	}
}

// 每台電腦每秒 20 次、突發 50
func TestPeerRateLimit(t *testing.T) {
	l := startHub(t)
	l.SetPeerControl(true)
	g := l.gw
	now := time.Now()
	peerNow = func() time.Time { return now }
	t.Cleanup(func() { peerNow = time.Now })
	a := peerConn("d_A", syncproto.FeatureCmd, syncproto.FeaturePeer)
	other := peerConn("d_B", syncproto.FeatureCmd, syncproto.FeaturePeer)
	cmd := map[string]any{"cmd": "stop", "conversationId": strings.Repeat("9", 32)}
	for i := 0; i < 50; i++ {
		if r := peerCall(t, g, a, cmd); r.Error == "rate_limited" {
			t.Fatalf("第 %d 次不該被限", i+1)
		}
	}
	if r := peerCall(t, g, a, cmd); r.Error != "rate_limited" {
		t.Fatalf("第 51 次要被限：%+v", r)
	}
	if r := peerCall(t, g, other, cmd); r.Error == "rate_limited" {
		t.Fatal("每台電腦各一個桶")
	}
	now = now.Add(time.Second)
	for i := 0; i < 20; i++ {
		if r := peerCall(t, g, a, cmd); r.Error == "rate_limited" {
			t.Fatalf("過 1 秒補 20 個，第 %d 個不該被限", i+1)
		}
	}
	if r := peerCall(t, g, a, cmd); r.Error != "rate_limited" {
		t.Fatalf("補的 20 個用完要被限：%+v", r)
	}
}

// 回覆跟著裝置目前的已證明連線，不綁送出指令時的舊連線，也不能送到別台。
func TestPeerReplyCurrentConnectionAndSize(t *testing.T) {
	l := startHub(t)
	g := l.gw
	makeConn := func(id string) *deviceConn {
		c := peerConn(id, syncproto.FeatureCmd, syncproto.FeaturePeer)
		c.out = make(chan deviceOut, 4)
		return c
	}
	old, current, other := makeConn("d_A"), makeConn("d_A"), makeConn("d_B")
	g.mu.Lock()
	defer g.mu.Unlock()
	g.devices["d_A"] = &devState{conn: old}
	g.devices["d_B"] = &devState{conn: other}
	defer delete(g.devices, "d_A")
	defer delete(g.devices, "d_B")
	g.devices["d_A"].conn = current
	cid := syncproto.NewULID(time.Now())
	msg := map[string]any{"type": "toast", "text": "給發起者"}
	g.peerReply("d_A", cid, msg)
	if len(old.out) != 0 || len(other.out) != 0 || len(current.out) != 1 {
		t.Fatal("回覆沒有只送到 A 的目前連線")
	}
	x := <-current.out
	if x.method != syncproto.MPeerReply || x.data.(syncproto.PeerReply).CommandID != cid {
		t.Fatalf("回覆不合格：%+v", x)
	}
	// message 本身剛好合格，外層 commandId／message 加上去才超出上限。
	raw, _ := json.Marshal(map[string]any{"type": "toast", "text": ""})
	large := map[string]any{"type": "toast", "text": strings.Repeat("a", maxPeerReply-len(raw))}
	g.peerReply("d_A", cid, large)
	if len(current.out) != 0 {
		t.Fatal("加上 PeerReply 外層後超大的訊息不該轉送")
	}
	current.proven = false
	g.peerReply("d_A", cid, msg)
	if len(current.out) != 0 {
		t.Fatal("未證明連線不該收到回覆")
	}
}
