package hubserver

import (
	"net/http"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 配對（docs/sync-protocol.md 第 2 節）：
//   電腦  POST /api/v1/pair/start  → 配對碼（匿名、每個 IP 有速率限制）
//   電腦  POST /api/v1/pair/token  → 輪詢；核准後拿到裝置權杖 chd_ 與伺服器身分公鑰（只能換一次）
//   擁有者 GET  /api/v1/pair/pending?code=  → 核准頁的內容（含裝置指紋，與電腦畫面對照）
//   擁有者 POST /api/v1/pair/approve {userCode}  → 要 5 分鐘內輸入過密碼、而且已改掉預設密碼
//   擁有者 POST /api/v1/pair/deny {userCode}

// ipLimiter：每個 IP 每分鐘最多 n 次
type ipLimiter struct {
	mu    sync.Mutex
	n     int
	slots map[string][]time.Time
}

func newIPLimiter(n int) *ipLimiter { return &ipLimiter{n: n, slots: map[string][]time.Time{}} }

func (l *ipLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	keep := l.slots[ip][:0]
	for _, t := range l.slots[ip] {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= l.n {
		l.slots[ip] = keep
		return false
	}
	l.slots[ip] = append(keep, now)
	if len(l.slots) > 10000 {
		for k, v := range l.slots {
			if len(v) == 0 || now.Sub(v[len(v)-1]) > time.Minute {
				delete(l.slots, k)
			}
		}
	}
	return true
}

func (s *Server) handlePairStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apiError(w, http.StatusMethodNotAllowed, "method")
		return
	}
	if !s.pairLimit.allow(clientIP(r), time.Now()) {
		tooMany(w, time.Minute)
		return
	}
	var req syncproto.PairStartRequest
	if !readBody(r, &req) {
		apiError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if req.ProtocolVersion != syncproto.ProtocolVersion {
		apiError(w, http.StatusBadRequest, "protocol")
		return
	}
	name := syncproto.CleanLabel(req.DeviceName, syncproto.MaxDeviceNameRunes)
	if name == "" || syncproto.HasControl(req.MachineName) || syncproto.HasControl(req.WindowsUser) || syncproto.HasControl(req.AppVersion) ||
		len(req.MachineName) > 256 || len(req.WindowsUser) > 256 || len(req.AppVersion) > 64 {
		apiError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if _, err := syncproto.ParseSPKI(req.DevicePubKey); err != nil {
		apiError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if req.KeyStorage != syncproto.KeyStorageSoftware && req.KeyStorage != syncproto.KeyStorageTPM {
		req.KeyStorage = syncproto.KeyStorageSoftware
	}
	now := time.Now()
	s.st.prunePairings(now.UnixMilli())
	if n, err := s.st.pendingPairings(now.UnixMilli()); err != nil || n >= syncproto.MaxPendingPairs {
		apiError(w, http.StatusTooManyRequests, "too_many_pending")
		return
	}
	if s.st.pubkeyKnown(req.DevicePubKey) {
		apiError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	deviceCode := syncproto.NewDeviceCode()
	code := syncproto.NewUserCode()
	p := pairingRow{UserCode: code, DeviceCodeHash: syncproto.HashToken(deviceCode), DeviceName: name, MachineName: req.MachineName,
		UserName: req.WindowsUser, PubKey: req.DevicePubKey, KeyStorage: req.KeyStorage, AppVersion: req.AppVersion, IP: clientIP(r),
		CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(syncproto.PairExpiresSeconds * time.Second).UnixMilli(), State: "pending"}
	if err := s.st.insertPairing(p); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.st.audit("anonymous", clientIP(r), "pair.started", code, "ok", map[string]any{"deviceName": name, "fingerprint": syncproto.Fingerprint(req.DevicePubKey)})
	writeJSON(w, http.StatusOK, syncproto.PairStartResponse{DeviceCode: deviceCode, UserCode: code, VerificationURI: s.cfg.PublicOrigin + "/#pair",
		VerificationURIComplete: s.cfg.PublicOrigin + "/#pair=" + code, ExpiresIn: syncproto.PairExpiresSeconds, Interval: syncproto.PairInterval})
}

func (s *Server) handlePairToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apiError(w, http.StatusMethodNotAllowed, "method")
		return
	}
	var req syncproto.PairTokenRequest
	if !readBody(r, &req) || !syncproto.IsDeviceCode(req.DeviceCode) {
		apiError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	p, err := s.st.pairingByDeviceCode(syncproto.HashToken(req.DeviceCode))
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if p == nil {
		apiError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	now := time.Now()
	if now.UnixMilli() >= p.ExpiresAt && p.State != "approved" {
		apiError(w, http.StatusBadRequest, "expired_token")
		return
	}
	switch p.State {
	case "denied":
		apiError(w, http.StatusBadRequest, "access_denied")
		return
	case "consumed":
		apiError(w, http.StatusBadRequest, "invalid_grant")
		return
	case "pending":
		if p.LastPollAt > 0 && now.UnixMilli()-p.LastPollAt < (syncproto.PairInterval*1000)-500 {
			_ = s.st.setPairingPoll(p.UserCode, now.UnixMilli())
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "slow_down", "interval": syncproto.PairInterval + 5})
			return
		}
		_ = s.st.setPairingPoll(p.UserCode, now.UnixMilli())
		apiError(w, http.StatusBadRequest, "authorization_pending")
		return
	}
	// 核准了：發裝置權杖（只能換一次）
	if now.UnixMilli() >= p.ExpiresAt+10*60*1000 {
		apiError(w, http.StatusBadRequest, "expired_token")
		return
	}
	token := syncproto.RandomToken("chd_")
	if err := s.st.setDeviceToken(p.DeviceID, syncproto.HashToken(token), "", 0, now.UnixMilli()); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	_ = s.st.setPairingState(p.UserCode, "consumed", p.DeviceID)
	s.st.audit("device", clientIP(r), "pair.token", p.DeviceID, "ok", nil)
	writeJSON(w, http.StatusOK, syncproto.PairTokenResponse{DeviceID: p.DeviceID, DeviceToken: token, HubIdentitySpki: s.id.SPKI(), ServerOrigin: s.cfg.PublicOrigin})
}

func (s *Server) pairFromQuery(w http.ResponseWriter, code string) *pairingRow {
	norm := syncproto.NormalizeUserCode(code)
	if norm == "" {
		apiError(w, http.StatusNotFound, "not_found")
		return nil
	}
	p, err := s.st.pairingByCode(norm)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return nil
	}
	if p == nil || p.State != "pending" || time.Now().UnixMilli() >= p.ExpiresAt {
		apiError(w, http.StatusNotFound, "not_found")
		return nil
	}
	return p
}

func (s *Server) handlePairPending(w http.ResponseWriter, r *http.Request, ss *session) {
	p := s.pairFromQuery(w, r.URL.Query().Get("code"))
	if p == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"userCode": p.UserCode, "deviceName": p.DeviceName, "machineName": p.MachineName, "windowsUser": p.UserName,
		"keyStorage": p.KeyStorage, "appVersion": p.AppVersion, "ip": p.IP, "createdAt": p.CreatedAt, "expiresAt": p.ExpiresAt,
		"fingerprint": syncproto.Fingerprint(p.PubKey)})
}

func (s *Server) handlePairDecide(approve bool) func(w http.ResponseWriter, r *http.Request, ss *session) {
	return func(w http.ResponseWriter, r *http.Request, ss *session) {
		var body struct{ UserCode string }
		if !readBody(r, &body) {
			apiError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		s.pairMu.Lock()
		defer s.pairMu.Unlock()
		p := s.pairFromQuery(w, body.UserCode)
		if p == nil {
			return
		}
		if !approve {
			_ = s.st.setPairingState(p.UserCode, "denied", "")
			s.st.audit("owner", clientIP(r), "pair.denied", p.UserCode, "ok", map[string]any{"deviceName": p.DeviceName})
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		if s.st.pubkeyKnown(p.PubKey) {
			apiError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if n, err := s.st.deviceCount(); err != nil || n >= syncproto.MaxDevices {
			apiError(w, http.StatusConflict, "too_many_devices")
			return
		}
		id := syncproto.NewDeviceID()
		d := deviceRow{ID: id, Name: p.DeviceName, SignedName: p.DeviceName, MachineName: p.MachineName, UserName: p.UserName, PubKey: p.PubKey,
			KeyStorage: p.KeyStorage, AppVersion: p.AppVersion, CreatedAt: time.Now().UnixMilli()}
		if err := s.st.insertDevice(d); err != nil {
			apiError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		_ = s.st.setPairingState(p.UserCode, "approved", id)
		s.gw.deviceAdded(&d)
		s.st.audit("owner", clientIP(r), "pair.approved", p.UserCode, "ok", map[string]any{"deviceId": id, "deviceName": p.DeviceName,
			"fingerprint": syncproto.Fingerprint(p.PubKey)})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deviceId": id})
	}
}

// ---- 裝置的撤銷、移除（擁有者，要近期驗證）----

func (s *Server) handleDeviceRevoke(w http.ResponseWriter, r *http.Request, ss *session) {
	id := r.PathValue("id")
	var body struct{ Reason string }
	_ = readBody(r, &body)
	if body.Reason != "retired" && body.Reason != "compromised" {
		apiError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	d, err := s.st.device(id)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if d == nil || d.Removed {
		apiError(w, http.StatusNotFound, "not_found")
		return
	}
	if d.RevokedAt != 0 {
		apiError(w, http.StatusConflict, "already_revoked")
		return
	}
	if err := s.st.revokeDevice(id, body.Reason, time.Now().UnixMilli()); err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.gw.deviceRevoked(id)
	s.st.audit("owner", clientIP(r), "device.revoked", id, "ok", map[string]any{"reason": body.Reason})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeviceRemove(w http.ResponseWriter, r *http.Request, ss *session) {
	id := r.PathValue("id")
	d, err := s.st.device(id)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if d == nil {
		apiError(w, http.StatusNotFound, "not_found")
		return
	}
	if d.Removed {
		apiError(w, http.StatusConflict, "already_removed")
		return
	}
	if d.RevokedAt == 0 {
		apiError(w, http.StatusConflict, "not_revoked")
		return
	}
	n, err := s.st.removeDevice(id)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.gw.deviceRemoved(id)
	s.st.audit("owner", clientIP(r), "device.removed", id, "ok", map[string]any{"conversations": n})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "conversations": n})
}

// handleTrust：伺服器身分（給設定頁顯示；本機確認一律以主控台為準）
func (s *Server) handleTrust(w http.ResponseWriter, r *http.Request, ss *session) {
	writeJSON(w, http.StatusOK, map[string]any{"hubIdentitySpki": s.id.SPKI(), "fingerprint": s.id.Fingerprint(), "origin": s.cfg.PublicOrigin})
}

