package syncproto

import (
	"crypto/rand"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 配對（仿 RFC 8628，docs/sync-protocol.md 第 2 節）：電腦 POST /api/v1/pair/start 拿配對碼，擁有者在瀏覽器（登入、再輸入一次密碼）
// 對照電腦畫面上的指紋後核准，電腦輪詢 /api/v1/pair/token 拿到裝置權杖與伺服器身分公鑰（首次信任，釘選）。

const (
	UserCodeAlphabet   = "BCDFGHJKLMNPQRSTVWXZ"
	UserCodeLength     = 8
	DeviceCodeBytes    = 32
	PairExpiresSeconds = 600
	PairInterval       = 2
	MaxPendingPairs    = 5
	MaxDeviceNameRunes = 60
	MaxDevices         = 256
	KeyStorageSoftware = "software"
	KeyStorageTPM      = "tpm"
)

// PairStartRequest 是 POST /api/v1/pair/start 的內容（windowsUser 沿用 C# 的欄位名，Go 版放作業系統的使用者名稱）
type PairStartRequest struct {
	DeviceName      string `json:"deviceName"`
	MachineName     string `json:"machineName"`
	WindowsUser     string `json:"windowsUser"`
	DevicePubKey    string `json:"devicePubKey"`
	KeyStorage      string `json:"keyStorage"`
	AppVersion      string `json:"appVersion"`
	ProtocolVersion int    `json:"protocolVersion"`
}

// PairStartResponse 是配對碼與輪詢參數
type PairStartResponse struct {
	DeviceCode              string `json:"deviceCode"`
	UserCode                string `json:"userCode"`
	VerificationURI         string `json:"verificationUri"`
	VerificationURIComplete string `json:"verificationUriComplete"`
	ExpiresIn               int    `json:"expiresIn"`
	Interval                int    `json:"interval"`
}

// PairTokenRequest 是輪詢
type PairTokenRequest struct {
	DeviceCode string `json:"deviceCode"`
}

// PairTokenResponse 是核准之後拿到的東西
type PairTokenResponse struct {
	DeviceID        string `json:"deviceId"`
	DeviceToken     string `json:"deviceToken"`
	HubIdentitySpki string `json:"hubIdentitySpki"`
	ServerOrigin    string `json:"serverOrigin"`
}

// NewUserCode 產生 8 字的配對碼（XXXX-XXXX）
func NewUserCode() string {
	b := make([]byte, UserCodeLength)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(UserCodeAlphabet))))
		b[i] = UserCodeAlphabet[n.Int64()]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// NormalizeUserCode：去掉空白與連字號、轉大寫；不是 8 個合法字母回空字串
func NormalizeUserCode(in string) string {
	if len(in) > 32 {
		return ""
	}
	var sb strings.Builder
	for _, c := range in {
		if c == '-' || c == ' ' {
			continue
		}
		u := unicode.ToUpper(c)
		if !strings.ContainsRune(UserCodeAlphabet, u) || sb.Len() == UserCodeLength {
			return ""
		}
		sb.WriteRune(u)
	}
	if sb.Len() != UserCodeLength {
		return ""
	}
	s := sb.String()
	return s[:4] + "-" + s[4:]
}

// NewDeviceCode：32 位元組亂數的 base64url
func NewDeviceCode() string {
	b := make([]byte, DeviceCodeBytes)
	_, _ = rand.Read(b)
	return B64(b)
}

// IsDeviceCode 檢查形狀
func IsDeviceCode(s string) bool {
	b, err := UnB64(s, DeviceCodeBytes)
	return err == nil && len(b) == DeviceCodeBytes
}

// CleanLabel：不可信的顯示名稱去掉控制、格式、行段分隔字元與不合格的 UTF-8，再去頭尾空白；結果是空的或超過 max 字回空字串
// （LabelRules.Clean：去掉而不是整個拒絕，含零寬連接字元的組合 emoji 照樣留得下來）
func CleanLabel(s string, max int) string {
	var sb strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		if r == utf8.RuneError && n <= 1 {
			continue
		}
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			continue
		}
		sb.WriteRune(r)
	}
	out := strings.TrimSpace(sb.String())
	if out == "" || utf8.RuneCountInString(out) > max {
		return ""
	}
	return out
}

// HasControl：有控制字元或不合格的 UTF-8（顯示文字只拒絕這些）
func HasControl(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) {
			return true
		}
	}
	return false
}
