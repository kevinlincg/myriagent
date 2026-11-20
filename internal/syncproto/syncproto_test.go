package syncproto

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCrockfordAndULID(t *testing.T) {
	if got := CrockfordEncode([]byte{0xff}); got != "ZW" {
		t.Fatalf("Crockford(0xff) = %s", got)
	}
	now := time.UnixMilli(1791580000000)
	id := NewULID(now)
	if !IsULID(id) {
		t.Fatalf("不是 ULID：%s", id)
	}
	b, ok := ULIDBytes(id)
	if !ok || ulidString(b) != id {
		t.Fatalf("ULID 往返失敗")
	}
	var ms uint64
	for i := 0; i < 6; i++ {
		ms = ms<<8 | uint64(b[i])
	}
	if int64(ms) != now.UnixMilli() {
		t.Fatalf("ULID 的時間 %d", ms)
	}
	if IsULID("8"+id[1:]) || IsULID(strings.ToLower(id)) || IsULID(id[:25]) {
		t.Fatal("不合格的 ULID 被接受")
	}
	h, _ := ConversationIDFromCommand(id)
	if !IsConversationID(h) {
		t.Fatalf("對話 id %s", h)
	}
	local, _ := LocalIDForCreated(id)
	if local != "c"+h[:16] {
		t.Fatalf("本機 id %s", local)
	}
	if !IsDeviceID(NewDeviceID()) || IsDeviceID("d_123") {
		t.Fatal("deviceId 形狀")
	}
	if a, b := ServerConversationID("d_A", "c1"), ServerConversationID("d_B", "c1"); a == b || !IsConversationID(a) {
		t.Fatal("不同電腦的同名對話要是不同的伺服器 id")
	}
}

func TestBase64Strict(t *testing.T) {
	if _, err := UnB64("AAE=", 0); err == nil {
		t.Fatal("帶 = 的要拒絕")
	}
	if _, err := UnB64("AAF", 0); err == nil {
		t.Fatal("非正規編碼要拒絕")
	}
	if b, err := UnB64("AAE", 0); err != nil || len(b) != 2 {
		t.Fatal("正規的要收")
	}
}

func TestSignVerifyAndFingerprint(t *testing.T) {
	k, _ := GenerateKey()
	spki := SPKI(&k.PublicKey)
	if _, err := ParseSPKI(spki); err != nil {
		t.Fatal(err)
	}
	sig := Sign(k, []byte("hello"))
	if !VerifySPKI(spki, []byte("hello"), sig) || VerifySPKI(spki, []byte("hellO"), sig) {
		t.Fatal("簽章")
	}
	fp, anchor := Fingerprint(spki), AnchorFingerprint(spki)
	if len(fp) != 9 || len(anchor) != 19 || !strings.HasPrefix(anchor, fp[:4]) {
		t.Fatalf("指紋 %s %s", fp, anchor)
	}
	pk, err := ParsePrivateKey(MarshalPrivateKey(k))
	if err != nil || SPKI(&pk.PublicKey) != spki {
		t.Fatal("私鑰往返")
	}
}

func nonce(b byte) string { return B64([]byte(strings.Repeat(string(rune(b)), NonceBytes))) }

func TestCheckHubIdentity(t *testing.T) {
	hub, _ := GenerateKey()
	pinned := SPKI(&hub.PublicKey)
	nd, ns, obs := nonce('a'), nonce('b'), "OBS"
	sig := Sign(hub, HubHelloPayload("d_X", nd, ns, obs, 100))
	if r := CheckHubIdentity(pinned, pinned, nil, "d_X", nd, ns, obs, 100, sig); r != IdentityOK {
		t.Fatalf("正常的要 OK：%v", r)
	}
	// 中間人：電腦看到的 SPKI 和伺服器簽的不同
	if r := CheckHubIdentity(pinned, pinned, nil, "d_X", nd, ns, "MITM", 100, sig); r != IdentityInvalid {
		t.Fatal("SPKI 不同要 Invalid")
	}
	// 重放：nonceD 不是這次送的
	if r := CheckHubIdentity(pinned, pinned, nil, "d_X", nonce('z'), ns, obs, 100, sig); r != IdentityInvalid {
		t.Fatal("nonceD 不同要 Invalid")
	}
	// 換了金鑰：有舊金鑰簽的輪換聲明 → Rotated；沒有 → 要本機確認
	nk, _ := GenerateKey()
	nspki := SPKI(&nk.PublicKey)
	nsig := Sign(nk, HubHelloPayload("d_X", nd, ns, obs, 100))
	rot := &Rotation{OldSpki: pinned, NewSpki: nspki, Sig: Sign(hub, RotationPayload(pinned, nspki))}
	if r := CheckHubIdentity(pinned, nspki, rot, "d_X", nd, ns, obs, 100, nsig); r != IdentityRotated {
		t.Fatalf("輪換 %v", r)
	}
	if r := CheckHubIdentity(pinned, nspki, nil, "d_X", nd, ns, obs, 100, nsig); r != IdentityNeedsLocalConfirmation {
		t.Fatalf("沒有聲明 %v", r)
	}
	evil, _ := GenerateKey()
	bad := &Rotation{OldSpki: pinned, NewSpki: nspki, Sig: Sign(evil, RotationPayload(pinned, nspki))}
	if r := CheckHubIdentity(pinned, nspki, bad, "d_X", nd, ns, obs, 100, nsig); r != IdentityNeedsLocalConfirmation {
		t.Fatal("偽造的輪換聲明不能自動改釘")
	}
}

type envFixture struct {
	t      *testing.T
	body   EnvelopeBody
	target EnvelopeTarget
	now    int64
}

func newEnvFixture(t *testing.T) *envFixture {
	now := int64(1791580000000)
	conv := strings.Repeat("a", 32)
	ep := int64(1)
	cid := NewULID(time.UnixMilli(now))
	return &envFixture{t: t, now: now, target: EnvelopeTarget{Aud: "https://hub.example.com", Dev: "d_DEV", Conn: nonce('c')},
		body: EnvelopeBody{Aud: "https://hub.example.com", CID: cid, Dev: "d_DEV", Conn: nonce('c'), Conv: &conv, Epoch: &ep,
			Cmd: json.RawMessage(`{"cmd":"send","conversationId":"` + conv + `","text":"hi"}`), Tier: 1, Created: now, Iat: now, Exp: now + 60000,
			Issuer: Issuer{Kind: "browser", Label: "Chrome・macOS"}}}
}

func TestEnvelopeVerifySteps(t *testing.T) {
	hub, _ := GenerateKey()
	other, _ := GenerateKey()
	verify := func(f *envFixture, mutate func(e *Envelope), key bool) Verdict {
		e, err := SignEnvelope(hub, f.body)
		if err != nil {
			t.Fatal(err)
		}
		if mutate != nil {
			mutate(&e)
		}
		pub := &hub.PublicKey
		if key {
			pub = &other.PublicKey
		}
		return VerifyEnvelope(&e, f.body.CID, pub, f.target, f.now, f.now+5, true)
	}
	f := newEnvFixture(t)
	if v := verify(f, nil, false); !v.OK() || v.Digest == "" {
		t.Fatalf("合格的信封被拒：%v", v)
	}
	cases := []struct {
		name   string
		change func(f *envFixture)
		mut    func(e *Envelope)
		other  bool
		step   string
		code   string
	}{
		{"版本", nil, func(e *Envelope) { e.V = "x" }, false, StepVersion, "invalid"},
		{"竄改內容", nil, func(e *Envelope) { e.Body = strings.Replace(e.Body, `"hi"`, `"rm"`, 1) }, false, StepSignature, "invalid"},
		{"別把金鑰", nil, nil, true, StepSignature, "invalid"},
		{"aud", func(f *envFixture) { f.body.Aud = "https://evil.example.com" }, nil, false, StepAudience, "invalid"},
		{"dev", func(f *envFixture) { f.body.Dev = "d_OTHER" }, nil, false, StepDevice, "invalid"},
		{"conn", func(f *envFixture) { f.body.Conn = nonce('x') }, nil, false, StepConn, "invalid"},
		{"tier", func(f *envFixture) { f.body.Tier = 3 }, nil, false, StepTierRange, "invalid"},
		{"過期", func(f *envFixture) { f.body.Exp = f.now - 1; f.body.Iat = f.now - 1000; f.body.Created = f.now - 1000 }, nil, false, StepTime, "expired"},
		{"還沒生效", func(f *envFixture) {
			f.body.Created = f.now + 20000
			f.body.Iat = f.now + 20000
			f.body.Exp = f.now + 30000
		}, nil, false, StepTime, "expired"},
		{"壽命太長", func(f *envFixture) { f.body.Exp = f.now + 120000 }, nil, false, StepTime, "invalid"},
		{"durable", func(f *envFixture) { f.body.Durable = true }, nil, false, StepTime, "invalid"},
		{"issuer 種類", func(f *envFixture) { f.body.Issuer.Kind = "device" }, nil, false, StepIssuer, "invalid"},
		{"issuer 名稱有控制字元", func(f *envFixture) { f.body.Issuer.Label = "a‮b" }, nil, false, StepIssuer, "invalid"},
		{"conv 不一致", func(f *envFixture) { c := strings.Repeat("b", 32); f.body.Conv = &c }, nil, false, StepTarget, "invalid"},
		{"重複的鍵", nil, func(e *Envelope) {}, false, "", ""},
	}
	for _, c := range cases {
		if c.step == "" {
			continue
		}
		f := newEnvFixture(t)
		if c.change != nil {
			c.change(f)
		}
		v := verify(f, c.mut, c.other)
		if v.Step != c.step || v.Code != c.code {
			t.Errorf("%s：步驟 %q 代碼 %q，要 %q %q", c.name, v.Step, v.Code, c.step, c.code)
		}
	}
	// cid 與外層不同
	f = newEnvFixture(t)
	e, _ := SignEnvelope(hub, f.body)
	if v := VerifyEnvelope(&e, NewULID(time.Now()), &hub.PublicKey, f.target, f.now, f.now, true); v.Step != StepCID {
		t.Fatalf("cid：%v", v.Step)
	}
	// 伺服器時間不可用：只收 stop
	if v := VerifyEnvelope(&e, f.body.CID, &hub.PublicKey, f.target, 0, 0, false); v.Code != "expired" {
		t.Fatalf("時鐘不可用時 send 要 expired：%v", v)
	}
	f.body.Cmd = json.RawMessage(`{"cmd":"stop","conversationId":"` + *f.body.Conv + `"}`)
	e, _ = SignEnvelope(hub, f.body)
	if v := VerifyEnvelope(&e, f.body.CID, &hub.PublicKey, f.target, 0, 0, false); !v.OK() {
		t.Fatalf("時鐘不可用時 stop 要收：%v", v)
	}
	// 重複的鍵與多餘的鍵（以伺服器的金鑰簽，簽章對但解析要拒絕）
	f = newEnvFixture(t)
	good, _ := SerializeBody(f.body)
	for _, body := range []string{strings.Replace(good, `"tier":1`, `"tier":1,"tier":2`, 1), strings.Replace(good, `"tier":1`, `"tier":1,"extra":true`, 1),
		strings.Replace(good, `"tier":1`, `"tier":1.5`, 1), good + " {}"} {
		e := Envelope{V: EnvelopeVersion, Body: body, Sig: Sign(hub, EnvelopeSignedData(body))}
		if v := VerifyEnvelope(&e, f.body.CID, &hub.PublicKey, f.target, f.now, f.now, true); v.Step != StepParse {
			t.Errorf("要在解析時拒絕：%s → %q", body[len(body)-40:], v.Step)
		}
	}
}

func TestContentDigestIgnoresResign(t *testing.T) {
	f := newEnvFixture(t)
	d1 := ContentDigest(f.body)
	f.body.Conn, f.body.Iat, f.body.Exp = nonce('q'), f.now+5, f.now+50
	if ContentDigest(f.body) != d1 {
		t.Fatal("重簽不能改變內容摘要")
	}
	f.body.Tier = 2
	if ContentDigest(f.body) == d1 {
		t.Fatal("內容變了摘要要變")
	}
}

func TestCatalogShapeAndTier(t *testing.T) {
	conv := strings.Repeat("a", 32)
	ok := map[string]any{"cmd": "approve", "conversationId": conv, "itemId": "i1", "choice": "allow", "requestDigest": "rd1:x"}
	if err := CheckShape(ok); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []map[string]any{
		{"cmd": "approve", "conversationId": conv, "itemId": "i1", "choice": "Allow", "requestDigest": "x"},
		{"cmd": "approve", "conversationId": conv, "itemId": "i1", "choice": "allow", "requestDigest": "x", "extra": 1},
		{"cmd": "send", "conversationId": "c1", "text": "x"},
		{"cmd": "send", "conversationId": conv, "text": strings.Repeat("字", MaxRemoteText+1)},
		{"cmd": "openPath", "path": "/"},
		{"cmd": "setOption", "conversationId": conv, "key": "permission", "value": nil},
	} {
		if CheckShape(bad) == nil {
			t.Errorf("要拒絕：%v", bad["cmd"])
		}
	}
	p, _ := Project(map[string]any{"cmd": "send", "conversationId": conv, "text": "x", "paneId": "p1"})
	if _, has := p["paneId"]; has {
		t.Fatal("Project 要拿掉型錄外的鍵")
	}
	full := "FullAccess"
	ask := "Ask"
	send := map[string]any{"cmd": "send", "conversationId": conv, "text": "x"}
	if tr := EvaluateTier(send, TierFacts{Mode: &ask}, false); tr != (Tier{1, false}) {
		t.Fatalf("send 在每步詢問是 1：%v", tr)
	}
	if tr := EvaluateTier(send, TierFacts{Mode: &full}, false); tr != (Tier{2, true}) {
		t.Fatalf("send 在完全自動是 2＋FullAccess：%v", tr)
	}
	if tr := EvaluateTier(send, TierFacts{}, false); tr != (Tier{2, true}) {
		t.Fatal("電腦端事實不明要取最高")
	}
	if tr := EvaluateTier(map[string]any{"cmd": "stop"}, TierFacts{}, false); tr.Level != 0 {
		t.Fatal("stop 是 0")
	}
	if PolicyAllows("View", true, Tier{0, false}) || PolicyAllows("Off", true, Tier{0, false}) {
		t.Fatal("Off／View 一律不收")
	}
	if !PolicyAllows("Control", false, Tier{2, false}) || PolicyAllows("Control", false, Tier{2, true}) || !PolicyAllows("Control", true, Tier{2, true}) {
		t.Fatal("Control 與 FullAccess")
	}
}

func TestRequestDigest(t *testing.T) {
	in := DigestInput{Kind: "Approval", ToolName: "Bash", Title: "執行指令", RequestKey: "cr1", Diff: []DigestDiffLine{{"a", "x"}}}
	d := RequestDigest(in)
	if !strings.HasPrefix(d, "rd1:") || len(d) != 68 {
		t.Fatalf("摘要格式 %s", d)
	}
	in2 := in
	in2.Title = "執行指令2"
	if RequestDigest(in2) == d || !DigestMatches(d, d) || DigestMatches(d, "") {
		t.Fatal("摘要比對")
	}
	in.Diff = nil
	if RequestDigest(in) == d {
		t.Fatal("差異 null 與一行不能相同")
	}
	in.RequestKey = ""
	if RequestDigest(in) != "" {
		t.Fatal("沒有 RequestKey 沒有摘要")
	}
}

func TestPairingRulesAndOrigin(t *testing.T) {
	code := NewUserCode()
	if NormalizeUserCode(strings.ToLower(strings.ReplaceAll(code, "-", " "))) != code {
		t.Fatalf("配對碼正規化 %s", code)
	}
	if NormalizeUserCode("AAAA-AAAA") != "" {
		t.Fatal("不在字母表的要拒絕")
	}
	if CleanLabel("  OFFICE‮-PC​ ", 60) != "OFFICE-PC" || CleanLabel("​", 60) != "" {
		t.Fatal("名稱清理")
	}
	for in, want := range map[string]string{"HTTPS://Hub.Example.COM:443/": "https://hub.example.com", "https://hub.example.com:8443": "https://hub.example.com:8443",
		"https://例子.tw": "https://xn--fsqu00a.tw"} {
		if got, err := NormalizeOrigin(in); err != nil || got != want {
			t.Errorf("NormalizeOrigin(%s) = %s %v", in, got, err)
		}
	}
	if _, err := NormalizeOrigin("ftp://x"); err == nil {
		t.Fatal("ftp 要拒絕")
	}
}

func TestServerClockBounds(t *testing.T) {
	sent := time.Now()
	c := ServerClock{ServerTime: 1000, Sent: sent, Received: sent.Add(100 * time.Millisecond)}
	lo, hi, ok := c.Bounds(sent.Add(1100 * time.Millisecond))
	if !ok || lo != 2000 || hi != 2100 {
		t.Fatalf("界線 %d %d %v", lo, hi, ok)
	}
	c.Received = sent.Add(31 * time.Second)
	if _, _, ok := c.Bounds(sent.Add(40 * time.Second)); ok {
		t.Fatal("往返超過 30 秒不可用")
	}
}
