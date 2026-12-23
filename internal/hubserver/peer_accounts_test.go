package hubserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 同一個邏輯帳戶在兩台的本機 id 不同，桌面互控必須以目標電腦對應後才簽發。
func TestPeerSetAccountMapsOnTargetDevice(t *testing.T) {
	l := startHub(t)
	l.SetPeerControl(true)
	g := l.gw
	a, b := syncproto.NewDeviceID(), syncproto.NewDeviceID()
	ca, cb := peerConn(a, syncproto.FeaturePeer, syncproto.FeatureCmd), peerConn(b, syncproto.FeaturePeer, syncproto.FeatureCmd)
	cb.nonceS = "N1"
	ca.out = make(chan deviceOut, 512)
	cb.out = make(chan deviceOut, 512)
	t.Cleanup(func() { g.mu.Lock(); delete(g.devices, a); delete(g.devices, b); g.mu.Unlock() })
	conv := strings.Repeat("a", 32)
	g.mu.Lock()
	g.devices[a] = &devState{row: deviceRow{ID: a, Name: "A"}, conn: ca, accounts: []map[string]any{{"id": "accountA"}}}
	g.devices[b] = &devState{row: deviceRow{ID: b, Name: "B"}, conn: cb, accounts: []map[string]any{{"id": "accountB"}}}
	g.convs[conv] = &convState{id: conv, deviceID: b}
	p, q := laTestLink("accountA", "claude:org:me@example.com"), laTestLink("accountB", "claude:org:me@example.com")
	if err := g.linkUpsert(g.cat(), a, &p, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := g.linkUpsert(g.cat(), b, &q, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	logical := g.cat().linkOf(a, "accountA").logical
	if local := g.scheduleLocalAccount(logical, b); local != "accountB" {
		t.Fatal("共享帳戶的排程選錯電腦", local)
	}
	g.mu.Unlock()
	result := peerCall(t, g, ca, map[string]any{"cmd": "setAccount", "conversationId": conv, "accountId": logical})
	if !result.Accepted {
		t.Fatal(result)
	}
	select {
	case output := <-cb.out:
		delivery, ok := output.data.(syncproto.CommandDelivery)
		if !ok {
			t.Fatalf("未簽發指令：%+v", output)
		}
		var body syncproto.EnvelopeBody
		if err := json.Unmarshal([]byte(delivery.Envelope.Body), &body); err != nil {
			t.Fatal(err)
		}
		var cmd map[string]any
		_ = json.Unmarshal(body.Cmd, &cmd)
		if cmd["accountId"] != "accountB" || body.Issuer.Kind != syncproto.IssuerDevice {
			t.Fatalf("簽發對錯帳戶：%+v %+v", cmd, body.Issuer)
		}
	default:
		t.Fatal("沒有送給目標電腦")
	}
}
