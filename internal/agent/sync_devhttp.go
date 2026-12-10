package agent

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 電腦對伺服器的 HTTP（/api/v1/device/*；14.3「協商與權杖」，C# 的 Sync/DeviceHttpClient.cs、AccessTokenHolder.cs、AccessTokenRules.cs）：
//   - 一律帶存取權杖 cha_（Bearer），不帶長效的 chd_。權杖以裝置 hub 的 RefreshAccessToken 換（連上之後馬上換一次），
//     收到後滿 13 分鐘（單調時鐘，不比 expiresAt 與本機牆鐘）換新；連線換了就重拿（權杖屬於那條連線）。
//   - 收到 401 而權杖還是送出時那一個：換一次、再送一次，第二次的結果照回。
//   - TLS 同裝置 hub 的連線（配對時信任的憑證）；不自動轉址、不帶 cookie、不帶 Origin。

var errNoDeviceToken = errors.New("沒有可用的存取權杖（同步沒有連線或伺服器不支援媒體）")

type devHTTP struct {
	mu     sync.Mutex
	conn   *syncConn
	token  string
	issued time.Time // 收到時的時間（time.Time 帶單調時鐘）

	client    *http.Client
	clientKey string
}

var devHTTPs sync.Map // *syncer → *devHTTP

func (s *syncer) devHTTP() *devHTTP {
	if v, ok := devHTTPs.Load(s); ok {
		return v.(*devHTTP)
	}
	v, _ := devHTTPs.LoadOrStore(s, &devHTTP{})
	return v.(*devHTTP)
}

// accessTokenUsable（AccessTokenRules.IsUsable）：cha_ 開頭、≤256 字、只有可印的 ASCII
func accessTokenUsable(t string) bool {
	if len(t) <= len(syncproto.AccessTokenPrefix) || len(t) > 256 || !strings.HasPrefix(t, syncproto.AccessTokenPrefix) {
		return false
	}
	for i := 0; i < len(t); i++ {
		if t[i] < 0x21 || t[i] > 0x7e {
			return false
		}
	}
	return true
}

// accessRefreshAfter：收到權杖之後多久就換（15−2＝13 分鐘）
var accessRefreshAfter = syncproto.AccessTokenRefreshAfter * time.Minute

func init() {
	// 連上之後馬上換一個權杖（相當於 C# 在 Prove 回應裡拿到的那個）；伺服器不支援時不影響同步
	registerSyncOnline(func(ctx context.Context, s *syncer, conn *syncConn) error {
		_, _ = s.devHTTP().get(ctx, s, conn, false)
		return nil
	})
}

// get：目前這條連線的權杖；沒有、連線換了、滿 13 分鐘或 force 時以 RefreshAccessToken 換新
func (d *devHTTP) get(ctx context.Context, s *syncer, conn *syncConn, force bool) (string, error) {
	if conn == nil {
		s.mu.Lock()
		conn = s.conn
		s.mu.Unlock()
	}
	if conn == nil {
		return "", errNoDeviceToken
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !force && d.conn == conn && d.token != "" && time.Since(d.issued) < accessRefreshAfter {
		return d.token, nil
	}
	var resp syncproto.AccessTokenResponse
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := conn.peer.Call(cctx, syncproto.MRefreshAccessToken, struct{}{}, &resp)
	cancel()
	if err != nil || !accessTokenUsable(resp.AccessToken) {
		d.conn, d.token = nil, ""
		return "", errNoDeviceToken
	}
	d.conn, d.token, d.issued = conn, resp.AccessToken, time.Now()
	return d.token, nil
}

// httpClient：照配對的 TLS 設定（憑證續期不影響：不比 SPKI）；不轉址、不帶 cookie
func (d *devHTTP) httpClient(cfg *syncConfig) (*http.Client, error) {
	key := cfg.Server + "\x00" + cfg.CAPEM + "\x00" + map[bool]string{true: "1", false: "0"}[cfg.InsecureTLS]
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client != nil && d.clientKey == key {
		return d.client, nil
	}
	tc, err := syncTLS(cfg.CAPEM, cfg.InsecureTLS, nil)
	if err != nil {
		return nil, err
	}
	d.client = &http.Client{
		Transport:     &http.Transport{TLSClientConfig: tc, ResponseHeaderTimeout: 60 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	d.clientKey = key
	return d.client, nil
}

// deviceDo 送一個 /api/v1/device/* 請求（build 每次都要建新的請求，401 重送時再呼叫一次）
func (s *syncer) deviceDo(ctx context.Context, build func(origin string) (*http.Request, error)) (*http.Response, error) {
	s.mu.Lock()
	if s.cfg == nil {
		s.mu.Unlock()
		return nil, errNoDeviceToken
	}
	cfg := *s.cfg
	s.mu.Unlock()
	d := s.devHTTP()
	client, err := d.httpClient(&cfg)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		tok, err := d.get(ctx, s, nil, false)
		if err != nil {
			return nil, err
		}
		req, err := build(strings.TrimRight(cfg.Server, "/"))
		if err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized || attempt > 0 {
			return resp, nil
		}
		resp.Body.Close()
		// 權杖還是送出時那一個才換（別的請求可能已經換過）
		d.mu.Lock()
		same := d.token == tok
		if same {
			d.token = ""
		}
		d.mu.Unlock()
	}
}
