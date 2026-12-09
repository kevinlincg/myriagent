package syncproto

import (
	"strings"
	"testing"
)

// issuer.kind：這條連線不接受 device 時要拒絕；接受時 device 合格；其他種類一律拒絕
func TestEnvelopeIssuerKindDevice(t *testing.T) {
	hub, _ := GenerateKey()
	try := func(kind string, accepts bool) Verdict {
		f := newEnvFixture(t)
		f.body.Issuer.Kind = kind
		f.target.AcceptsDeviceKind = accepts
		e, err := SignEnvelope(hub, f.body)
		if err != nil {
			t.Fatal(err)
		}
		return VerifyEnvelope(&e, f.body.CID, &hub.PublicKey, f.target, f.now, f.now+5, true)
	}
	if v := try("device", true); !v.OK() {
		t.Fatalf("接受 device 的連線拒絕了 device：%v", v)
	}
	if v := try("device", false); v.Step != StepIssuer {
		t.Fatalf("不接受 device 的連線收了 device：%v", v)
	}
	for _, k := range []string{"", "owner", "Device", "collaborator"} {
		if v := try(k, true); v.Step != StepIssuer {
			t.Fatalf("種類 %q 應該被拒：%v", k, v)
		}
	}
	if v := try("browser", false); !v.OK() {
		t.Fatalf("browser 被拒：%v", v)
	}
}

func TestDeviceLabel(t *testing.T) {
	cases := map[string]string{
		"":                             UnnamedDevice,
		"  ‮ ":                         UnnamedDevice,
		"  桌機​ A \n":                   "桌機 A",
		strings.Repeat("機", 80):        strings.Repeat("機", 64),
		"a\xffb":                       "ab",
		strings.Repeat("x", 63) + " y": strings.Repeat("x", 63),
	}
	for in, want := range cases {
		got := DeviceLabel(in)
		if got != want || !IsValidIssuerLabel(got) {
			t.Errorf("DeviceLabel(%q)=%q，要 %q", in, got, want)
		}
	}
}

func TestPeerReplyAllowed(t *testing.T) {
	RegisterOutputs("peerTestCmd", "peerTestOut")
	for _, ok := range []string{"commandResult", "toast", "sendRejected"} {
		if !PeerReplyAllowed("whatever", ok) {
			t.Errorf("%s 應該放行", ok)
		}
	}
	if !PeerReplyAllowed("peerTestCmd", "peerTestOut") || PeerReplyAllowed("other", "peerTestOut") || PeerReplyAllowed("peerTestCmd", "init") {
		t.Fatal("輸出白名單不對")
	}
}
