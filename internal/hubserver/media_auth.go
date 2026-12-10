package hubserver

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 裝置的存取權杖（cha_；C# 的 Auth/AccessTokens.cs、DeviceToken.cs 的 AuthenticateAccessToken）：
//   - 電腦 Prove 之後以裝置 hub 的 RefreshAccessToken 換，15 分鐘、綁電腦 id，只給 /api/v1/device/*；電腦滿 13 分鐘就換新。
//   - 只存在記憶體（只存 SHA-256）：伺服器重啟後全部失效，電腦收到 401 就再換一次。
//   - 每台同時有效的最多 2 個（換新時保留上一個：換新前發出的請求還用它），更早的作廢；撤銷、移除電腦時一併作廢。
//   - /api/v1/device/* 只收 cha_：長效的裝置權杖 chd_ 只能用在裝置 hub（WebSocket），帶來 HTTP 一律 401。

const (
	accessTokenLifetime  = syncproto.AccessTokenMinutes * time.Minute
	accessTokenPerDevice = 2
	devicePathPrefix     = "/api/v1/device/"
)

type accessEntry struct {
	deviceID string
	expires  time.Time
	serial   int64
}

type accessTokens struct {
	mu     sync.Mutex
	now    func() time.Time // 測試換成假時鐘
	serial int64
	tokens map[string]accessEntry // SHA-256 → 綁的電腦
}

func newAccessTokens() *accessTokens {
	return &accessTokens{now: time.Now, tokens: map[string]accessEntry{}}
}

// issue 發一個新的權杖；這台只留最新的一個加上這次發的
func (a *accessTokens) issue(deviceID string) syncproto.AccessTokenResponse {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	type mine struct {
		key    string
		serial int64
	}
	var list []mine
	for k, e := range a.tokens {
		switch {
		case !now.Before(e.expires):
			delete(a.tokens, k)
		case e.deviceID == deviceID:
			list = append(list, mine{k, e.serial})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].serial > list[j].serial })
	for i, m := range list {
		if i >= accessTokenPerDevice-1 {
			delete(a.tokens, m.key)
		}
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := syncproto.AccessTokenPrefix + syncproto.B64(b)
	a.serial++
	exp := now.Add(accessTokenLifetime)
	a.tokens[syncproto.HashToken(tok)] = accessEntry{deviceID: deviceID, expires: exp, serial: a.serial}
	return syncproto.AccessTokenResponse{AccessToken: tok, ExpiresAt: exp.UnixMilli()}
}

// validate：有效的權杖回它綁的電腦；過期、不認得回空字串
func (a *accessTokens) validate(tok string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.tokens[syncproto.HashToken(tok)]
	if !ok || !a.now().Before(e.expires) {
		return ""
	}
	return e.deviceID
}

// revokeDevice：撤銷、移除電腦時作廢它的權杖
func (a *accessTokens) revokeDevice(deviceID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, e := range a.tokens {
		if e.deviceID == deviceID {
			delete(a.tokens, k)
		}
	}
}

func init() {
	registerDeviceCall(syncproto.MRefreshAccessToken, func(g *gateway, c *deviceConn, _ json.RawMessage) (any, error) {
		m := mediaOf(g.s)
		resp := m.access.issue(c.id)
		// 撤銷先標記、再中斷連線：落在兩步之間發的權杖在這裡收回
		if !g.deviceUsable(c.id) {
			m.access.revokeDevice(c.id)
			return nil, syncproto.CodeError("not_proven")
		}
		return resp, nil
	})
	registerGoneHook(func(g *gateway, c *deviceConn) {
		if d := g.devices[c.id]; d == nil || d.row.RevokedAt != 0 || d.row.Removed {
			mediaOf(g.s).access.revokeDevice(c.id)
		}
	})
}

// deviceUsable：電腦還在、沒撤銷、沒移除
func (g *gateway) deviceUsable(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.devices[id]
	return d != nil && d.row.RevokedAt == 0 && !d.row.Removed
}

// deviceAuth：/api/v1/device/* 的認證（只收 cha_）；不通過時已回 401，ok=false
func (s *Server) deviceAuth(w http.ResponseWriter, r *http.Request) (string, bool) {
	tok := bearer(r)
	if !strings.HasPrefix(tok, syncproto.AccessTokenPrefix) || !syncproto.IsAccessTokenWellFormed(tok) ||
		!strings.HasPrefix(strings.ToLower(r.URL.Path), devicePathPrefix) {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return "", false
	}
	m := mediaOf(s)
	id := m.access.validate(tok)
	if id == "" {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return "", false
	}
	if !s.gw.deviceUsable(id) {
		m.access.revokeDevice(id)
		apiError(w, http.StatusUnauthorized, "revoked")
		return "", false
	}
	return id, true
}
