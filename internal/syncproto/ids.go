// Package syncproto 是 agent（電腦）與 hub（伺服器）共用的同步協定：識別碼、金鑰與指紋、交握簽章、
// 遠端指令的信封、配對、線上訊息的形狀與遠端指令的型錄（對應 C# 的 src/Myriagent.Protocol；規格見 docs/sync-protocol.md）。
// 這裡只放純函式與資料形狀，不碰網路與檔案；兩端以同一份程式判斷，測試也以它當準。
package syncproto

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Crockford 是 Crockford Base32 的字母表（大寫）
const Crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// CrockfordEncode 以大端、每 5 位元一字編碼（最後不足 5 位元補 0），同 C# 的 CrockfordBase32.Encode
func CrockfordEncode(data []byte) string {
	out := make([]byte, 0, (len(data)*8+4)/5)
	buf, bits := 0, 0
	for _, b := range data {
		buf = buf<<8 | int(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out = append(out, Crockford[(buf>>bits)&31])
		}
		buf &= (1 << bits) - 1
	}
	if bits > 0 {
		out = append(out, Crockford[(buf<<(5-bits))&31])
	}
	return string(out)
}

// B64 編碼成 base64url（不加 =）
func B64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// UnB64 嚴格解碼 base64url：只收 URL 字元、不收 =、重新編碼必須等於原文；max>0 時限制解出的位元組數
func UnB64(s string, max int) ([]byte, error) {
	if s == "" {
		return nil, errors.New("空字串")
	}
	if max > 0 && len(s) > (max*4+2)/3 {
		return nil, errors.New("太長")
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, err
	}
	if B64(b) != s {
		return nil, errors.New("不是正規的 base64url")
	}
	return b, nil
}

// NewULID：前 10 字是毫秒時間（48 位元），後 16 字是 80 位元亂數（同網頁 transport-hub.js 的 ulid）
func NewULID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	_, _ = rand.Read(b[6:])
	return ulidString(b)
}

// ulidString：128 位元前面補 2 個 0 位元成 130 位元，每 5 位元一字，共 26 字
func ulidString(b [16]byte) string {
	out := make([]byte, 26)
	var hi, lo uint64
	for i := 0; i < 8; i++ {
		hi = hi<<8 | uint64(b[i])
		lo = lo<<8 | uint64(b[i+8])
	}
	for i := 25; i >= 0; i-- {
		out[i] = Crockford[lo&31]
		lo = lo>>5 | (hi&31)<<59
		hi >>= 5
	}
	return string(out)
}

var ulidRe = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

// IsULID：26 字大寫 Crockford Base32、第一字 ≤ 7
func IsULID(s string) bool { return ulidRe.MatchString(s) }

// ULIDBytes 解出 ULID 的 16 個位元組（不合格回 false）
func ULIDBytes(s string) ([16]byte, bool) {
	var b [16]byte
	if !IsULID(s) {
		return b, false
	}
	var hi, lo uint64
	for i := 0; i < 26; i++ {
		v := uint64(strings.IndexByte(Crockford, s[i]))
		hi = hi<<5 | lo>>59
		lo = lo<<5 | v
	}
	for i := 7; i >= 0; i-- {
		b[i] = byte(hi)
		b[i+8] = byte(lo)
		hi >>= 8
		lo >>= 8
	}
	return b, true
}

// ConversationIDFromCommand：遠端建立的新對話的 id＝信封 cid 的 128 位元依大端轉成 32 個小寫十六進位（D34）
func ConversationIDFromCommand(cid string) (string, bool) {
	b, ok := ULIDBytes(cid)
	if !ok {
		return "", false
	}
	return hex.EncodeToString(b[:]), true
}

// randomCrockford：n 個位元組的亂數編成 Crockford（16 位元組 → 26 字）
func randomCrockford(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return CrockfordEncode(b)
}

// NewDeviceID：d_＋26 字（16 位元組亂數）
func NewDeviceID() string { return "d_" + randomCrockford(16) }

var deviceIDRe = regexp.MustCompile(`^d_[0-9A-HJKMNP-TV-Z]{26}$`)

// IsDeviceID 檢查裝置 id 的形狀
func IsDeviceID(s string) bool { return deviceIDRe.MatchString(s) }

// LogicalAccountID：由（電腦 id，本機帳戶 id）推得的邏輯帳戶 id（la_＋26 字）。帳戶目錄（W2-LA）之前一台電腦的一個本機帳戶就是一個邏輯帳戶；
// 目錄之後它是「還沒進目錄的本機帳戶」在瀏覽器上的 id，也是這個本機帳戶第一次建立邏輯帳戶時沿用的 id（伺服器上既有對話的 accountId 不變）
func LogicalAccountID(deviceID, localAccountID string) string {
	sum := sha256.Sum256([]byte("myriagent-account-v1\n" + deviceID + "\n" + localAccountID))
	return "la_" + CrockfordEncode(sum[:16])
}

// NewLogicalAccountID：新的邏輯帳戶 id（la_＋26 字亂數；推得的 id 已被用掉時）
func NewLogicalAccountID() string { return "la_" + randomCrockford(16) }

var logicalRe = regexp.MustCompile(`^la_[0-9A-HJKMNP-TV-Z]{26}$`)

// IsLogicalAccountID 檢查邏輯帳戶 id 的形狀
func IsLogicalAccountID(s string) bool { return logicalRe.MatchString(s) }

// ServerConversationID：伺服器與瀏覽器看到的對話 id（32 個小寫十六進位），由擁有者電腦與它的本機 id 推得。
// 兩邊各自算得出來（電腦收到遠端指令時以它找回本機的對話），不同電腦的本機 id 撞名也不會混在一起
func ServerConversationID(deviceID, localID string) string {
	sum := sha256.Sum256([]byte("myriagent-conv-v1\n" + deviceID + "\n" + localID))
	return hex.EncodeToString(sum[:16])
}

// LocalIDForCreated：遠端建立的新對話在電腦上的本機 id（c＋cid 推得的前 16 個十六進位字，與本機新對話的 id 同形）
func LocalIDForCreated(cid string) (string, bool) {
	h, ok := ConversationIDFromCommand(cid)
	if !ok {
		return "", false
	}
	return "c" + h[:16], true
}

var convIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// IsConversationID：伺服器上的對話 id 形狀（32 個小寫十六進位）
func IsConversationID(s string) bool { return convIDRe.MatchString(s) }

// RandomToken：prefix＋32 位元組亂數的 base64url（裝置權杖 chd_、存取權杖 cha_、工作階段）
func RandomToken(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + B64(b)
}

// HashToken：權杖只存 SHA-256（十六進位）
func HashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}
