package hubserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

type client struct {
	t      *testing.T
	l      *Local
	http   *http.Client
	tlsCfg *tls.Config
}

func startHub(t *testing.T) *Local {
	t.Helper()
	l, err := StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func newClient(t *testing.T, l *Local) *client {
	ca, _ := os.ReadFile(l.CAFile)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	jar, _ := cookiejar.New(nil)
	tc := &tls.Config{RootCAs: pool}
	return &client{t: t, l: l, tlsCfg: tc, http: &http.Client{Jar: jar, Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}}
}

func (c *client) do(method, path string, body any, headers map[string]string) (int, map[string]any) {
	c.t.Helper()
	var rd *bytes.Reader
	b, _ := json.Marshal(body)
	rd = bytes.NewReader(b)
	req, _ := http.NewRequest(method, c.l.Origin+path, rd)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func (c *client) post(path string, body any) (int, map[string]any) {
	return c.do("POST", path, body, map[string]string{"X-Myriagent-Csrf": "1", "Origin": c.l.Origin})
}

func (c *client) get(path string) (int, map[string]any) { return c.do("GET", path, nil, nil) }

func (c *client) login(pw string) {
	c.t.Helper()
	if st, m := c.post("/api/v1/auth/login", map[string]any{"userName": "admin", "password": pw}); st != 200 {
		c.t.Fatalf("登入 %d %v", st, m)
	}
}

func (c *client) loginChanged() {
	c.login(DefaultPassword)
	if st, m := c.post("/api/v1/auth/password", map[string]any{"currentPassword": DefaultPassword, "newPassword": "correct horse"}); st != 200 {
		c.t.Fatalf("改密碼 %d %v", st, m)
	}
}

func TestAuthRules(t *testing.T) {
	l := startHub(t)
	c := newClient(t, l)
	if st, _ := c.get("/api/v1/auth/me"); st != 401 {
		t.Fatalf("沒登入 me 要 401：%d", st)
	}
	if st, m := c.post("/api/v1/auth/login", map[string]any{"userName": "admin", "password": "wrong"}); st != 401 || m["error"] != "login_failed" {
		t.Fatalf("錯的密碼 %d %v", st, m)
	}
	// 沒有 CSRF 標頭或來源不對：一律拒絕（表單與其他網站的請求）
	if st, _ := c.do("POST", "/api/v1/auth/login", map[string]any{"userName": "admin", "password": DefaultPassword}, nil); st != 403 {
		t.Fatalf("沒有 CSRF 標頭 %d", st)
	}
	if st, _ := c.do("POST", "/api/v1/auth/login", map[string]any{"userName": "admin", "password": DefaultPassword},
		map[string]string{"X-Myriagent-Csrf": "1", "Origin": "https://evil.example.com"}); st != 403 {
		t.Fatalf("來源不對 %d", st)
	}
	c.login(DefaultPassword)
	_, me := c.get("/api/v1/auth/me")
	if me["defaultPassword"] != true {
		t.Fatalf("預設密碼要標出來：%v", me)
	}
	// 預設密碼：瀏覽器通道與配對核准都不行
	if _, _, err := c.dialBrowser(); err == nil {
		t.Fatal("預設密碼不能開網頁版的連線")
	}
	if st, m := c.post("/api/v1/auth/password", map[string]any{"currentPassword": DefaultPassword, "newPassword": DefaultPassword}); st != 400 {
		t.Fatalf("不能改成預設密碼：%d %v", st, m)
	}
	if st, _ := c.post("/api/v1/auth/password", map[string]any{"currentPassword": DefaultPassword, "newPassword": "short"}); st != 400 {
		t.Fatal("太短的密碼")
	}
	// 另一個瀏覽器的工作階段：改密碼之後失效
	other := newClient(t, l)
	other.login(DefaultPassword)
	if st, m := c.post("/api/v1/auth/password", map[string]any{"currentPassword": DefaultPassword, "newPassword": "correct horse"}); st != 200 || m["revokedSessions"].(float64) != 1 {
		t.Fatalf("改密碼 %d %v", st, m)
	}
	if st, _ := other.get("/api/v1/auth/me"); st != 401 {
		t.Fatal("改密碼後其他工作階段要失效")
	}
	if st, _ := c.post("/api/v1/auth/stepup", map[string]any{"password": "nope"}); st != 403 {
		t.Fatal("再驗證錯的密碼")
	}
	// 主控台的 reset-owner：改回預設、所有工作階段登出
	if err := resetOwner(l.st); err != nil {
		t.Fatal(err)
	}
	if st, _ := c.get("/api/v1/auth/me"); st != 401 {
		t.Fatal("reset-owner 後要登出")
	}
}

func (c *client) dialBrowser() (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(c.l.Origin, "https")+"/ws/v1/browser",
		&websocket.DialOptions{HTTPClient: c.http, HTTPHeader: http.Header{"Origin": {c.l.Origin}}})
}

func TestBrowserChannelRequiresSessionAndOrigin(t *testing.T) {
	l := startHub(t)
	c := newClient(t, l)
	if _, resp, err := c.dialBrowser(); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatal("沒有工作階段要 401")
	}
	c.loginChanged()
	_, _, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(l.Origin, "https")+"/ws/v1/browser",
		&websocket.DialOptions{HTTPClient: c.http, HTTPHeader: http.Header{"Origin": {"https://evil.example.com"}}})
	if err == nil {
		t.Fatal("其他網站的來源要拒絕")
	}
	ws, _, err := c.dialBrowser()
	if err != nil {
		t.Fatal(err)
	}
	ws.Close(websocket.StatusNormalClosure, "")
}

// pairDevice 走一次配對（不經 agent），回 deviceId、權杖與私鑰
func pairDevice(t *testing.T, l *Local, owner *client) (string, string, *ecdsa.PrivateKey) {
	t.Helper()
	dev := newClient(t, l)
	key, _ := syncproto.GenerateKey()
	req := syncproto.PairStartRequest{DeviceName: "PC", MachineName: "PC", WindowsUser: "u", DevicePubKey: syncproto.SPKI(&key.PublicKey),
		KeyStorage: "software", AppVersion: "0.3.0", ProtocolVersion: syncproto.ProtocolVersion}
	st, start := dev.post("/api/v1/pair/start", req)
	if st != 200 {
		t.Fatalf("pair/start %d %v", st, start)
	}
	code := start["userCode"].(string)
	dc := start["deviceCode"].(string)
	if st, m := dev.post("/api/v1/pair/token", map[string]any{"deviceCode": dc}); st != 400 || m["error"] != "authorization_pending" {
		t.Fatalf("還沒核准 %d %v", st, m)
	}
	if st, m := dev.post("/api/v1/pair/token", map[string]any{"deviceCode": dc}); st != 400 || m["error"] != "slow_down" {
		t.Fatalf("輪詢太快要 slow_down：%d %v", st, m)
	}
	st, pend := owner.get("/api/v1/pair/pending?code=" + code)
	if st != 200 || pend["fingerprint"] != syncproto.Fingerprint(syncproto.SPKI(&key.PublicKey)) {
		t.Fatalf("核准頁 %d %v", st, pend)
	}
	if st, m := owner.post("/api/v1/pair/approve", map[string]any{"userCode": code}); st != 200 {
		t.Fatalf("核准 %d %v", st, m)
	}
	time.Sleep(2 * time.Second)
	st, tok := dev.post("/api/v1/pair/token", map[string]any{"deviceCode": dc})
	if st != 200 || tok["hubIdentitySpki"] != l.id.SPKI() {
		t.Fatalf("權杖 %d %v", st, tok)
	}
	if st, _ := dev.post("/api/v1/pair/token", map[string]any{"deviceCode": dc}); st != 400 {
		t.Fatal("權杖只能換一次")
	}
	return tok["deviceId"].(string), tok["deviceToken"].(string), key
}

func TestPairingApprovalRules(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	// 核准要近期驗證：把最後驗證時間改舊
	dev := newClient(t, l)
	key, _ := syncproto.GenerateKey()
	_, start := dev.post("/api/v1/pair/start", syncproto.PairStartRequest{DeviceName: "PC", DevicePubKey: syncproto.SPKI(&key.PublicKey), AppVersion: "1", ProtocolVersion: 1})
	code := start["userCode"].(string)
	_, _ = l.st.db.Exec(`UPDATE sessions SET last_uv_at=1`)
	if st, m := owner.post("/api/v1/pair/approve", map[string]any{"userCode": code}); st != 403 || m["error"] != "step_up_required" {
		t.Fatalf("沒有近期驗證 %d %v", st, m)
	}
	if st, _ := owner.post("/api/v1/auth/stepup", map[string]any{"password": "correct horse"}); st != 200 {
		t.Fatal("stepup")
	}
	if st, _ := owner.post("/api/v1/pair/deny", map[string]any{"userCode": code}); st != 200 {
		t.Fatal("拒絕")
	}
	time.Sleep(2 * time.Second)
	if st, m := dev.post("/api/v1/pair/token", map[string]any{"deviceCode": start["deviceCode"]}); m["error"] != "access_denied" {
		t.Fatalf("拒絕後 %d %v", st, m)
	}
	// 沒登入的人不能看、不能核准
	anon := newClient(t, l)
	if st, _ := anon.get("/api/v1/pair/pending?code=" + code); st != 401 {
		t.Fatal("匿名看配對")
	}
	// 不合格的公鑰
	if st, _ := dev.post("/api/v1/pair/start", syncproto.PairStartRequest{DeviceName: "PC", DevicePubKey: "AAAA", AppVersion: "1", ProtocolVersion: 1}); st != 400 {
		t.Fatal("不合格的公鑰要拒絕")
	}
}

// deviceDial 以裝置權杖連裝置通道，回連線與 TLS 看到的 SPKI 雜湊
func deviceDial(t *testing.T, l *Local, token string) (*syncproto.Peer, string) {
	t.Helper()
	c := newClient(t, l)
	var observed string
	tc := c.tlsCfg.Clone()
	tc.VerifyConnection = func(cs tls.ConnectionState) error {
		observed = syncproto.SpkiSHA256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
		return nil
	}
	ws, resp, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(l.Origin, "https")+"/ws/v1/device",
		&websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		if resp != nil {
			t.Fatalf("連不上裝置通道：HTTP %d", resp.StatusCode)
		}
		t.Fatal(err)
	}
	p := syncproto.NewPeer(ws, nil)
	go func() { _ = p.Run(context.Background()) }()
	t.Cleanup(func() { p.Close(websocket.StatusNormalClosure, "") })
	return p, observed
}

func hello(t *testing.T, p *syncproto.Peer, dev, observed string) (syncproto.HelloResponse, string, error) {
	nd := randomNonce()
	var hr syncproto.HelloResponse
	err := p.Call(context.Background(), syncproto.MHello, syncproto.HelloRequest{ProtocolVersion: 1, DeviceID: dev, AppVersion: "0.3.0", NonceD: nd,
		ObservedSpkiSHA256: observed, Policy: syncproto.Policy{RemoteControlLevel: "Control"}}, &hr)
	return hr, nd, err
}

func TestDeviceHandshake(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	dev, token, key := pairDevice(t, l, owner)

	// 沒有權杖、錯的權杖：401
	c := newClient(t, l)
	if _, resp, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(l.Origin, "https")+"/ws/v1/device",
		&websocket.DialOptions{HTTPClient: c.http, HTTPHeader: http.Header{"Authorization": {"Bearer chd_wrong"}}}); err == nil || resp.StatusCode != 401 {
		t.Fatal("錯的權杖要 401")
	}

	// Prove 之前不能呼叫其他方法
	p, observed := deviceDial(t, l, token)
	if err := p.Call(context.Background(), syncproto.MManifest, struct{}{}, nil); syncproto.ErrorCode(err) != "not_proven" {
		t.Fatalf("交握前要 not_proven：%v", err)
	}
	// 電腦看到的 SPKI 和伺服器這條連線的不同（中間人）：拒絕
	if _, _, err := hello(t, p, dev, syncproto.B64(make([]byte, 32))); syncproto.ErrorCode(err) != syncproto.CloseSpki {
		t.Fatalf("SPKI 不符要拒絕：%v", err)
	}

	// 正常的 Hello；hubSig 以釘選的身分驗得過
	p, observed = deviceDial(t, l, token)
	hr, nd, err := hello(t, p, dev, observed)
	if err != nil {
		t.Fatal(err)
	}
	if syncproto.CheckHubIdentity(l.id.SPKI(), hr.HubIdentitySpki, hr.Rotation, dev, nd, hr.NonceS, observed, hr.ServerTime, hr.HubSig) != syncproto.IdentityOK {
		t.Fatal("hubSig 驗不過")
	}
	// 別把金鑰簽的 Prove：拒絕
	evil, _ := syncproto.GenerateKey()
	if err := p.Call(context.Background(), syncproto.MProve, syncproto.ProveRequest{DeviceSig: syncproto.Sign(evil, syncproto.DeviceHelloPayload(dev, hr.NonceS, nd, observed))}, nil); err == nil {
		t.Fatal("偷到權杖但沒有私鑰要過不了 Prove")
	}

	// 正確的 Prove
	p, observed = deviceDial(t, l, token)
	hr, nd, err = hello(t, p, dev, observed)
	if err != nil {
		t.Fatal(err)
	}
	var pr syncproto.ProveResponse
	if err := p.Call(context.Background(), syncproto.MProve, syncproto.ProveRequest{DeviceSig: syncproto.Sign(key, syncproto.DeviceHelloPayload(dev, hr.NonceS, nd, observed))}, &pr); err != nil {
		t.Fatalf("Prove：%v", err)
	}
	var man syncproto.ManifestResponse
	if err := p.Call(context.Background(), syncproto.MManifest, struct{}{}, &man); err != nil {
		t.Fatal(err)
	}
	// 上傳清單與項目，伺服器的摘要要和電腦算的一樣
	if err := p.Call(context.Background(), syncproto.MConversations, syncproto.ConversationsPublish{Items: []syncproto.ConvSummary{{ID: "c1", AccountID: "a1", Provider: "Claude", Title: "測試"}}}, nil); err != nil {
		t.Fatal(err)
	}
	hdr, comp := json.RawMessage(`{"permission":"Ask"}`), json.RawMessage(`{"queue":[]}`)
	item, _ := json.Marshal(map[string]any{"html": "<p>hi</p>", "id": "i1", "kind": "User", "seq": 1}) // 電腦送的一定是 json.Marshal 過的（< 已跳脫）
	if err := p.Call(context.Background(), syncproto.MConvSync, syncproto.ConvSync{ConversationID: "c1", Reset: true, Header: hdr, Composer: comp, Items: []json.RawMessage{item}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Call(context.Background(), syncproto.MManifest, struct{}{}, &man); err != nil {
		t.Fatal(err)
	}
	want := syncproto.ConvDigest(syncproto.MetaHash(hdr, comp), []syncproto.ItemRef{{ID: "i1", Hash: syncproto.HashBytes(item)}})
	if man.Conversations["c1"] != want {
		t.Fatalf("伺服器的摘要 %s，電腦算的 %s", man.Conversations["c1"], want)
	}
	if err := p.Call(context.Background(), syncproto.MConvSync, syncproto.ConvSync{ConversationID: "nope"}, nil); syncproto.ErrorCode(err) != "unknown_conversation" {
		t.Fatalf("不在清單的對話：%v", err)
	}

	// 信封：伺服器簽給這條連線的指令，電腦以釘選的身分驗得過；換一條連線（nonceS 不同）就驗不過
	l.gw.mu.Lock()
	conn := l.gw.devices[dev].conn
	l.gw.mu.Unlock()
	if conn == nil || conn.nonceS != hr.NonceS {
		t.Fatal("伺服器沒有登記這條連線")
	}

	// 撤銷：連線被關掉、權杖失效
	if st, _ := owner.post("/api/v1/devices/"+dev+"/revoke", map[string]any{"reason": "compromised"}); st != 200 {
		t.Fatal("撤銷")
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("撤銷後連線沒有被關掉")
	}
	if _, resp, err := websocket.Dial(context.Background(), "wss"+strings.TrimPrefix(l.Origin, "https")+"/ws/v1/device",
		&websocket.DialOptions{HTTPClient: c.http, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}); err == nil || resp.StatusCode != 401 {
		t.Fatal("撤銷後權杖要失效")
	}
}

func TestEnvelopeIssuedToConnection(t *testing.T) {
	l := startHub(t)
	key := l.id.Key()
	conv := strings.Repeat("c", 32)
	ep := int64(1)
	now := time.Now().UnixMilli()
	body := syncproto.EnvelopeBody{Aud: l.cfg.PublicOrigin, CID: syncproto.NewULID(time.Now()), Dev: "d_X", Conn: "N1", Conv: &conv, Epoch: &ep,
		Cmd: json.RawMessage(`{"cmd":"stop","conversationId":"` + conv + `"}`), Created: now, Iat: now, Exp: now + 60000, Issuer: syncproto.Issuer{Kind: "browser"}}
	env, err := syncproto.SignEnvelope(key, body)
	if err != nil {
		t.Fatal(err)
	}
	tgt := syncproto.EnvelopeTarget{Aud: l.cfg.PublicOrigin, Dev: "d_X", Conn: "N1"}
	if v := syncproto.VerifyEnvelope(&env, body.CID, &key.PublicKey, tgt, now, now, true); !v.OK() {
		t.Fatal(v.Detail)
	}
	tgt.Conn = "N2"
	if v := syncproto.VerifyEnvelope(&env, body.CID, &key.PublicKey, tgt, now, now, true); v.Step != syncproto.StepConn {
		t.Fatal("別條連線的信封要拒絕")
	}
}

func TestAdminInboxDrainAndBackup(t *testing.T) {
	l := startHub(t)
	var out bytes.Buffer
	go func() {
		for i := 0; i < 50; i++ {
			l.processInbox()
			time.Sleep(100 * time.Millisecond)
		}
	}()
	if err := inboxCall(l.cfg.DataDir, inboxRequest{Op: "drain", Seconds: 30}, 5*time.Second, &out); err != nil {
		t.Fatal(err)
	}
	if !l.draining() {
		t.Fatal("要在排空中")
	}
	c := newClient(t, l)
	if st, _ := c.get("/healthz"); st != 200 {
		t.Fatal("排空中 healthz 照常")
	}
	if err := inboxCall(l.cfg.DataDir, inboxRequest{Op: "undrain"}, 5*time.Second, &out); err != nil || l.draining() {
		t.Fatal("結束排空")
	}
	if err := inboxCall(l.cfg.DataDir, inboxRequest{Op: "backup"}, 5*time.Second, &out); err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSpace(out.String()[strings.LastIndex(strings.TrimSpace(out.String()), "\n")+1:])
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("備份檔不在：%q", path)
	}
}
