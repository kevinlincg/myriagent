package hubserver

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"strings"
	"testing"
)

// browser 與 PeerCmd 都必須在共同簽發點查驗上傳，不得把不存在的檔案交給目標下載。
func TestPeerMediaChecksBeforeSigning(t *testing.T) {
	l := startHub(t)
	l.SetPeerControl(true)
	g := l.gw
	owner := newClient(t, l)
	owner.loginChanged()
	for _, id := range []string{"one", "two"} {
		if status, _ := owner.putUpload(id, []byte("x"), true, false); status != 201 {
			t.Fatal(status)
		}
	}
	a, b := syncproto.NewDeviceID(), syncproto.NewDeviceID()
	ca, cb := peerConn(a, syncproto.FeaturePeer, syncproto.FeatureCmd), peerConn(b, syncproto.FeaturePeer, syncproto.FeatureCmd)
	ca.out = make(chan deviceOut, 512)
	cb.out = make(chan deviceOut, 512)
	cb.nonceS = "N1"
	t.Cleanup(func() { g.mu.Lock(); delete(g.devices, a); delete(g.devices, b); g.mu.Unlock() })
	conv := strings.Repeat("a", 32)
	g.mu.Lock()
	g.devices[a] = &devState{row: deviceRow{ID: a}, conn: ca}
	g.devices[b] = &devState{row: deviceRow{ID: b}, conn: cb}
	g.convs[conv] = &convState{id: conv, deviceID: b}
	g.mu.Unlock()
	claim := func(id string) syncproto.UploadClaim {
		return syncproto.UploadClaim{UploadID: id, Name: "x.txt", Size: 1, Sha256: shaHex([]byte("x"))}
	}
	cases := []struct {
		cmd  map[string]any
		code string
	}{
		{map[string]any{"cmd": "addUploaded", "conversationId": conv, "uploads": claimsJSON([]syncproto.UploadClaim{claim("missing")})}, syncproto.CodeInvalid},
		{map[string]any{"cmd": "voiceMessage", "conversationId": conv, "uploads": claimsJSON([]syncproto.UploadClaim{claim("one"), claim("two")})}, syncproto.CodeInvalid},
		{map[string]any{"cmd": "removeAttachment", "conversationId": conv, "id": "one"}, syncproto.CodeUnsupported},
	}
	for _, tc := range cases {
		res := peerCall(t, g, ca, tc.cmd)
		if !res.Accepted {
			t.Fatal(res)
		}
		if len(cb.out) != 0 {
			t.Fatal("驗證不過仍簽發", tc.cmd["cmd"])
		}
		found := false
		for len(ca.out) > 0 {
			out := <-ca.out
			reply, ok := out.data.(syncproto.PeerReply)
			if !ok || reply.CommandID != res.CommandID {
				continue
			}
			var m map[string]any
			_ = json.Unmarshal(reply.Message, &m)
			if m["type"] == "commandResult" {
				found = true
				if m["code"] != tc.code || m["state"] != "rejected" {
					t.Fatal(m)
				}
			}
		}
		if !found {
			t.Fatal("沒有回覆拒絕原因")
		}
	}
	// 真正完成的上傳可以簽發，證明閘門沒有把所有檔案都擋掉。
	res := peerCall(t, g, ca, map[string]any{"cmd": "addUploaded", "conversationId": conv, "uploads": claimsJSON([]syncproto.UploadClaim{claim("one")})})
	if !res.Accepted || len(cb.out) != 1 {
		t.Fatal("合格上傳不應被擋", res, len(cb.out))
	}
	if out := <-cb.out; out.method != syncproto.MCommand {
		t.Fatal(out)
	}
}
