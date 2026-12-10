package hubserver

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"testing"
	"time"
)

func TestLayoutOldTargetCapabilityRejected(t *testing.T) {
	l := startHub(t)
	l.SetPeerControl(true)
	g := l.gw
	a, b := syncproto.NewDeviceID(), syncproto.NewDeviceID()
	ca, cb := peerConn(a, syncproto.FeaturePeer, syncproto.FeatureCmd), peerConn(b, syncproto.FeaturePeer, syncproto.FeatureCmd)
	cb.nonceS = "N1"
	ca.out = make(chan deviceOut, 512)
	cb.out = make(chan deviceOut, 512)
	t.Cleanup(func() { g.mu.Lock(); delete(g.devices, a); delete(g.devices, b); g.mu.Unlock() })
	g.mu.Lock()
	g.devices[a] = &devState{row: deviceRow{ID: a}, conn: ca}
	g.devices[b] = &devState{row: deviceRow{ID: b}, conn: cb}
	g.mu.Unlock()
	raw, _ := json.Marshal(syncproto.PeerCmd{CommandID: syncproto.NewULID(time.Now()), Cmd: map[string]any{"cmd": "deviceLayout", "deviceId": b, "requestId": "lay-old"}})
	g.mu.Lock()
	result := g.handlePeerCmd(ca, raw)
	g.mu.Unlock()
	if !result.Accepted {
		t.Fatal(result)
	}
	if len(cb.out) != 0 {
		t.Fatal("舊版目標不應收到排版指令")
	}
	select {
	case out := <-ca.out:
		reply, ok := out.data.(syncproto.PeerReply)
		if !ok {
			t.Fatal(out)
		}
		var m map[string]any
		_ = json.Unmarshal(reply.Message, &m)
		if m["code"] != syncproto.CodeUnsupported || m["state"] != "rejected" {
			t.Fatal(m)
		}
	default:
		t.Fatal("沒回版本不支援")
	}
}
