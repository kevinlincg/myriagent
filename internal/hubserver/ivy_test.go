package hubserver

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func TestIvyOutputIdentityAndAllowlist(t *testing.T) {
	bc := &browserConn{out: make(chan []byte, 5), toastAt: map[string]time.Time{}}
	cid := syncproto.NewULID(time.Now())
	browserCID := syncproto.NewULID(time.Now())
	g := &gateway{pending: map[string]*pendingCmd{cid: {cid: cid, browser: bc, browserCID: browserCID, name: "ivyRead", deviceID: "d_target"}}}
	send := func(device string, msg map[string]any) {
		b, _ := json.Marshal(msg)
		g.commandOutput(device, syncproto.CommandOutput{CommandID: cid, Message: b})
	}
	send("d_wrong", map[string]any{"type": "ivyData"})
	send("d_target", map[string]any{"type": "openLink", "url": "http://evil"})
	if len(bc.out) != 0 {
		t.Fatal("不能轉送別台裝置或不在白名單的回應")
	}
	send("d_target", map[string]any{"type": "ivyData", "deviceId": "d_forged", "commandId": "forged", "resource": "data", "data": map[string]any{"status": map[string]any{}}})
	var got map[string]any
	if json.Unmarshal(<-bc.out, &got) != nil || got["commandId"] != browserCID || got["deviceId"] != "d_target" {
		t.Fatalf("回應必須使用伺服器記錄的原始請求與裝置%v", got)
	}
	if requiredDeviceFeature("ivyRead") != syncproto.FeatureIvy || requiredDeviceFeature("ivyAction") != syncproto.FeatureIvy {
		t.Fatal("新功能要協商ivy1")
	}
}
func TestIvyBrowserRejectsMalformedAndLocalConfiguration(t *testing.T) {
	g := &gateway{}
	bc := &browserConn{inited: true, out: make(chan []byte, 5), toastAt: map[string]time.Time{}}
	cid := syncproto.NewULID(time.Now())
	if res := forwardIvy(g, nil, cid, map[string]any{"cmd": "ivyRead"}); res.Error != "invalid" {
		t.Fatal("必須有擁有者瀏覽器連線")
	}
	if res := forwardIvy(g, bc, cid, map[string]any{"cmd": "ivyRead", "deviceId": "d_0000000000000000000000TEST", "resource": "diff", "jobId": "../etc"}); res.Error != "invalid" {
		t.Fatal("路徑不能當工作編號")
	}
	if res := g.handleCmd(bc, cid, map[string]any{"cmd": "ivyConfigure", "enabled": true, "control": true}); res.Error != "desktop_only" {
		t.Fatalf("遠端不能改本機服務權限%+v", res)
	}
}
func TestIvyDeviceOriginCannotIssueOwnerCommands(t *testing.T) {
	// issueFrom 的入口先拒絕 peer，即使 peerControl 本身已啟用，也不會簽出 Ivy 信封。
	bc := &browserConn{out: make(chan []byte, 5), toastAt: map[string]time.Time{}}
	g := &gateway{}
	g.issueFrom(cmdOrigin{bc: bc, peerDev: "d_peer", cid: "original"}, "d_target", nil, map[string]any{"cmd": "ivyAction"}, syncproto.Tier{Level: 2}, "", "")
	var got map[string]any
	for len(bc.out) > 0 {
		_ = json.Unmarshal(<-bc.out, &got)
		if got["type"] == "commandResult" {
			break
		}
	}
	if got["code"] != syncproto.CodePolicy || got["state"] != "rejected" {
		t.Fatalf("裝置不能取得Ivy核准人身分%v", got)
	}
}
