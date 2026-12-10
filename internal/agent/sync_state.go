package agent

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 多電腦同步（電腦這一端；對應 C# 的 src/Myriagent/Sync）：配對、和 myriagent hub 的連線、上傳帳戶與對話、執行伺服器簽發的遠端指令。
// 資料在 <資料夾>/sync/：device.json（伺服器網址、deviceId、釘選的伺服器身分、本機的遠端政策）、device-key.pem（裝置私鑰）、
// device-token（裝置權杖），都是 0600。中樞的狀態在 h.mu，同步自己的狀態在 syncer.mu；鎖的順序一律先 h.mu 再 syncer.mu。

// syncLocal 是這台的本機同步設定（只能在這台改；預設不允許遠端操作）
type syncLocal struct {
	Paused                bool   `json:"paused"`
	RemotePaused          bool   `json:"remotePaused"`
	RemoteControlLevel    string `json:"remoteControlLevel"`
	AllowRemoteFullAccess bool   `json:"allowRemoteFullAccess"`
	NotifyRemoteActions   bool   `json:"notifyRemoteActions"`
}

// syncConfig 是 sync/device.json
type syncConfig struct {
	Server      string    `json:"server"`
	DeviceID    string    `json:"deviceId"`
	DeviceName  string    `json:"deviceName"`
	HubSpki     string    `json:"hubSpki"`
	CAPEM       string    `json:"caPem,omitempty"`       // 自簽的 hub：配對時給的憑證（MYRIAGENT_HUB_CA）
	InsecureTLS bool      `json:"insecureTls,omitempty"` // 開發用：配對時明確允許不驗憑證（MYRIAGENT_HUB_INSECURE_TLS=1）
	Local       syncLocal `json:"local"`
}

type syncPairing struct {
	userCode, uri, uriComplete string
	expiresAt                  int64
	err                        string
	cancel                     context.CancelFunc
	server                     string
}

// syncer 是一台電腦的同步元件（每個 Hub 一個）
type syncer struct {
	h    *Hub
	root string

	mu        sync.Mutex
	cfg       *syncConfig
	key       *ecdsa.PrivateKey
	token     string
	state     string // pairing、connecting、online、offline、paused、stopped
	detail    string
	pairing   *syncPairing
	confirm   string // 要本機確認的新伺服器身分（SPKI）
	lastSync  int64
	clockSkew *int64
	stopConn  context.CancelFunc
	retry     chan struct{}
	conn      *syncConn
	local     syncLocal // 未配對時的本機設定（配對後存進 cfg）

	pub syncPublisher
	rem syncRemote
}

var syncers sync.Map // *Hub → *syncer

func syncerOf(h *Hub) *syncer {
	if v, ok := syncers.Load(h); ok {
		return v.(*syncer)
	}
	return nil
}

func init() {
	registerStartHook(func(h *Hub) { startSyncer(h) })
	registerInitField("edition", func(h *Hub, v *View) any { return nil })
	registerInitField("remote", func(h *Hub, v *View) any {
		s := syncerOf(h)
		if s == nil {
			return nil
		}
		st := s.statusView()
		if st == nil {
			return nil
		}
		return map[string]any{"mode": "desktop", "deviceId": st["deviceId"], "devices": rosterDevices(h), "sync": st}
	})
	registerCommand("syncPair", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil {
			go s.startPairing(str(msg, "server"), str(msg, "deviceName"), str(msg, "ca"))
		}
	})
	registerCommand("syncCancelPair", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil {
			go s.cancelPairing()
		}
	})
	registerCommand("syncUnpair", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil {
			go s.unpair()
		}
	})
	registerCommand("syncPause", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil {
			p, ok := msg["paused"].(bool)
			if ok {
				go s.setPaused(p)
			}
		}
	})
	registerCommand("syncRetry", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil {
			s.retryNow()
		}
	})
	registerCommand("syncConfirm", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil && str(msg, "kind") == "hubIdentity" {
			go s.confirmIdentity(str(msg, "fingerprint"))
		}
	})
	registerCommand("syncSetPolicy", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if s := syncerOf(h); s != nil {
			go s.setPolicy(msg)
		}
	})
}

func syncDir(root string) string { return filepath.Join(root, "sync") }

func startSyncer(h *Hub) {
	s := &syncer{h: h, root: h.root, retry: make(chan struct{}, 1), local: syncLocal{RemoteControlLevel: "Off", NotifyRemoteActions: true}}
	s.pub.init()
	s.rem.init(s)
	syncers.Store(h, s)
	cfg, key, token := loadSyncConfig(h.root)
	if cfg == nil {
		return
	}
	s.mu.Lock()
	s.cfg, s.key, s.token = cfg, key, token
	s.mu.Unlock()
	s.rem.loadSeen()
	s.startConnection()
}

func loadSyncConfig(root string) (*syncConfig, *ecdsa.PrivateKey, string) {
	dir := syncDir(root)
	b, err := os.ReadFile(filepath.Join(dir, "device.json"))
	if err != nil {
		return nil, nil, ""
	}
	var cfg syncConfig
	if json.Unmarshal(b, &cfg) != nil || !syncproto.IsDeviceID(cfg.DeviceID) || cfg.HubSpki == "" || cfg.Server == "" {
		return nil, nil, ""
	}
	kb, err := os.ReadFile(filepath.Join(dir, "device-key.pem"))
	if err != nil {
		return nil, nil, ""
	}
	key, err := syncproto.ParsePrivateKey(kb)
	if err != nil {
		return nil, nil, ""
	}
	tb, err := os.ReadFile(filepath.Join(dir, "device-token"))
	if err != nil {
		return nil, nil, ""
	}
	if cfg.Local.RemoteControlLevel == "" {
		cfg.Local.RemoteControlLevel = "Off"
	}
	return &cfg, key, strings.TrimSpace(string(tb))
}

// saveConfigLocked 寫 device.json（持有 s.mu）
func (s *syncer) saveConfigLocked() {
	if s.cfg == nil {
		return
	}
	writeJSON(filepath.Join(syncDir(s.root), "device.json"), s.cfg)
}

func (s *syncer) saveTokenLocked() {
	_ = os.MkdirAll(syncDir(s.root), 0o700)
	tmp := filepath.Join(syncDir(s.root), "device-token.tmp")
	if os.WriteFile(tmp, []byte(s.token+"\n"), 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(syncDir(s.root), "device-token"))
	}
}

func (s *syncer) localLocked() syncLocal {
	if s.cfg != nil {
		return s.cfg.Local
	}
	return s.local
}

// policy 是回報給伺服器的政策（遠端暫停時是 Off）
func (s *syncer) policyLocked() syncproto.Policy {
	l := s.localLocked()
	level := l.RemoteControlLevel
	if l.RemotePaused || level == "" {
		level = "Off"
	}
	return syncproto.Policy{RemoteControlLevel: level, AllowRemoteFullAccess: l.AllowRemoteFullAccess && level == "Control"}
}

// statusView 是網頁的 SyncStatus（未配對也沒在配對時是 nil）
func (s *syncer) statusView() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *syncer) statusLocked() map[string]any {
	if s.cfg == nil && s.pairing == nil {
		return nil
	}
	st := map[string]any{"state": s.state, "detail": nilIfEmpty(s.detail), "pending": s.pub.pendingCount(), "lastSyncAt": nil, "clockSkewMs": nil,
		"deviceId": nil, "deviceFingerprint": nil, "hubFingerprint": nil, "pairing": nil, "confirm": nil, "remoteSupported": true, "peer": s.conn != nil && s.conn.features[syncproto.FeaturePeer]}
	l := s.localLocked()
	st["local"] = map[string]any{"paused": l.Paused, "remotePaused": l.RemotePaused, "remoteControlLevel": orDefault(l.RemoteControlLevel, "Off"),
		"allowRemoteFullAccess": l.AllowRemoteFullAccess, "notifyRemoteActions": l.NotifyRemoteActions}
	if s.lastSync > 0 {
		st["lastSyncAt"] = s.lastSync
	}
	if s.clockSkew != nil {
		st["clockSkewMs"] = *s.clockSkew
	}
	if s.key != nil {
		st["deviceFingerprint"] = syncproto.Fingerprint(syncproto.SPKI(&s.key.PublicKey))
	}
	if s.cfg != nil {
		st["server"] = s.cfg.Server
		st["deviceId"] = s.cfg.DeviceID
		st["hubFingerprint"] = syncproto.AnchorFingerprint(s.cfg.HubSpki)
	}
	if p := s.pairing; p != nil {
		st["server"] = p.server
		st["pairing"] = map[string]any{"userCode": p.userCode, "verificationUri": p.uri, "verificationUriComplete": p.uriComplete,
			"expiresAt": p.expiresAt, "error": nilIfEmpty(p.err), "openable": strings.HasPrefix(p.uriComplete, p.server+"/#pair")}
	}
	if s.confirm != "" {
		st["confirm"] = map[string]any{"kind": "hubIdentity", "fingerprint": syncproto.AnchorFingerprint(s.confirm)}
	}
	return st
}

// setState 改狀態並通知網頁（不持有任何鎖時呼叫）
func (s *syncer) setState(state, detail string) {
	s.mu.Lock()
	s.state, s.detail = state, detail
	s.mu.Unlock()
	s.pushStatus()
}

// pushStatus 送 sync 給所有網頁（不持有任何鎖時呼叫）
func (s *syncer) pushStatus() {
	st := s.statusView()
	s.h.mu.Lock()
	s.h.broadcast(map[string]any{"type": "sync", "sync": st})
	s.h.refreshSyncPolicyHeaders()
	s.h.mu.Unlock()
}

func (s *syncer) retryNow() {
	select {
	case s.retry <- struct{}{}:
	default:
	}
}

func (s *syncer) setPaused(p bool) {
	s.mu.Lock()
	if s.cfg == nil {
		s.mu.Unlock()
		return
	}
	s.cfg.Local.Paused = p
	s.saveConfigLocked()
	s.mu.Unlock()
	if p {
		s.stopConnection()
		s.setState("paused", "")
	} else {
		s.startConnection()
	}
}

func (s *syncer) setPolicy(msg map[string]any) {
	s.mu.Lock()
	l := s.localLocked()
	if v, ok := msg["remoteControlLevel"].(string); ok && (v == "Off" || v == "View" || v == "Control") {
		l.RemoteControlLevel = v
	}
	if v, ok := msg["allowRemoteFullAccess"].(bool); ok {
		l.AllowRemoteFullAccess = v
	}
	if raw, ok := msg["notifyRemoteActions"]; ok {
		v, isBool := raw.(bool)
		if !isBool {
			s.mu.Unlock()
			return
		}
		l.NotifyRemoteActions = v
	}
	if s.cfg != nil {
		s.cfg.Local = l
		s.saveConfigLocked()
	} else {
		s.local = l
	}
	s.mu.Unlock()
	s.pub.markState()
	s.pushStatus()
}

// unpair：刪除權杖與信任資料、停止同步（本機的帳戶與對話不動；伺服器上的這台要到網頁撤銷）
func (s *syncer) unpair() {
	s.cancelPairing()
	s.stopConnection()
	s.mu.Lock()
	if s.cfg != nil {
		s.local = s.cfg.Local
	}
	s.cfg, s.token, s.confirm = nil, "", ""
	s.mu.Unlock()
	dir := syncDir(s.root)
	for _, f := range []string{"device.json", "device-token", "device-key.pem", "commands-seen.json"} {
		_ = os.Remove(filepath.Join(dir, f))
	}
	s.mu.Lock()
	s.key = nil
	s.mu.Unlock()
	s.h.mu.Lock()
	s.h.broadcast(map[string]any{"type": "sync", "sync": nil})
	s.h.refreshSyncPolicyHeaders()
	s.h.mu.Unlock()
}

// confirmIdentity：使用者比對過伺服器主控台的指紋之後改釘新的伺服器身分
func (s *syncer) confirmIdentity(fp string) {
	s.mu.Lock()
	if s.confirm == "" || s.cfg == nil || syncproto.AnchorFingerprint(s.confirm) != fp {
		s.mu.Unlock()
		return
	}
	s.cfg.HubSpki = s.confirm
	s.confirm = ""
	s.saveConfigLocked()
	s.mu.Unlock()
	s.startConnection()
}

func (s *syncer) shutdownWait(d time.Duration) {
	s.stopConnection()
	time.Sleep(d)
}
