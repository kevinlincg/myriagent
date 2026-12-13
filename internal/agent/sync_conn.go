package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 和 hub 的連線（docs/sync-protocol.md 第 3、10、12 節）：wss://伺服器/ws/v1/device，Authorization: Bearer chd_…；
// 每次連上都完整走一次 Hello／Prove：電腦以自己在 TLS 交握看到的憑證 SPKI 與自己送的 nonceD 驗 hubSig（釘選的伺服器身分），
// 再以裝置私鑰簽 Prove。斷線照 0、1、2、5、10、30 秒退避重連；權杖被撤銷、伺服器身分換了要本機確認時停止重試。

var syncBackoff = []time.Duration{0, time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}

// syncConn 是一條交握完成的連線
type syncConn struct {
	s        *syncer
	peer     *syncproto.Peer
	deviceID string
	nonceS   string
	clock    syncproto.ServerClock
	features map[string]bool // Hello 雙方都宣告的功能；交握後唯讀
}

func (c *syncConn) HandleCall(context.Context, string, json.RawMessage) (any, error) {
	return nil, syncproto.CodeError("invalid")
}

func (c *syncConn) HandleMsg(ctx context.Context, method string, data json.RawMessage) {
	switch method {
	case syncproto.MCommand:
		go c.s.rem.handle(c, data)
	case syncproto.MNotice:
		var n syncproto.Notice
		_ = json.Unmarshal(data, &n)
		log.Printf("同步：伺服器通知 %s %s", n.Kind, n.Text)
	default:
		if f := syncMsgHandlers[method]; f != nil {
			f(c.s, c, data)
		}
	}
}

func (s *syncer) startConnection() {
	s.mu.Lock()
	if s.stopConn != nil {
		s.stopConn()
		s.stopConn = nil
	}
	if s.cfg == nil {
		s.mu.Unlock()
		return
	}
	if s.cfg.Local.Paused {
		s.state, s.detail = "paused", ""
		s.mu.Unlock()
		s.pushStatus()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stopConn = cancel
	s.state, s.detail = "connecting", ""
	s.mu.Unlock()
	s.pushStatus()
	go s.connLoop(ctx)
}

func (s *syncer) stopConnection() {
	s.mu.Lock()
	if s.stopConn != nil {
		s.stopConn()
		s.stopConn = nil
	}
	s.mu.Unlock()
}

// syncFatal：停止重試的錯誤（權杖撤銷、要本機確認新的伺服器身分、協定不支援）
type syncFatal struct{ msg string }

func (e syncFatal) Error() string { return e.msg }

func (s *syncer) connLoop(ctx context.Context) {
	attempt := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := s.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		var fatal syncFatal
		if errors.As(err, &fatal) {
			s.setState("stopped", fatal.msg)
			return
		}
		if time.Since(began) > time.Minute {
			attempt = 0
		}
		delay := syncBackoff[min(attempt, len(syncBackoff)-1)]
		attempt++
		detail := "伺服器連不上"
		if err != nil {
			detail = "連線中斷：" + err.Error()
		}
		if delay > 0 {
			detail += fmt.Sprintf("，%d 秒後重試", int(delay.Seconds()))
		}
		s.setState("offline", detail)
		select {
		case <-ctx.Done():
			return
		case <-s.retry:
		case <-time.After(delay):
		}
		s.setState("connecting", "")
	}
}

func (s *syncer) connectOnce(ctx context.Context) error {
	s.mu.Lock()
	if s.cfg == nil {
		s.mu.Unlock()
		return syncFatal{"沒有配對"}
	}
	cfg := *s.cfg
	token, key := s.token, s.key
	s.mu.Unlock()

	var observed string
	tc, err := syncTLS(cfg.CAPEM, cfg.InsecureTLS, func(der []byte) { observed = syncproto.SpkiSHA256(der) })
	if err != nil {
		return syncFatal{err.Error()}
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	url := "wss://" + strings.TrimPrefix(cfg.Server, "https://") + "/ws/v1/device"
	ws, resp, err := websocket.Dial(dctx, url, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}},
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return syncFatal{"這台的權杖已撤銷或失效：請在設定頁解除配對後重新配對"}
		}
		return err
	}
	ws.SetReadLimit(16 << 20)
	conn := &syncConn{s: s, deviceID: cfg.DeviceID}
	conn.peer = syncproto.NewPeer(ws, conn)
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = conn.peer.Run(runCtx) }()
	defer conn.peer.Close(websocket.StatusNormalClosure, "bye")

	// Hello
	nb := make([]byte, syncproto.NonceBytes)
	_, _ = rand.Read(nb)
	nonceD := syncproto.B64(nb)
	s.mu.Lock()
	policy := s.policyLocked()
	s.mu.Unlock()
	hello := syncproto.HelloRequest{ProtocolVersion: syncproto.ProtocolVersion, DeviceID: cfg.DeviceID, BootID: bootID, AppVersion: Version,
		MachineName: machineName(), UserName: syncUserName(), NonceD: nonceD, ObservedSpkiSHA256: observed, Policy: policy,
		Features: syncproto.Features()}
	var hr syncproto.HelloResponse
	sent := time.Now()
	hctx, hcancel := context.WithTimeout(ctx, 30*time.Second)
	err = conn.peer.Call(hctx, syncproto.MHello, hello, &hr)
	hcancel()
	recv := time.Now()
	if err != nil {
		switch syncproto.ErrorCode(err) {
		case "protocol":
			return syncFatal{"伺服器不支援這一版的程式：請更新"}
		case "draining":
			return errors.New("伺服器正在更新")
		}
		return err
	}
	if err := s.checkHello(&cfg, &hr, nonceD, observed); err != nil {
		return err
	}
	if syncproto.IsClockSkewed(hr.ServerTime, recv) {
		skew := recv.UnixMilli() - hr.ServerTime
		s.mu.Lock()
		s.clockSkew = &skew
		s.mu.Unlock()
	}
	// Prove
	var pr syncproto.ProveResponse
	pctx, pcancel := context.WithTimeout(ctx, 30*time.Second)
	err = conn.peer.Call(pctx, syncproto.MProve, syncproto.ProveRequest{DeviceSig: syncproto.Sign(key, syncproto.DeviceHelloPayload(cfg.DeviceID, hr.NonceS, nonceD, observed))}, &pr)
	pcancel()
	if err != nil {
		if syncproto.ErrorCode(err) == syncproto.CloseRevoked {
			return syncFatal{"這台已在伺服器上撤銷：請重新配對"}
		}
		return err
	}
	if strings.HasPrefix(pr.TokenRotation, "chd_") {
		s.mu.Lock()
		s.token = pr.TokenRotation
		s.saveTokenLocked()
		s.mu.Unlock()
	}
	conn.features = make(map[string]bool)
	for _, offered := range hello.Features {
		for _, accepted := range hr.Features {
			if offered == accepted {
				conn.features[offered] = true
			}
		}
	}
	conn.nonceS = hr.NonceS
	conn.clock = syncproto.ServerClock{ServerTime: hr.ServerTime, Sent: sent, Received: recv}
	s.mu.Lock()
	s.conn = conn
	s.state, s.detail = "online", ""
	s.mu.Unlock()
	s.pushStatus()
	defer func() {
		s.mu.Lock()
		if s.conn == conn {
			s.conn = nil
		}
		s.mu.Unlock()
		s.pushStatus()
	}()
	err = s.publishWithClockRenewal(runCtx, conn)
	if pe := conn.peer.Err(); pe != nil && strings.Contains(pe.Error(), syncproto.CloseRevoked) {
		return syncFatal{"這台已在伺服器上撤銷：請重新配對"}
	}
	return err
}

// bootID：這次啟動的亂數
var bootID = func() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return syncproto.B64(b)
}()

// checkHello 以釘選的伺服器身分、自己看到的 SPKI 與自己送的 nonceD 驗 HelloResponse（第 3 節）；
// 輪換過而有可信聲明時改釘新的身分，沒有聲明時停下來請使用者本機確認，其他一律當成中間人
func (s *syncer) checkHello(cfg *syncConfig, hr *syncproto.HelloResponse, nonceD, observed string) error {
	switch syncproto.CheckHubIdentity(cfg.HubSpki, hr.HubIdentitySpki, hr.Rotation, cfg.DeviceID, nonceD, hr.NonceS, observed, hr.ServerTime, hr.HubSig) {
	case syncproto.IdentityOK:
		return nil
	case syncproto.IdentityRotated:
		s.mu.Lock()
		if s.cfg != nil {
			s.cfg.HubSpki = hr.HubIdentitySpki
			s.saveConfigLocked()
		}
		s.mu.Unlock()
		log.Printf("同步：伺服器身分已輪換，改釘 %s", syncproto.AnchorFingerprint(hr.HubIdentitySpki))
		return nil
	case syncproto.IdentityNeedsLocalConfirmation:
		s.mu.Lock()
		s.confirm = hr.HubIdentitySpki
		s.mu.Unlock()
		return syncFatal{"伺服器的身分金鑰換了：請在 Hub 主機執行 myriagent hub admin status，比對指紋一致才按確認"}
	}
	return errors.New("伺服器身分驗證失敗（簽章不符：可能有中間人）")
}
