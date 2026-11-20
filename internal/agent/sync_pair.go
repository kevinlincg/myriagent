package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 配對（docs/sync-protocol.md 第 2 節）：產生裝置金鑰 → POST /api/v1/pair/start 拿配對碼 → 畫面顯示配對碼、網址與這台的指紋 →
// 每 interval 秒輪詢 /api/v1/pair/token → 核准後驗證回應（deviceId 的形狀、伺服器身分公鑰是 P-256）才寫進 sync/。
// 伺服器身分公鑰在這裡第一次釘選（首次信任）；之後每條連線都以它驗 hubSig。

// syncTLS 是連 hub 的 TLS 設定：預設照系統的憑證庫驗；自簽的 hub 要給它的憑證（PEM），或明確允許不驗（開發用）。
// 不驗憑證時配對那一刻會被中間人騙（首次信任），配對之後的連線靠釘選的伺服器身分與 SPKI 綁定，不靠憑證鏈。
func syncTLS(caPEM string, insecure bool, observed func(spkiDER []byte)) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, errors.New("伺服器憑證（MYRIAGENT_HUB_CA）不是 PEM")
		}
		cfg.RootCAs = pool
	}
	cfg.InsecureSkipVerify = insecure
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("伺服器沒有送憑證")
		}
		if observed != nil {
			observed(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
		}
		return nil
	}
	return cfg, nil
}

func syncHTTPClient(caPEM string, insecure bool) (*http.Client, error) {
	tc, err := syncTLS(caPEM, insecure, nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: tc, ForceAttemptHTTP2: false}}, nil
}

func syncPost(ctx context.Context, client *http.Client, url string, body, out any) (int, string, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	var raw map[string]any
	data := new(bytes.Buffer)
	_, _ = data.ReadFrom(http.MaxBytesReader(nil, resp.Body, 1<<20))
	_ = json.Unmarshal(data.Bytes(), &raw)
	code, _ := raw["error"].(string)
	if resp.StatusCode == 200 && out != nil {
		if err := json.Unmarshal(data.Bytes(), out); err != nil {
			return resp.StatusCode, "", err
		}
	}
	return resp.StatusCode, code, nil
}

// syncUserName：這台的使用者名稱（配對與 Hello 帶的 windowsUser／userName）
func syncUserName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

// startPairing：開始配對（已配對就忽略）
func (s *syncer) startPairing(server, name, caFile string) {
	origin, err := syncproto.NormalizeOrigin(server)
	if err != nil || !strings.HasPrefix(origin, "https://") {
		s.h.mu.Lock()
		s.h.broadcast(map[string]any{"type": "toast", "level": "error", "text": "Hub 網址要是 https://主機（不能帶路徑）"})
		s.h.mu.Unlock()
		return
	}
	if name == "" {
		name = machineName()
	}
	if clean := syncproto.CleanLabel(name, syncproto.MaxDeviceNameRunes); clean != "" {
		name = clean
	} else {
		name = "Myriagent"
	}
	caPEM := ""
	if caFile == "" {
		caFile = os.Getenv("MYRIAGENT_HUB_CA")
	}
	if caFile != "" {
		b, err := os.ReadFile(caFile)
		if err != nil {
			s.failPairing(origin, "讀不到伺服器憑證："+err.Error())
			return
		}
		caPEM = string(b)
	}
	insecure := os.Getenv("MYRIAGENT_HUB_INSECURE_TLS") == "1"
	s.mu.Lock()
	if s.cfg != nil {
		s.mu.Unlock()
		return
	}
	if s.pairing != nil && s.pairing.cancel != nil {
		s.pairing.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.pairing = &syncPairing{server: origin, cancel: cancel}
	s.state, s.detail = "pairing", "正在向伺服器取得配對碼…"
	s.mu.Unlock()
	s.pushStatus()
	go s.runPairing(ctx, origin, name, caPEM, insecure)
}

func (s *syncer) failPairing(server, msg string) {
	s.mu.Lock()
	if s.pairing == nil {
		s.pairing = &syncPairing{server: server}
	}
	s.pairing.err = msg
	s.state, s.detail = "pairing", msg
	s.mu.Unlock()
	s.pushStatus()
}

func (s *syncer) cancelPairing() {
	s.mu.Lock()
	p := s.pairing
	s.pairing = nil
	if s.cfg == nil {
		s.state, s.detail = "", ""
	}
	s.mu.Unlock()
	if p != nil && p.cancel != nil {
		p.cancel()
	}
	if p != nil {
		s.h.mu.Lock()
		s.h.broadcast(map[string]any{"type": "sync", "sync": s.statusViewNoLock()})
		s.h.mu.Unlock()
	}
}

// statusViewNoLock：呼叫者持有 h.mu 時用（s.mu 照順序在 h.mu 之後拿）
func (s *syncer) statusViewNoLock() map[string]any { return s.statusView() }

var pairErrors = map[string]string{
	"expired_token":    "配對碼已過期，請重新配對",
	"access_denied":    "已拒絕：擁有者在網頁拒絕了這次配對",
	"invalid_grant":    "這次配對已失效，請重新配對",
	"too_many_pending": "伺服器上等待核准的配對太多，請稍後再試",
	"protocol":         "伺服器的版本不支援這一版的程式",
	"invalid_request":  "伺服器不接受這次配對（這台的金鑰已經配對過？）",
	"rate_limited":     "嘗試太頻繁，請稍後再試",
}

func (s *syncer) runPairing(ctx context.Context, server, name, caPEM string, insecure bool) {
	client, err := syncHTTPClient(caPEM, insecure)
	if err != nil {
		s.failPairing(server, err.Error())
		return
	}
	key, err := syncproto.GenerateKey()
	if err != nil {
		s.failPairing(server, err.Error())
		return
	}
	spki := syncproto.SPKI(&key.PublicKey)
	var start syncproto.PairStartResponse
	status, code, err := syncPost(ctx, client, server+"/api/v1/pair/start", syncproto.PairStartRequest{DeviceName: name, MachineName: machineName(),
		WindowsUser: syncUserName(), DevicePubKey: spki, KeyStorage: syncproto.KeyStorageSoftware, AppVersion: Version, ProtocolVersion: syncproto.ProtocolVersion}, &start)
	if err != nil || status != 200 {
		msg := pairErrors[code]
		if msg == "" {
			msg = fmt.Sprintf("連不上伺服器（%v）", orErr(err, status))
		}
		s.failPairing(server, msg)
		return
	}
	s.mu.Lock()
	if s.pairing == nil || s.pairing.server != server {
		s.mu.Unlock()
		return
	}
	s.key = key
	s.pairing.userCode, s.pairing.uri, s.pairing.uriComplete = start.UserCode, start.VerificationURI, start.VerificationURIComplete
	s.pairing.expiresAt = time.Now().Add(time.Duration(start.ExpiresIn) * time.Second).UnixMilli()
	s.detail = "在 Hub 的網頁核准這台電腦（對照指紋）"
	s.mu.Unlock()
	s.pushStatus()

	interval := time.Duration(start.Interval) * time.Second
	if interval <= 0 {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(time.Duration(start.ExpiresIn)*time.Second + 30*time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		var tok syncproto.PairTokenResponse
		status, code, err := syncPost(ctx, client, server+"/api/v1/pair/token", syncproto.PairTokenRequest{DeviceCode: start.DeviceCode}, &tok)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue // 網路暫時不通：繼續輪詢
		}
		switch {
		case status == 200:
			s.finishPairing(server, name, caPEM, insecure, &tok)
			return
		case code == "authorization_pending":
		case code == "slow_down":
			interval += 5 * time.Second
		default:
			msg := pairErrors[code]
			if msg == "" {
				msg = fmt.Sprintf("配對失敗（%s）", orErr(nil, status))
			}
			s.failPairing(server, msg)
			return
		}
	}
	s.failPairing(server, pairErrors["expired_token"])
}

func orErr(err error, status int) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("HTTP %d", status)
}

// finishPairing：驗證全部通過才保存（任何一步失敗都不保存、回到未配對）
func (s *syncer) finishPairing(server, name, caPEM string, insecure bool, tok *syncproto.PairTokenResponse) {
	if !syncproto.IsDeviceID(tok.DeviceID) || len(tok.DeviceToken) < 10 || !strings.HasPrefix(tok.DeviceToken, "chd_") {
		s.failPairing(server, "伺服器的回應不合格，沒有保存")
		return
	}
	if _, err := syncproto.ParseSPKI(tok.HubIdentitySpki); err != nil {
		s.failPairing(server, "伺服器身分公鑰不合格，沒有保存")
		return
	}
	if tok.ServerOrigin != "" {
		if o, err := syncproto.NormalizeOrigin(tok.ServerOrigin); err != nil || o != server {
			s.failPairing(server, "伺服器回報的網址（"+tok.ServerOrigin+"）和配對用的不同：請用伺服器設定的網址配對")
			return
		}
	}
	s.mu.Lock()
	if s.pairing == nil || s.pairing.server != server {
		s.mu.Unlock()
		return
	}
	local := s.local
	if local.RemoteControlLevel == "" {
		local.RemoteControlLevel = "Off"
	}
	s.cfg = &syncConfig{Server: server, DeviceID: tok.DeviceID, DeviceName: name, HubSpki: tok.HubIdentitySpki, CAPEM: caPEM, InsecureTLS: insecure, Local: local}
	s.token = tok.DeviceToken
	dir := syncDir(s.root)
	_ = os.MkdirAll(dir, 0o700)
	err := os.WriteFile(filepath.Join(dir, "device-key.pem"), syncproto.MarshalPrivateKey(s.key), 0o600)
	if err == nil {
		s.saveTokenLocked()
		s.saveConfigLocked()
	}
	s.pairing = nil
	s.mu.Unlock()
	if err != nil {
		s.failPairing(server, "寫不進同步資料："+err.Error())
		return
	}
	s.startConnection()
}
