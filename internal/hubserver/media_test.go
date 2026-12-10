package hubserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// putUpload 以擁有者的身分 PUT /api/v1/uploads/{id}；csrf=false 時不帶同源標頭
func (c *client) putUpload(id string, body []byte, csrf bool, chunked bool) (int, map[string]any) {
	c.t.Helper()
	var rd io.Reader = bytes.NewReader(body)
	if chunked {
		rd = io.MultiReader(bytes.NewReader(body)) // 不知道長度：Content-Length 是 -1
	}
	req, _ := http.NewRequest("PUT", c.l.Origin+"/api/v1/uploads/"+id, rd)
	if csrf {
		req.Header.Set("X-Myriagent-Csrf", "1")
		req.Header.Set("Origin", c.l.Origin)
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

func shaHex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestMediaUploadRules(t *testing.T) {
	defer SetMediaLimitsForTest(64, 0)()
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()

	body := []byte("hello 上傳")
	if st, m := owner.putUpload("up_1", body, true, false); st != 201 || m["sha256"] != shaHex(body) || m["size"] != float64(len(body)) {
		t.Fatalf("新的上傳要 201：%d %v", st, m)
	}
	if st, _ := owner.putUpload("up_1", body, true, false); st != 200 {
		t.Fatalf("同 id 同內容要 200：%d", st)
	}
	if st, m := owner.putUpload("up_1", []byte("HELLO 上傳"), true, false); st != 409 || m["error"] != "conflict" {
		t.Fatalf("同 id 不同內容要 409：%d %v", st, m)
	}
	if st, _ := owner.putUpload("up_1", []byte("short"), true, false); st != 409 {
		t.Fatalf("同 id 宣告的大小不同要 409：%d", st)
	}
	if st, m := owner.putUpload("bad.id", body, true, false); st != 400 || m["error"] != "invalid" {
		t.Fatalf("不合格的 id 要 400：%d %v", st, m)
	}
	if st, _ := owner.putUpload("up_2", body, false, false); st != 403 {
		t.Fatalf("沒有同源標頭要 403：%d", st)
	}
	if st, _ := newClient(t, l).putUpload("up_2", body, true, false); st != 401 {
		t.Fatalf("沒登入要 401：%d", st)
	}
	// 上限 64 位元組：宣告超過、或不知道長度而實際超過都是 413，而且不留登記
	big := bytes.Repeat([]byte("x"), 65)
	if st, m := owner.putUpload("up_big", big, true, false); st != 413 || m["error"] != "too_large" {
		t.Fatalf("宣告超過上限要 413：%d %v", st, m)
	}
	if st, _ := owner.putUpload("up_big", big, true, true); st != 413 {
		t.Fatalf("串流超過上限要 413：%d", st)
	}
	if st, _ := owner.putUpload("up_big", bytes.Repeat([]byte("x"), 64), true, true); st != 201 {
		t.Fatalf("剛好等於上限要收：%d", st)
	}

	// tryVerify：完成、沒過期、大小與雜湊相符才過
	u := mediaOf(l.Server).uploads
	ok := syncproto.UploadClaim{UploadID: "up_1", Name: "a.txt", Size: int64(len(body)), Sha256: shaHex(body)}
	if !u.tryVerify([]syncproto.UploadClaim{ok}) {
		t.Fatal("完成的上傳要驗得過")
	}
	bad := ok
	bad.Size++
	if u.tryVerify([]syncproto.UploadClaim{ok, bad}) {
		t.Fatal("大小不符要驗不過")
	}
	bad = ok
	bad.Sha256 = strings.Repeat("0", 64)
	if u.tryVerify([]syncproto.UploadClaim{bad}) {
		t.Fatal("雜湊不符要驗不過")
	}
	if u.tryVerify([]syncproto.UploadClaim{{UploadID: "nope", Name: "x", Size: 1, Sha256: ok.Sha256}}) {
		t.Fatal("沒有的上傳要驗不過")
	}
	u.mu.Lock()
	u.now = func() time.Time { return time.Now().Add(uploadLifetime) }
	u.mu.Unlock()
	if u.tryVerify([]syncproto.UploadClaim{ok}) {
		t.Fatal("滿 24 小時的上傳要驗不過")
	}
	u.mu.Lock()
	u.now = time.Now
	u.mu.Unlock()

	// 重啟後載回
	u2 := newUploadRegistry(l.Server)
	if !u2.tryVerify([]syncproto.UploadClaim{ok}) {
		t.Fatal("重啟後要載回沒過期的上傳")
	}
}

// provenDevice：配對一台假電腦並完成 Hello／Prove，回連線、電腦 id 與長效權杖
func mediaProvenDevice(t *testing.T, l *Local, owner *client) (*syncproto.Peer, string, string) {
	t.Helper()
	dev, token, key := pairDevice(t, l, owner)
	p, observed := deviceDial(t, l, token)
	if err := p.Call(context.Background(), syncproto.MRefreshAccessToken, struct{}{}, nil); syncproto.ErrorCode(err) != "not_proven" {
		t.Fatalf("Prove 之前不能換存取權杖：%v", err)
	}
	hr, nd, err := hello(t, p, dev, observed)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Call(context.Background(), syncproto.MProve, syncproto.ProveRequest{DeviceSig: syncproto.Sign(key, syncproto.DeviceHelloPayload(dev, hr.NonceS, nd, observed))}, nil); err != nil {
		t.Fatal(err)
	}
	return p, dev, token
}

func refreshAccess(t *testing.T, p *syncproto.Peer) string {
	t.Helper()
	var r syncproto.AccessTokenResponse
	if err := p.Call(context.Background(), syncproto.MRefreshAccessToken, struct{}{}, &r); err != nil {
		t.Fatal(err)
	}
	if !syncproto.IsAccessTokenWellFormed(r.AccessToken) || r.ExpiresAt < time.Now().Add(14*time.Minute).UnixMilli() {
		t.Fatalf("存取權杖不對：%v", r)
	}
	return r.AccessToken
}

func (c *client) deviceGet(path, bearer string) (int, []byte) {
	c.t.Helper()
	req, _ := http.NewRequest("GET", c.l.Origin+path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestMediaDeviceAccessToken(t *testing.T) {
	defer SetMediaLimitsForTest(1<<20, 0)()
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	body := []byte("給電腦下載的檔")
	if st, _ := owner.putUpload("u1", body, true, false); st != 201 {
		t.Fatal("上傳")
	}
	p, dev, chd := mediaProvenDevice(t, l, owner)
	tok := refreshAccess(t, p)
	path := "/api/v1/device/blobs/" + shaHex(body)
	anon := newClient(t, l)

	if st, b := anon.deviceGet(path, tok); st != 200 || string(b) != string(body) {
		t.Fatalf("有效的存取權杖要拿得到：%d %q", st, b)
	}
	if st, _ := anon.deviceGet(path, ""); st != 401 {
		t.Fatalf("沒有權杖要 401：%d", st)
	}
	if st, _ := anon.deviceGet(path, chd); st != 401 {
		t.Fatalf("長效的裝置權杖 chd_ 不能用在 HTTP 裝置端點：%d", st)
	}
	if st, _ := anon.deviceGet(path, syncproto.AccessTokenPrefix+strings.Repeat("A", 43)); st != 401 {
		t.Fatalf("不認得的存取權杖要 401：%d", st)
	}
	if st, _ := anon.deviceGet("/api/v1/device/blobs/"+strings.Repeat("0", 64), tok); st != 404 {
		t.Fatalf("不是上傳的 blob 要 404：%d", st)
	}
	// 過期（15 分鐘）
	a := mediaOf(l.Server).access
	a.mu.Lock()
	a.now = func() time.Time { return time.Now().Add(accessTokenLifetime) }
	a.mu.Unlock()
	if st, _ := anon.deviceGet(path, tok); st != 401 {
		t.Fatalf("過期的存取權杖要 401：%d", st)
	}
	a.mu.Lock()
	a.now = func() time.Time { return time.Now().Add(accessTokenLifetime - time.Minute) }
	a.mu.Unlock()
	if st, _ := anon.deviceGet(path, tok); st != 200 {
		t.Fatalf("還沒過期的存取權杖要收：%d", st)
	}
	a.mu.Lock()
	a.now = time.Now
	a.mu.Unlock()

	// 每台最多留 2 個：換新兩次之後最早的那個失效
	t2 := refreshAccess(t, p)
	if st, _ := anon.deviceGet(path, tok); st != 200 {
		t.Fatal("換新後上一個還要能用")
	}
	t3 := refreshAccess(t, p)
	if st, _ := anon.deviceGet(path, tok); st != 401 {
		t.Fatal("換新兩次後最早的要失效")
	}
	if st, _ := anon.deviceGet(path, t2); st != 200 {
		t.Fatal("上一個還要能用")
	}

	// 撤銷：權杖一併失效
	if st, _ := owner.post("/api/v1/devices/"+dev+"/revoke", map[string]any{"reason": "compromised"}); st != 200 {
		t.Fatal("撤銷")
	}
	if st, _ := anon.deviceGet(path, t3); st != 401 {
		t.Fatalf("撤銷後存取權杖要失效：%d", st)
	}
}
