package syncproto

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// 交握（docs/sync-protocol.md 第 3 節）：每條連線都完整走一次 Hello／Prove。
//   hubSig    = Sign(伺服器身分私鑰, "myriagent-hub-hello-v1\n{deviceId}\n{nonceD}\n{nonceS}\n{observedSpkiSha256}\n{serverTime}")
//   deviceSig = Sign(裝置私鑰,       "myriagent-device-hello-v1\n{deviceId}\n{nonceS}\n{nonceD}\n{observedSpkiSha256}")
// observedSpkiSha256 是電腦在 TLS 交握看到的葉憑證 SPKI 的雜湊，伺服器以這條連線實際用的憑證比對：
// 中間人轉送簽章過不了（簽進去的是中間人的憑證），所以交握之後的安全性不靠 TLS 的憑證鏈。

const (
	HubHelloPurpose    = "myriagent-hub-hello-v1"
	DeviceHelloPurpose = "myriagent-device-hello-v1"
	HubRotationPurpose = "myriagent-hub-rotate-v1"
	// ProtocolVersion 是這一版的同步協定（Go 版自己的線上格式，不和 C# 的 SignalR 版互通）
	ProtocolVersion = 1
	NonceBytes      = 32
)

// HubHelloPayload 是伺服器在 HelloResponse 簽的內容
func HubHelloPayload(deviceID, nonceD, nonceS, observedSpki string, serverTime int64) []byte {
	return []byte(strings.Join([]string{HubHelloPurpose, deviceID, nonceD, nonceS, observedSpki, strconv.FormatInt(serverTime, 10)}, "\n"))
}

// DeviceHelloPayload 是電腦在 Prove 簽的內容
func DeviceHelloPayload(deviceID, nonceS, nonceD, observedSpki string) []byte {
	return []byte(strings.Join([]string{DeviceHelloPurpose, deviceID, nonceS, nonceD, observedSpki}, "\n"))
}

// RotationPayload 是身分金鑰輪換的聲明（舊私鑰簽）
func RotationPayload(oldSpki, newSpki string) []byte {
	return []byte(strings.Join([]string{HubRotationPurpose, oldSpki, newSpki}, "\n"))
}

// IsNonce：32 位元組的 base64url
func IsNonce(s string) bool {
	b, err := UnB64(s, NonceBytes)
	return err == nil && len(b) == NonceBytes
}

// IdentityCheck 是電腦檢查 HelloResponse 的結果
type IdentityCheck int

const (
	IdentityInvalid IdentityCheck = iota
	IdentityOK
	IdentityRotated
	IdentityNeedsLocalConfirmation
)

// Rotation 是身分金鑰輪換的聲明
type Rotation struct {
	OldSpki string `json:"oldSpki"`
	NewSpki string `json:"newSpki"`
	Sig     string `json:"sig"`
}

// CheckHubIdentity（HandshakeRules.CheckHubIdentity）：一律以電腦自己看到的 SPKI 雜湊與自己送的 nonceD 驗。
//   - OK：宣稱的身分＝釘選的、hubSig 驗得過
//   - Rotated：宣稱的是新公鑰、rotation 由釘選的那把簽、hubSig 以新公鑰驗得過（電腦改釘新公鑰）
//   - NeedsLocalConfirmation：換了金鑰但沒有可信的輪換聲明，而對方確實持有新金鑰（停止重試、請使用者與伺服器主控台比對）
//   - Invalid：其他（簽章不符、nonceS 格式不對…）
func CheckHubIdentity(pinned, claimed string, rot *Rotation, deviceID, nonceD, nonceS, observed string, serverTime int64, hubSig string) IdentityCheck {
	if !IsNonce(nonceS) || claimed == "" {
		return IdentityInvalid
	}
	payload := HubHelloPayload(deviceID, nonceD, nonceS, observed, serverTime)
	if !VerifySPKI(claimed, payload, hubSig) {
		return IdentityInvalid
	}
	if claimed == pinned {
		return IdentityOK
	}
	if rot != nil && rot.OldSpki == pinned && rot.NewSpki == claimed && VerifySPKI(pinned, RotationPayload(rot.OldSpki, rot.NewSpki), rot.Sig) {
		return IdentityRotated
	}
	return IdentityNeedsLocalConfirmation
}

// IsClockSkewed：伺服器時間與本機差超過 2 分鐘（只警告）
func IsClockSkewed(serverTime int64, local time.Time) bool {
	d := local.UnixMilli() - serverTime
	return d > 120000 || d < -120000
}

// ServerClock 以 Hello 送出與收到回應的單調時鐘推算伺服器時間（ServerClockRules.HelloClock，D4）：
// 電腦判斷信封的時間一律用這個，不用自己的牆上時鐘
type ServerClock struct {
	ServerTime int64     // HelloResponse.serverTime
	Sent       time.Time // 送出 Hello（帶單調時鐘）
	Received   time.Time // 收到回應
}

// MaxRttMs：往返超過 30 秒的推算不可用；HelloClockMaxAge：推算 12 小時後不再用
const (
	MaxRttMs         = 30000
	HelloClockMaxAge = 12 * time.Hour
)

// Bounds 回現在的伺服器時間的下界與上界（毫秒；下界捨去、上界進位）；不可用時 ok 為 false
func (c ServerClock) Bounds(now time.Time) (lower, upper int64, ok bool) {
	if c.Sent.IsZero() || c.Received.IsZero() {
		return 0, 0, false
	}
	rtt := c.Received.Sub(c.Sent)
	if rtt < 0 || rtt > MaxRttMs*time.Millisecond {
		return 0, 0, false
	}
	sinceRecv := now.Sub(c.Received)
	if sinceRecv < 0 || sinceRecv > HelloClockMaxAge {
		return 0, 0, false
	}
	sinceSent := now.Sub(c.Sent)
	lo := float64(c.ServerTime) + math.Floor(float64(sinceRecv)/float64(time.Millisecond))
	hi := float64(c.ServerTime) + math.Ceil(float64(sinceSent)/float64(time.Millisecond))
	if lo > math.MaxInt64/2 || hi > math.MaxInt64/2 {
		return 0, 0, false
	}
	return int64(lo), int64(hi), true
}
