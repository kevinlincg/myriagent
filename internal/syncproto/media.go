package syncproto

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 媒體與檔案（docs/sync-protocol.md 14.3「媒體與檔案」；C# 的 Myriagent.Protocol/Media/*）：伺服器與電腦共用的規則。
// 裝置對伺服器的 HTTP 端點（/api/v1/device/*）只收存取權杖 cha_（Prove 之後以 RefreshAccessToken 換，15 分鐘）；chd_ 只能用在裝置 hub。

// 功能旗標
const (
	FeatureMedia = "media1" // 媒體轉送、上傳、縮圖
	FeatureAtt   = "att1"   // removeAttachment 收上傳 id（14.19）
)

// 電腦 → 伺服器（call）與伺服器 → 電腦（msg）的媒體方法
const (
	MRefreshAccessToken = "RefreshAccessToken" // 換一個新的 cha_（回 AccessTokenResponse）
	MMediaRequest       = "MediaRequest"       // 伺服器向發參照的電腦要位元組
)

// 存取權杖
const (
	AccessTokenPrefix       = "cha_"
	AccessTokenMinutes      = 15
	AccessTokenRefreshAfter = 13 // 收到後滿 13 分鐘就換（單調時鐘）
	AccessTokenRandomChars  = 43 // 32 位元組的 base64url
)

// AccessTokenResponse 是 RefreshAccessToken 的回應
type AccessTokenResponse struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   int64  `json:"expiresAt"`
}

// IsAccessTokenWellFormed：cha_ 加 43 個 base64url 字元
func IsAccessTokenWellFormed(t string) bool {
	if len(t) != len(AccessTokenPrefix)+AccessTokenRandomChars || !strings.HasPrefix(t, AccessTokenPrefix) {
		return false
	}
	for _, c := range t[len(AccessTokenPrefix):] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// 媒體請求的用途（MediaPurposes）
const (
	PurposeMedia = "media"
	PurposeThumb = "thumb"
	PurposeFile  = "file"
)

// MediaRange 是位元組範圍（含頭含尾）；End 是 nil＝到結尾
type MediaRange struct {
	Start int64  `json:"start"`
	End   *int64 `json:"end,omitempty"`
}

// MediaRequest：伺服器向電腦要一段媒體（Range 省略＝整份）；電腦以 PUT /api/v1/device/relay/{relayId} 回
type MediaRequest struct {
	RelayID string      `json:"relayId"`
	Ref     string      `json:"ref"`
	Purpose string      `json:"purpose"`
	Range   *MediaRange `json:"range,omitempty"`
	Size    int         `json:"size,omitempty"` // 縮圖的邊長（purpose=thumb；Go 版加的，省略＝320）
}

// ---- 上傳 id、blob id、媒體參照與鍵 ----

// IsUploadID（UploadIdRules）：1～64 個英數字、_、-
func IsUploadID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// IsBlobID（BlobIdRules）：64 個小寫十六進位（SHA-256）
func IsBlobID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// IsMediaRef：26 個 Crockford Base32 大寫字
func IsMediaRef(s string) bool {
	if len(s) != 26 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(Crockford, s[i]) < 0 {
			return false
		}
	}
	return true
}

// NewMediaRef 產生一個新的媒體參照
func NewMediaRef() string { return randomCrockford(16) }

// MediaKey（MediaKeyRules.Format）：{deviceId}-{ref}
func MediaKey(deviceID, ref string) string { return deviceID + "-" + ref }

// ParseMediaKey（MediaKeyRules.TryParse）：長度、分隔字元、裝置 id 與參照都要完全合格（大小寫有別）
func ParseMediaKey(key string) (deviceID, ref string, ok bool) {
	i := strings.LastIndexByte(key, '-')
	if i < 0 {
		return "", "", false
	}
	d, r := key[:i], key[i+1:]
	if !IsDeviceID(d) || !IsMediaRef(r) {
		return "", "", false
	}
	return d, r, true
}

// UploadClaim 是指令 uploads 的一筆（{uploadId, name, size, sha256}）
type UploadClaim struct {
	UploadID string `json:"uploadId"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Sha256   string `json:"sha256"`
}

// MaxUploadClaims 是一個指令最多帶幾個上傳（RemoteCommandShapeRules：1～20）
const MaxUploadClaims = 20

// MaxAttachmentBytes 是指令型錄的 size 上限（2 GB；伺服器的上傳上限另外是 1 GB）
const MaxAttachmentBytes = 2 << 30

// ParseUploadClaims（CommandUploadRules.Claims）：嚴格解析指令的 uploads：1～20 筆、每筆恰好四個鍵、id 照 UploadIdRules、
// size 是 0～2 GB 的整數、sha256 是 64 個小寫十六進位、name 不空且 ≤255 字、同一個 id 不重複；不合格回錯誤
func ParseUploadClaims(v any) ([]UploadClaim, error) {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 || len(arr) > MaxUploadClaims {
		return nil, fmt.Errorf("uploads 要是 1～%d 筆的清單", MaxUploadClaims)
	}
	seen := map[string]bool{}
	out := make([]UploadClaim, 0, len(arr))
	for _, x := range arr {
		m, ok := x.(map[string]any)
		if !ok || len(m) != 4 {
			return nil, fmt.Errorf("uploads 的項目格式不對")
		}
		id, _ := m["uploadId"].(string)
		name, _ := m["name"].(string)
		sha, _ := m["sha256"].(string)
		size, sok := m["size"].(float64)
		if !IsUploadID(id) || name == "" || utf8.RuneCountInString(name) > 255 || !IsBlobID(sha) || !sok || size < 0 ||
			size != float64(int64(size)) || size > MaxAttachmentBytes || seen[id] {
			return nil, fmt.Errorf("uploads 的項目格式不對")
		}
		seen[id] = true
		out = append(out, UploadClaim{UploadID: id, Name: name, Size: int64(size), Sha256: sha})
	}
	return out, nil
}

// ---- HTTP Range（HttpRangeRules）----

// RangeKind 是 Range 標頭解析的結果
type RangeKind int

const (
	RangeFull          RangeKind = iota // 沒帶、不合格或不支援：照 RFC 9110 忽略，回整份
	RangeSatisfiable                    // 單一區間 bytes=a-b、bytes=a-
	RangeUnsatisfiable                  // 起點在結尾之後（416）；只有知道長度時才判斷得出來
	RangeSuffix                         // 後綴 bytes=-N
)

// OpenEnd：長度未知時開放式範圍的結尾（待定）
const OpenEnd int64 = -1

// ParseRange 解析 bytes=a-b、bytes=a-、bytes=-N（前綴不分大小寫、數字前後可以有空白）。length<0＝長度未知：
// 開放式範圍回 Satisfiable 但 end=OpenEnd，後綴回 Suffix、起訖都是 OpenEnd。長度已知時：結尾超過總長縮到最後一個位元組、
// 後綴比總長長就從 0 開始；長度 0 一律 Full（206 沒辦法表示空範圍）。suffix 只在 Suffix 時有值
func ParseRange(header string, length int64) (kind RangeKind, start, end, suffix int64) {
	v := strings.TrimSpace(header)
	if v == "" || length == 0 || len(v) < 6 || !strings.EqualFold(v[:6], "bytes=") {
		return RangeFull, 0, 0, 0
	}
	spec := strings.TrimSpace(v[6:])
	if strings.Contains(spec, ",") {
		return RangeFull, 0, 0, 0
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return RangeFull, 0, 0, 0
	}
	left, right := strings.TrimSpace(spec[:dash]), strings.TrimSpace(spec[dash+1:])
	if left == "" {
		n, ok := rangeNumber(right)
		if !ok || n <= 0 {
			return RangeFull, 0, 0, 0
		}
		if length < 0 {
			return RangeSuffix, OpenEnd, OpenEnd, n
		}
		return RangeSuffix, max(0, length-n), length - 1, n
	}
	s, ok := rangeNumber(left)
	if !ok {
		return RangeFull, 0, 0, 0
	}
	e := OpenEnd
	if right != "" {
		last, ok := rangeNumber(right)
		if !ok || last < s {
			return RangeFull, 0, 0, 0
		}
		e = last
	}
	if length < 0 {
		return RangeSatisfiable, s, e, 0
	}
	if s >= length {
		return RangeUnsatisfiable, 0, 0, 0
	}
	if e < 0 || e > length-1 {
		e = length - 1
	}
	return RangeSatisfiable, s, e, 0
}

func rangeNumber(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// ContentRange：206 的 Content-Range（bytes a-b/len）
func ContentRange(start, end, length int64) string {
	return "bytes " + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end, 10) + "/" + strconv.FormatInt(length, 10)
}

// UnsatisfiedRange：416 的 Content-Range（bytes */len）
func UnsatisfiedRange(length int64) string { return "bytes */" + strconv.FormatInt(length, 10) }

// ParseContentRange（TryParseContentRange）：bytes a-b/len，0 ≤ a ≤ b < len，總長一定要知道
func ParseContentRange(h string) (start, end, length int64, ok bool) {
	v := strings.TrimSpace(h)
	if len(v) < 6 || !strings.EqualFold(v[:6], "bytes ") {
		return 0, 0, 0, false
	}
	spec := strings.TrimSpace(v[6:])
	slash, dash := strings.IndexByte(spec, '/'), strings.IndexByte(spec, '-')
	if dash <= 0 || slash < dash {
		return 0, 0, 0, false
	}
	a, ok1 := rangeNumber(strings.TrimSpace(spec[:dash]))
	b, ok2 := rangeNumber(strings.TrimSpace(spec[dash+1 : slash]))
	n, ok3 := rangeNumber(strings.TrimSpace(spec[slash+1:]))
	if !ok1 || !ok2 || !ok3 || b < a || b >= n {
		return 0, 0, 0, false
	}
	return a, b, n, true
}

// ---- 轉送的分段（MediaRelayRules）----

const (
	MaxSegmentBytes        = 8 << 20   // 每段 ≤8 MB
	MaxUnrangedBytes       = 64 << 20  // 沒帶 Range 的整份上限（超過 413）
	MaxUnrangedFileBytes   = 512 << 20 // /f/ 沒帶 Range 的整份上限
	MaxConcurrentPerDevice = 20        // 每台來源同時的轉送數
	MaxConcurrentRelays    = 64        // 所有來源合計
)

// ClampSegment：從 start 起最多 8 MB；end<0（開放式）或更遠時縮成 8 MB
func ClampSegment(start, end int64) (int64, int64) {
	limit := int64(1<<63 - 1)
	if start <= limit-(MaxSegmentBytes-1) {
		limit = start + MaxSegmentBytes - 1
	}
	if end >= 0 && end < limit {
		return start, end
	}
	return start, limit
}

// ---- 轉送的標頭（MediaRelayHeaders）----

const (
	HdrStatus       = "X-Status"
	HdrTotalLength  = "X-Total-Length"
	HdrFileName     = "X-File-Name"
	HdrContentKind  = "X-Content-Kind"
	HdrMediaError   = "X-Myriagent-Error"
	HdrFallback     = "X-Myriagent-Fallback"
	HdrConversation = "X-Myriagent-Conversation"
)

// X-Content-Kind 與 X-Myriagent-Error 的值
const (
	ContentKindText   = "text"
	ContentKindBinary = "binary"

	MediaErrNotFound  = "not_found"
	MediaErrPolicy    = "policy"
	MediaErrForbidden = "forbidden"
	MediaErrTooLarge  = "too_large"
	MediaErrDlp       = "dlp"
)

// ---- 回應的標頭（MediaHeaderRules）----

// MediaCsp 是 /m/、/t/、/f/ 的 CSP：不載入任何東西、不執行腳本
const MediaCsp = "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'; sandbox"

var mediaContentTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/bmp": true,
	"image/x-icon": true, "image/avif": true, "video/mp4": true, "video/webm": true, "video/quicktime": true}

// SafeMediaContentType：電腦宣告的型別在白名單就回標準寫法（小寫、去掉參數），否則空字串（沒有 SVG 與文字型別）
func SafeMediaContentType(declared string) string {
	t := declared
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = t[:i]
	}
	t = strings.ToLower(strings.TrimSpace(t))
	if mediaContentTypes[t] {
		return t
	}
	return ""
}

const attrPunct = "!#$&+-.^_`|~"

func isAttrChar(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || strings.IndexByte(attrPunct, b) >= 0
}

// EncodeFileName：X-File-Name 的值：UTF-8” 加 UTF-8 位元組的百分比編碼（RFC 8187；HTTP 標頭只能 ASCII）。不清理
func EncodeFileName(name string) string {
	var b strings.Builder
	b.WriteString("UTF-8''")
	for i := 0; i < len(name); i++ {
		c := name[i]
		if isAttrChar(c) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// DecodeFileName：解碼 UTF-8'語言'值 並清理成單純的檔名；不合格（不是 UTF-8、百分比編碼壞掉、清完是空的）回空字串
func DecodeFileName(h string) string {
	if len(h) < 6 || !strings.EqualFold(h[:6], "UTF-8'") {
		return ""
	}
	end := strings.IndexByte(h[6:], '\'')
	if end < 0 {
		return ""
	}
	v := h[6+end+1:]
	buf := make([]byte, 0, len(v))
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '%':
			if i+2 >= len(v) {
				return ""
			}
			n, err := strconv.ParseUint(v[i+1:i+3], 16, 8)
			if err != nil {
				return ""
			}
			buf = append(buf, byte(n))
			i += 2
		case c > ' ' && c < 0x7f:
			buf = append(buf, c)
		default:
			return ""
		}
	}
	if !utf8.Valid(buf) {
		return ""
	}
	return CleanFileName(string(buf))
}

// CleanFileName：只留最後一段路徑、去掉控制與格式字元、引號與 <>:|?* 換成 _、去掉前後空白與結尾的點、≤255 字（保留副檔名）；清完是空的回空字串
func CleanFileName(name string) string {
	if i := strings.LastIndexAny(name, `\/`); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			continue
		}
		if strings.ContainsRune(`"<>:|?*`, r) {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	s := strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	if s == "" {
		return ""
	}
	if utf16Len(s) <= 255 {
		return s
	}
	ext := ""
	if dot := strings.LastIndexByte(s, '.'); dot > 0 && utf16Len(s[dot:]) <= 16 {
		ext = s[dot:]
	}
	keep := 255 - utf16Len(ext)
	stem := []rune(s[:len(s)-len(ext)])
	out, n := make([]rune, 0, len(stem)), 0
	for _, r := range stem {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if n+w > keep {
			break
		}
		out = append(out, r)
		n += w
	}
	return strings.TrimRight(string(out), ". ") + ext
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// ContentDisposition：attachment 或 inline，有檔名時加 ASCII 後備的 filename="…" 與 filename*=UTF-8”…
func ContentDisposition(fileName string, attachment bool) string {
	d := "inline"
	if attachment {
		d = "attachment"
	}
	clean := CleanFileName(fileName)
	if clean == "" {
		return d
	}
	return d + `; filename="` + asciiFallback(clean) + `"; filename*=` + EncodeFileName(clean)
}

func asciiFallback(clean string) string {
	var b strings.Builder
	for _, r := range clean {
		switch {
		case r == '%':
			b.WriteByte('_')
		case r >= ' ' && r < 0x7f:
			b.WriteRune(r)
		}
	}
	a := strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	dot := strings.LastIndexByte(a, '.')
	switch {
	case dot < 0 && a == "":
		return "file"
	case dot == 0:
		return "file" + a
	}
	return a
}
