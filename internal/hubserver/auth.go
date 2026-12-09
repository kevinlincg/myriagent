package hubserver

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 擁有者帳號（單一擁有者 admin，帳號密碼登入；設計 14.4）：首次啟動以預設密碼 changeme2026 建立。
// 預設密碼只能用來登入、改密碼：沒改之前不能開網頁版、不能核准配對（知道預設密碼的人什麼都做不了）。
// 忘記密碼：在主機上 `myriagent hub admin reset-owner`（改回預設、撤銷所有瀏覽器工作階段）。

const (
	OwnerUserName      = "admin"
	DefaultPassword    = "changeme2026"
	sessionCookie      = "__Host-myriagent_hub"
	sessionIdle        = 7 * 24 * time.Hour
	sessionAbsolute    = 30 * 24 * time.Hour
	recentAuthWindow   = 5 * time.Minute
	pbkdf2Iterations   = 310000
	minPasswordRunes   = 8
	maxPasswordRunes   = 128
	sessionTouchPeriod = time.Minute
)

// ---- 密碼 ----

func hashPassword(pw string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iterations, 32)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, syncproto.B64(salt), syncproto.B64(key))
}

func checkPassword(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 || iter > 10_000_000 {
		return false
	}
	salt, err1 := syncproto.UnB64(parts[2], 64)
	want, err2 := syncproto.UnB64(parts[3], 64)
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash：帳號不存在時也做一次同樣成本的比對（失敗的回應時間一樣）
var dummyHash = hashPassword("timing-dummy-" + syncproto.RandomToken(""))

// passwordProblem：新密碼的規則（只看長度與控制字元）
func passwordProblem(pw, current string) string {
	n := utf8.RuneCountInString(pw)
	switch {
	case n < minPasswordRunes:
		return "password_too_short"
	case n > maxPasswordRunes:
		return "password_too_long"
	case syncproto.HasControl(pw):
		return "password_invalid"
	case pw == current:
		return "password_unchanged"
	case pw == DefaultPassword:
		return "password_rejected"
	}
	return ""
}

// ensureOwner：沒有擁有者時以預設密碼建立
func (s *Server) ensureOwner() error {
	o, err := s.st.owner()
	if err != nil {
		return err
	}
	if o != nil {
		return nil
	}
	if err := s.st.setOwner(ownerRow{UserName: OwnerUserName, PwHash: hashPassword(DefaultPassword), DefaultPw: true, ChangedAt: time.Now().UnixMilli()}); err != nil {
		return err
	}
	s.st.audit("system", "", "owner.created", OwnerUserName, "ok", nil)
	return nil
}

// ---- 退避（擋暴力猜密碼；不做帳號鎖定，免得任何人都能鎖住擁有者）----

type backoff struct {
	mu   sync.Mutex
	fail map[string]*backoffEntry
}

type backoffEntry struct {
	count int
	until time.Time
	last  time.Time
}

func newBackoff() *backoff { return &backoff{fail: map[string]*backoffEntry{}} }

// enter：還在退避中回剩下的時間
func (b *backoff) enter(key string, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e := b.fail[key]; e != nil && now.Before(e.until) {
		return e.until.Sub(now)
	}
	return 0
}

func (b *backoff) failure(key string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.fail[key]
	if e == nil || now.Sub(e.last) > time.Hour {
		e = &backoffEntry{}
		b.fail[key] = e
	}
	e.count++
	e.last = now
	if e.count >= 5 {
		d := time.Duration(math.Min(math.Pow(2, float64(e.count-5)), 900)) * time.Second
		e.until = now.Add(d)
	}
	if len(b.fail) > 10000 {
		for k, v := range b.fail {
			if now.Sub(v.last) > time.Hour {
				delete(b.fail, k)
			}
		}
	}
}

func (b *backoff) success(key string) {
	b.mu.Lock()
	delete(b.fail, key)
	b.mu.Unlock()
}

// ---- 工作階段 ----

type session struct {
	row    *sessionRow
	idHash string
}

func (s *session) recentAuth(now time.Time) bool {
	return s.row.LastUvAt > 0 && now.Sub(time.UnixMilli(s.row.LastUvAt)) < recentAuthWindow
}

// trustedProxyNets：來自這些位址的連線才採信 X-Forwarded-For（Config.TrustedProxies；沒設就不信任）
var trustedProxyNets atomic.Pointer[[]*net.IPNet]

func parseTrustedProxies(list []string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("trustedProxies 不是 IP 或 CIDR：%q", s)
			}
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("trustedProxies 不是 IP 或 CIDR：%q", s)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

func fromTrustedProxy(host string) bool {
	nets := trustedProxyNets.Load()
	if nets == nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range *nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP：連線的來源位址；來自受信任的反向代理時改用它覆寫的 X-Forwarded-For（取最後一個）
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	if fromTrustedProxy(host) {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
			return ip.String()
		}
	}
	return host
}

// sessionFrom 讀 cookie 的工作階段（沒有、已撤銷、過期回 nil）
func (s *Server) sessionFrom(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" || len(c.Value) > 200 {
		return nil
	}
	h := syncproto.HashToken(c.Value)
	row, err := s.st.session(h)
	if err != nil || row == nil || row.Revoked {
		return nil
	}
	now := time.Now()
	if now.UnixMilli() >= row.IdleExpiresAt || now.UnixMilli() >= row.AbsExpiresAt {
		return nil
	}
	if now.Sub(time.UnixMilli(row.LastSeenAt)) > sessionTouchPeriod {
		idle := now.Add(sessionIdle).UnixMilli()
		if idle > row.AbsExpiresAt {
			idle = row.AbsExpiresAt
		}
		_ = s.st.touchSession(h, now.UnixMilli(), idle, clientIP(r))
		row.LastSeenAt, row.IdleExpiresAt = now.UnixMilli(), idle
	}
	return &session{row: row, idHash: h}
}

func (s *Server) newSession(w http.ResponseWriter, r *http.Request) (*session, error) {
	token := syncproto.RandomToken("")
	now := time.Now()
	row := sessionRow{IDHash: syncproto.HashToken(token), ShortID: syncproto.HashToken(token)[:16], CreatedAt: now.UnixMilli(), LastSeenAt: now.UnixMilli(),
		LastUvAt: now.UnixMilli(), IdleExpiresAt: now.Add(sessionIdle).UnixMilli(), AbsExpiresAt: now.Add(sessionAbsolute).UnixMilli(),
		IPFirst: clientIP(r), IPLast: clientIP(r), UserAgent: truncate(r.UserAgent(), 300)}
	if err := s.st.insertSession(row); err != nil {
		return nil, err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
		MaxAge: int(sessionAbsolute / time.Second)})
	return &session{row: &row, idHash: row.IDHash}, nil
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
}

// ---- API 的共用 ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"error": code})
}

func tooMany(w http.ResponseWriter, d time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(d.Seconds()))))
	apiError(w, http.StatusTooManyRequests, "rate_limited")
}

// sameOrigin：改狀態的請求要帶 X-Myriagent-Csrf: 1，Origin 要是本站（表單與其他網站的 fetch 都過不了）
func sameOrigin(r *http.Request) bool {
	if r.Header.Get("X-Myriagent-Csrf") != "1" {
		return false
	}
	origin := r.Header.Get("Origin")
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	return origin != "" && strings.EqualFold(origin, scheme+"://"+r.Host)
}

func readBody(r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(nil, r.Body, 64<<10)
	return json.NewDecoder(r.Body).Decode(v) == nil
}

// ownerAPI 包住擁有者的 API：要工作階段；改狀態的要同源檢查；recent 為真時要 5 分鐘內輸入過密碼；changed 為真時預設密碼不能用
func (s *Server) ownerAPI(recent, changed bool, f func(w http.ResponseWriter, r *http.Request, ss *session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && !sameOrigin(r) {
			apiError(w, http.StatusForbidden, "forbidden_origin")
			return
		}
		ss := s.sessionFrom(r)
		if ss == nil {
			apiError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		if changed && s.defaultPassword() {
			apiError(w, http.StatusForbidden, "password_change_required")
			return
		}
		if recent && !ss.recentAuth(time.Now()) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "step_up_required", "stepUp": true})
			return
		}
		f(w, r, ss)
	}
}

func (s *Server) defaultPassword() bool {
	o, err := s.st.owner()
	return err != nil || o == nil || o.DefaultPw
}

// ---- 端點 ----

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apiError(w, http.StatusMethodNotAllowed, "method")
		return
	}
	if !sameOrigin(r) {
		apiError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	key := "ip:" + clientIP(r)
	if d := s.guard.enter(key, time.Now()); d > 0 {
		tooMany(w, d)
		return
	}
	var body struct{ UserName, Password string }
	if !readBody(r, &body) {
		apiError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	o, err := s.st.owner()
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	known := o != nil && strings.EqualFold(strings.TrimSpace(body.UserName), o.UserName)
	hash := dummyHash
	if known {
		hash = o.PwHash
	}
	ok := checkPassword(hash, body.Password) && known
	if !ok {
		s.guard.failure(key, time.Now())
		s.st.audit("anonymous", clientIP(r), "auth.login", "", "denied", map[string]any{"ua": truncate(r.UserAgent(), 120)})
		apiError(w, http.StatusUnauthorized, "login_failed")
		return
	}
	s.guard.success(key)
	if old := s.sessionFrom(r); old != nil {
		_, _ = s.st.revokeSession(old.idHash)
	}
	if _, err := s.newSession(w, r); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.st.audit("owner", clientIP(r), "auth.login", OwnerUserName, "ok", map[string]any{"ua": truncate(r.UserAgent(), 120)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "role": "owner", "defaultPassword": o.DefaultPw})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, ss *session) {
	_, _ = s.st.revokeSession(ss.idHash)
	clearSessionCookie(w)
	s.gw.sessionRevoked(ss.idHash)
	s.st.audit("owner", clientIP(r), "auth.logout", "", "ok", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, ss *session) {
	now := time.Now()
	until := ss.row.LastUvAt + recentAuthWindow.Milliseconds()
	writeJSON(w, http.StatusOK, map[string]any{
		"name": OwnerUserName, "role": "owner", "serverDomain": s.cfg.Domain, "defaultPassword": s.defaultPassword(),
		"session": map[string]any{"id": ss.row.ShortID, "createdAt": ss.row.CreatedAt, "lastUvAt": ss.row.LastUvAt,
			"recentAuth": ss.recentAuth(now), "recentAuthUntil": until, "idleExpiresAt": ss.row.IdleExpiresAt, "absoluteExpiresAt": ss.row.AbsExpiresAt},
	})
}

func (s *Server) handleStepUp(w http.ResponseWriter, r *http.Request, ss *session) {
	key := "sess:" + ss.idHash
	if d := s.guard.enter(key, time.Now()); d > 0 {
		tooMany(w, d)
		return
	}
	var body struct{ Password string }
	_ = readBody(r, &body)
	o, err := s.st.owner()
	if err != nil || o == nil || !checkPassword(o.PwHash, body.Password) {
		s.guard.failure(key, time.Now())
		s.st.audit("owner", clientIP(r), "auth.stepup", "", "denied", nil)
		apiError(w, http.StatusForbidden, "password_failed")
		return
	}
	s.guard.success(key)
	now := time.Now().UnixMilli()
	if err := s.st.markUserVerified(ss.idHash, now); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.st.audit("owner", clientIP(r), "auth.stepup", "", "ok", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recentAuthUntil": now + recentAuthWindow.Milliseconds()})
}

// handlePassword：改密碼要目前的密碼；成功後撤銷其他所有瀏覽器工作階段（這個保留，並算一次近期驗證）
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request, ss *session) {
	key := "sess:" + ss.idHash
	if d := s.guard.enter(key, time.Now()); d > 0 {
		tooMany(w, d)
		return
	}
	var body struct{ CurrentPassword, NewPassword string }
	_ = readBody(r, &body)
	o, err := s.st.owner()
	if err != nil || o == nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !checkPassword(o.PwHash, body.CurrentPassword) {
		s.guard.failure(key, time.Now())
		s.st.audit("owner", clientIP(r), "auth.password", OwnerUserName, "denied", map[string]any{"reason": "current_password"})
		apiError(w, http.StatusForbidden, "password_failed")
		return
	}
	s.guard.success(key)
	if p := passwordProblem(body.NewPassword, body.CurrentPassword); p != "" {
		apiError(w, http.StatusBadRequest, p)
		return
	}
	if err := s.st.setOwner(ownerRow{UserName: o.UserName, PwHash: hashPassword(body.NewPassword), DefaultPw: false, ChangedAt: time.Now().UnixMilli()}); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	_ = s.st.markUserVerified(ss.idHash, time.Now().UnixMilli())
	n, _ := s.st.revokeAllSessionsExcept(ss.idHash)
	s.gw.sessionsRevokedExcept(ss.idHash)
	s.gw.passwordStateChanged()
	s.st.audit("owner", clientIP(r), "auth.password", OwnerUserName, "ok", map[string]any{"revokedSessions": n})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revokedSessions": n})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request, ss *session) {
	rows, err := s.st.activeSessions(time.Now().UnixMilli())
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	list := []map[string]any{}
	for _, x := range rows {
		list = append(list, map[string]any{"id": x.ShortID, "current": x.IDHash == ss.idHash, "createdAt": x.CreatedAt, "lastSeenAt": x.LastSeenAt,
			"ipFirst": x.IPFirst, "ipLast": x.IPLast, "userAgent": x.UserAgent})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": list})
}

func (s *Server) handleSessionRevoke(w http.ResponseWriter, r *http.Request, ss *session) {
	id := r.PathValue("id")
	row, err := s.st.sessionByShort(id)
	if err != nil || row == nil || row.Revoked {
		apiError(w, http.StatusNotFound, "session_not_found")
		return
	}
	_, _ = s.st.revokeSession(row.IDHash)
	s.gw.sessionRevoked(row.IDHash)
	self := row.IDHash == ss.idHash
	if self {
		clearSessionCookie(w)
	}
	s.st.audit("owner", clientIP(r), "session.revoked", id, "ok", map[string]any{"self": self})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "self": self})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request, ss *session) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.st.auditList(limit)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": rows})
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
