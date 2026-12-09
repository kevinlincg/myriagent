package hubserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Server 是 myriagent hub：多台電腦同步、網頁版、配對與遠端操作的伺服器（對應 C# 的 src/MyriagentHub）
type Server struct {
	cfg     *Config
	st      *store
	id      *identity
	gw      *gateway
	tracker *spkiTracker

	guard     *backoff
	pairLimit *ipLimiter
	pairMu    sync.Mutex

	drainUntil atomic.Int64 // 排空中到這個時間（毫秒；0＝沒有）
	started    time.Time
	lock       *os.File
}

// New 開資料庫、讀身分金鑰、建擁有者（第一次）與記憶體狀態
func New(cfg *Config) (*Server, error) {
	if err := cfg.finish(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	st, err := openStore(filepath.Join(cfg.DataDir, "hub.db"))
	if err != nil {
		return nil, err
	}
	id, err := loadIdentity(cfg.DataDir, true)
	if err != nil {
		_ = st.close()
		return nil, fmt.Errorf("讀伺服器身分金鑰失敗：%w", err)
	}
	if st.kvGet("instanceId") == "" {
		_ = st.kvSet("instanceId", randomNonce()[:22])
	}
	if nets, err := parseTrustedProxies(cfg.TrustedProxies); err == nil {
		trustedProxyNets.Store(&nets)
	}
	s := &Server{cfg: cfg, st: st, id: id, tracker: newSpkiTracker(), guard: newBackoff(), pairLimit: newIPLimiter(30), started: time.Now()}
	if err := s.ensureOwner(); err != nil {
		_ = st.close()
		return nil, err
	}
	gw, err := newGateway(s)
	if err != nil {
		_ = st.close()
		return nil, err
	}
	s.gw = gw
	return s, nil
}

// Close 停掉背景工作、關資料庫
func (s *Server) Close() error {
	s.gw.close()
	return s.st.close()
}

// Handler 是全部的 HTTP 路由
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("GET /api/v1/auth/me", s.ownerAPI(false, false, s.handleMe))
	mux.HandleFunc("POST /api/v1/auth/logout", s.ownerAPI(false, false, s.handleLogout))
	mux.HandleFunc("POST /api/v1/auth/password", s.ownerAPI(false, false, s.handlePassword))
	mux.HandleFunc("POST /api/v1/auth/stepup", s.ownerAPI(false, false, s.handleStepUp))
	mux.HandleFunc("GET /api/v1/sessions", s.ownerAPI(false, false, s.handleSessions))
	mux.HandleFunc("POST /api/v1/sessions/{id}/revoke", s.ownerAPI(true, false, s.handleSessionRevoke))
	mux.HandleFunc("GET /api/v1/audit", s.ownerAPI(true, false, s.handleAudit))
	mux.HandleFunc("/api/v1/pair/start", s.handlePairStart)
	mux.HandleFunc("/api/v1/pair/token", s.handlePairToken)
	mux.HandleFunc("GET /api/v1/pair/pending", s.ownerAPI(false, true, s.handlePairPending))
	mux.HandleFunc("POST /api/v1/pair/approve", s.ownerAPI(true, true, s.handlePairDecide(true)))
	mux.HandleFunc("POST /api/v1/pair/deny", s.ownerAPI(false, false, s.handlePairDecide(false)))
	mux.HandleFunc("GET /api/v1/trust", s.ownerAPI(false, false, s.handleTrust))
	mux.HandleFunc("POST /api/v1/devices/{id}/revoke", s.ownerAPI(true, true, s.handleDeviceRevoke))
	mux.HandleFunc("POST /api/v1/devices/{id}/remove", s.ownerAPI(true, true, s.handleDeviceRemove))
	for _, r := range routes {
		mux.HandleFunc(r.pattern, r.make(s))
	}
	mux.HandleFunc("/ws/v1/device", s.handleDeviceWS)
	mux.HandleFunc("/ws/v1/browser", s.handleBrowserWS)
	mux.HandleFunc("/app", s.handleApp)
	mux.HandleFunc("/app/", s.handleApp)
	mux.HandleFunc("/", s.handleRoot)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.cfg.Version, "build": s.cfg.Build, "draining": s.draining(),
		"uptimeSec": int(time.Since(s.started).Seconds())})
}

// ---- 排空（換版前：不收新連線、請電腦晚點再連）----

func (s *Server) draining() bool {
	u := s.drainUntil.Load()
	return u != 0 && time.Now().UnixMilli() < u
}

// Drain 開始排空 d 這麼久（0＝結束排空）：新的裝置與瀏覽器連線一律拒絕，已連上的電腦收到 draining 通知後斷線
func (s *Server) Drain(d time.Duration) {
	if d <= 0 {
		s.drainUntil.Store(0)
		return
	}
	s.drainUntil.Store(time.Now().Add(d).UnixMilli())
	s.gw.mu.Lock()
	for _, dev := range s.gw.devices {
		if dev.conn != nil {
			dev.conn.enqueue("Notice", map[string]any{"kind": "shutdown", "text": "伺服器正在更新，稍後自動重新連線"})
			go dev.conn.peer.Close(4002, "draining")
		}
	}
	for bc := range s.gw.browsers {
		go bc.peer.Close(4002, "draining")
	}
	s.gw.mu.Unlock()
}

// ---- 監聽 ----

// Serve 依設定監聽到 ctx 結束（收到結束訊號時先排空再關）
func (s *Server) Serve(ctx context.Context) error {
	tlsCfg, mgr, err := tlsSetup(s.cfg, s.tracker)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("聽 %s 失敗：%w（Linux 上要 CAP_NET_BIND_SERVICE 才能用 443；安裝腳本的 systemd 單元已設定）", s.cfg.Listen, err)
	}
	return s.serveOn(ctx, ln, tlsCfg, mgr != nil)
}

func (s *Server) httpServer(tlsCfg *tls.Config) *http.Server {
	return &http.Server{
		Handler:           s.Handler(),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		ConnContext:       connContext,
		ConnState: func(c net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				if tc, ok := c.(*tls.Conn); ok {
					s.tracker.forget(tc.NetConn())
				}
			}
		},
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}, // 不用 HTTP/2（WebSocket 走 HTTP/1.1）
		ErrorLog:     log.New(filteredLog{}, "", 0),
	}
}

func (s *Server) serveOn(ctx context.Context, ln net.Listener, tlsCfg *tls.Config, acme bool) error {
	srv := s.httpServer(tlsCfg)
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(tls.NewListener(ln, tlsCfg)) }()
	var redirect *http.Server
	if s.cfg.HTTPRedirect != "" {
		redirect = &http.Server{Addr: s.cfg.HTTPRedirect, ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, s.cfg.PublicOrigin+r.URL.RequestURI(), http.StatusMovedPermanently)
		})}
		go func() {
			if err := redirect.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("http 轉址（%s）沒有啟動：%v", s.cfg.HTTPRedirect, err)
			}
		}()
	}
	go s.maintenance(ctx)
	log.Printf("myriagent hub %s（%s）：%s，對外 %s，TLS %s，伺服器身分指紋 %s", s.cfg.Version, s.cfg.Build, ln.Addr(), s.cfg.PublicOrigin,
		s.cfg.TLSMode, s.id.Fingerprint())
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	log.Printf("收到結束訊號：排空後停止")
	s.Drain(time.Duration(s.cfg.DrainSeconds) * time.Second)
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	if redirect != nil {
		_ = redirect.Shutdown(sctx)
	}
	return nil
}

// maintenance：每分鐘清掉過期的工作階段與配對；處理主控台的請求（admin-inbox）
func (s *Server) maintenance(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	n := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.processInbox()
		n++
		if n%60 == 0 {
			now := time.Now().UnixMilli()
			s.st.pruneSessions(now)
			s.st.prunePairings(now)
		}
	}
}

// filteredLog：TLS 交握失敗之類的雜訊（掃描器）只留一行
type filteredLog struct{}

func (filteredLog) Write(p []byte) (int, error) {
	if len(p) > 300 {
		p = p[:300]
	}
	log.Printf("http：%s", p)
	return len(p), nil
}
