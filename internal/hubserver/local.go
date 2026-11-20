package hubserver

import (
	"context"
	"net"
	"path/filepath"
	"time"
)

// Local 是在本機 127.0.0.1 隨機埠跑的 hub（自簽憑證）：測試與端到端工具用，不對外開放
type Local struct {
	*Server
	Origin string // https://127.0.0.1:埠
	CAFile string // 自簽憑證（電腦配對時當成信任的憑證）
	cancel context.CancelFunc
	done   chan struct{}
}

// StartLocal 在 dataDir 啟動一個本機的 hub
func StartLocal(dataDir string) (*Local, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	origin := "https://" + ln.Addr().String()
	cfg := &Config{DataDir: dataDir, Domain: "127.0.0.1", PublicOrigin: origin, Listen: ln.Addr().String(), TLSMode: "self", DrainSeconds: 1,
		Version: "test", Build: "test"}
	s, err := New(cfg)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	tlsCfg, _, err := tlsSetup(cfg, s.tracker)
	if err != nil {
		_ = ln.Close()
		_ = s.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Local{Server: s, Origin: origin, CAFile: filepath.Join(dataDir, "tls", "self.pem"), cancel: cancel, done: make(chan struct{})}
	go func() {
		_ = s.serveOn(ctx, ln, tlsCfg, false)
		close(l.done)
	}()
	return l, nil
}

// Close 停掉伺服器
func (l *Local) Close() {
	l.cancel()
	select {
	case <-l.done:
	case <-time.After(15 * time.Second):
	}
	_ = l.Server.Close()
}

// PairPending 回等待核准的配對碼（測試以它代替擁有者在網頁輸入）
func (l *Local) PairPending() []string {
	rows, err := l.st.db.Query(`SELECT user_code FROM pairings WHERE state='pending'`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			out = append(out, c)
		}
	}
	return out
}
