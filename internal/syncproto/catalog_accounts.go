package syncproto

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// 帳戶目錄與共享用量（docs/sync-protocol.md 6.1～6.4、12.5～12.7、13；C# 的 CatalogPayloads、CatalogRules、CatalogSyncRules、
// UsageRules、UsageSyncRules、UsageWindowKeyRules）。Go 版的線路不是事件記錄：
//   - 電腦 → 伺服器：LinksPublish（這台每個本機帳戶的 link.upsert 摘要，加上目前還在的本機帳戶 id，伺服器刪掉清單外的連結）、
//     UsagePublish（帶 term＝負責查詢的那台查到的官方用量；不帶＝對話中的 rate limit）、Heartbeat（用量指派要 60 秒內有心跳）。
//   - 伺服器 → 電腦：Catalog（整份目錄、各電腦的名稱與在線、各帳戶最新的共享用量、這台的用量指派；整份取代）。
// 任何欄位都不放權杖、登入碼或憑證檔內容（伺服器資料庫沒有能放權杖的欄位）。

const (
	MLinksPublish = "LinksPublish" // 電腦 → 伺服器（call）
	MUsagePublish = "UsagePublish" // 電腦 → 伺服器（call）
	MHeartbeat    = "Heartbeat"    // 電腦 → 伺服器（call）
	MCatalog      = "Catalog"      // 伺服器 → 電腦（msg）

	// FeatureProv1：Grok、Antigravity 進目錄（2026-10-22；C# 只在協商出 prov1 的連線送這兩種）
	FeatureProv1 = "prov1"
)

func init() { RegisterFeature(FeatureProv1) }

// 上限（伺服器 CatalogRules 與裝置 CatalogSyncRules 共用）
const (
	MaxCatalogLabel      = 60
	MaxCatalogEmail      = 320
	MaxIdentityKey       = 400
	MaxCatalogText       = 500
	MaxCatalogShortText  = 128
	MaxCatalogSortOrder  = 1_000_000
	MaxCatalogSessions   = 100_000
	MaxLocalAccountID    = 64
	MaxLinksPerDevice    = 200
	MaxUsageWindows      = 8
	MaxUsageWindowKey    = 32
	MaxUsagePercent      = 1000.0
	MaxResetCredits      = 1000
	MaxUnixMs            = 253402300799999 // 9999-12-31T23:59:59.999Z
	MaxOrgID             = 128
	ConfigKindSystem     = "systemDefault"
	ConfigKindIsolated   = "isolated"
	UsageSourceAPI       = "api"
	UsageSourceSession   = "session"
	UsageSourceShared    = "shared"
	LinkStatusReady      = "ready"
	LinkStatusChecking   = "checking"
	UsageHeartbeatMs     = 60_000            // 負責的那台 60 秒沒心跳就改派
	UsageAccessMarginMs  = 5 * 60_000        // Claude 的存取權杖還有 5 分鐘以上才優先
	UsageSessionMinMs    = 50_000            // 不帶 term 的上傳每台每帳戶的最短間隔（裝置端 60 秒，留 10 秒誤差）
	UsageSessionUploadMs = 60_000            // 裝置端：不帶 term 的上傳間隔
	UsageOfflineTakeover = 5 * 60_000        // 裝置端：斷線超過 5 分鐘回到本機各自查詢
	UsagePointsKeepMs    = 14 * 24 * 3600000 // usage_points 保留 14 天
)

// LinkSessions：對話數（同 web-protocol 的 AccountView.sessions）；programs、subagents 是 0 時省略
type LinkSessions struct {
	Open       int  `json:"open"`
	Running    int  `json:"running"`
	Waiting    int  `json:"waiting"`
	Background int  `json:"background"`
	Programs   *int `json:"programs,omitempty"`
	Subagents  *int `json:"subagents,omitempty"`
}

// LinkUpsert：這台一個本機帳戶的狀態摘要（C# 的 LinkUpsertPayload）
type LinkUpsert struct {
	LocalAccountID   string       `json:"localAccountId"`
	Provider         string       `json:"provider"`
	ConfigKind       string       `json:"configKind"`
	IdentityKey      *string      `json:"identityKey"`
	LogicalAccountID *string      `json:"logicalAccountId,omitempty"`
	Status           string       `json:"status"`
	StatusText       *string      `json:"statusText"`
	Email            *string      `json:"email"`
	OrgID            *string      `json:"orgId"`
	Plan             *string      `json:"plan"`
	AccessExpiresAt  *int64       `json:"accessExpiresAt"`
	LoginExpiresAt   *int64       `json:"loginExpiresAt"`
	LoginBusy        bool         `json:"loginBusy"`
	Sessions         LinkSessions `json:"sessions"`
	Label            string       `json:"label"`
	Color            string       `json:"color"`
	SortOrder        int          `json:"sortOrder"`
	CheckedAt        int64        `json:"checkedAt"`
}

// LinksPublish：這台的連結。Present＝這台目前所有本機帳戶的 id（伺服器刪掉這台不在清單裡的連結＝C# 的 link.removed）；
// 帳戶清單唯讀（accounts.json 讀不到）時是 nil，伺服器不刪任何連結
type LinksPublish struct {
	Links   []LinkUpsert `json:"links"`
	Present []string     `json:"present"`
}

// AccountLinkView：「邏輯帳戶 × 電腦」矩陣的一格
type AccountLinkView struct {
	DeviceID        string        `json:"deviceId"`
	LocalAccountID  string        `json:"localAccountId"`
	ConfigKind      string        `json:"configKind"`
	Status          string        `json:"status"`
	StatusText      *string       `json:"statusText"`
	Email           *string       `json:"email"`
	OrgID           *string       `json:"orgId"`
	Plan            *string       `json:"plan"`
	AccessExpiresAt *int64        `json:"accessExpiresAt"`
	LoginExpiresAt  *int64        `json:"loginExpiresAt"`
	LoginBusy       bool          `json:"loginBusy"`
	IdentityOK      bool          `json:"identityOk"`
	Sessions        *LinkSessions `json:"sessions"`
	CheckedAt       *int64        `json:"checkedAt"`
	UsagePoller     bool          `json:"usagePoller"`
}

// SharedUsageWindow：用量的一個時間窗（鍵是跳脫後的線上格式，UsageKeyEncode）
type SharedUsageWindow struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Percent  float64 `json:"percent"`
	ResetsAt *int64  `json:"resetsAt"`
	Locked   bool    `json:"locked"`
}

// SharedUsage：共享的用量快照（source 是 api 或 session）
type SharedUsage struct {
	FetchedAt            int64               `json:"fetchedAt"`
	Source               string              `json:"source"`
	Windows              []SharedUsageWindow `json:"windows"`
	Credits              *string             `json:"credits"`
	Note                 *string             `json:"note"`
	Error                *string             `json:"error"`
	Stale                bool                `json:"stale"`
	ResetCredits         *int                `json:"resetCredits,omitempty"`
	ResetCreditExpiresAt *int64              `json:"resetCreditExpiresAt,omitempty"`
}

// UsagePublish：電腦上傳的用量（帶 term＝負責查詢的那台、source api；不帶＝對話中的 rate limit、source session）
type UsagePublish struct {
	LogicalAccountID string      `json:"logicalAccountId"`
	Term             *int64      `json:"term,omitempty"`
	Usage            SharedUsage `json:"usage"`
}

// CatalogUsage：某邏輯帳戶最新的共享用量（usage.snapshot；ReceivedAt 是伺服器收到的時間，歷史點以它記）
type CatalogUsage struct {
	Usage          SharedUsage `json:"usage"`
	SourceDeviceID string      `json:"sourceDeviceId"`
	Term           *int64      `json:"term,omitempty"`
	ReceivedAt     int64       `json:"receivedAt"`
}

// CatalogAccount：邏輯帳戶整筆＋各電腦矩陣（account.upsert）
type CatalogAccount struct {
	LogicalAccountID string            `json:"logicalAccountId"`
	Provider         string            `json:"provider"`
	IdentityKey      string            `json:"identityKey"`
	Label            string            `json:"label"`
	Color            string            `json:"color"`
	SortOrder        int               `json:"sortOrder"`
	ExpectedEmail    *string           `json:"expectedEmail"`
	ExpectedOrgID    *string           `json:"expectedOrgId"`
	PlanHint         *string           `json:"planHint"`
	Version          int64             `json:"version"`
	Links            []AccountLinkView `json:"links"`
	Usage            *CatalogUsage     `json:"usage,omitempty"`
}

// CatalogDevice：一台未撤銷的電腦（電腦端的矩陣要畫「尚未加入」的格子）
type CatalogDevice struct {
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
	Online   bool   `json:"online"`
}

// UsageAssign：伺服器的用量指派（term 遞增，舊 term 的不採用；同一個 term 只會有一台 on）
type UsageAssign struct {
	LogicalAccountID string `json:"logicalAccountId"`
	Term             int64  `json:"term"`
	On               bool   `json:"on"`
}

// Catalog：伺服器 → 電腦的整份目錄（依目錄順序）；Assignments 是這台有份的指派（目前負責的 on、交出去的 off）
type Catalog struct {
	Accounts    []CatalogAccount `json:"accounts"`
	Devices     []CatalogDevice  `json:"devices"`
	Assignments []UsageAssign    `json:"assignments"`
}

// ---- 代理種類 ----

// CatalogProviders：目錄收的代理種類（C# 的 CatalogRules.IsProvider／AccountViewRules.IsSyncedProvider：四種都同步）
var CatalogProviders = []string{"Claude", "Codex", "Antigravity", "Grok"}

// IsCatalogProvider：目錄收的代理種類
func IsCatalogProvider(p string) bool {
	switch p {
	case "Claude", "Codex", "Antigravity", "Grok":
		return true
	}
	return false
}

// ProviderPublishable：這種代理現在送不送伺服器（C# 的 SyncProviderRules.Publishable）：Claude、Codex 一律送；
// Grok、Antigravity 只在連線協商出 prov1 時送；不認得的不送
func ProviderPublishable(provider string, prov1 bool) bool {
	switch provider {
	case "Claude", "Codex":
		return true
	case "Antigravity", "Grok":
		return prov1
	}
	return false
}

// CanClaimProvider：「在這台登入」能不能宣告這種目錄帳戶（Claude、Codex、Grok 可以；Antigravity 一台只有一個登入，不行）
func CanClaimProvider(p string) bool { return p == "Claude" || p == "Codex" || p == "Grok" }

// ---- 格式檢查（伺服器把電腦送來的一律當成不可信）----

// IsLocalAccountID：1～64 個英數字、底線、連字號、句點
func IsLocalAccountID(id string) bool {
	if len(id) == 0 || len(id) > MaxLocalAccountID {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func identityPrefix(provider string) string {
	switch provider {
	case "Claude":
		return "claude:"
	case "Codex":
		return "codex:"
	case "Grok":
		return "grok:"
	case "Antigravity":
		return "antigravity:"
	}
	return ""
}

// IsIdentityKey：前綴與種類相符、不超過 400 字、沒有空白與控制字元
func IsIdentityKey(key, provider string) bool {
	prefix := identityPrefix(provider)
	if prefix == "" || len(key) > MaxIdentityKey || !strings.HasPrefix(key, prefix) || len(key) == len(prefix) {
		return false
	}
	return validKey(key) != ""
}

// IsLinkStatus：1～32 個英文字母
func IsLinkStatus(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// IsCatalogColor：#RGB 或 #RRGGBB
func IsCatalogColor(c string) bool {
	if (len(c) != 4 && len(c) != 7) || c[0] != '#' {
		return false
	}
	for i := 1; i < len(c); i++ {
		x := c[i]
		if !(x >= '0' && x <= '9' || x >= 'a' && x <= 'f' || x >= 'A' && x <= 'F') {
			return false
		}
	}
	return true
}

// IsSortOrder：±1,000,000 之內
func IsSortOrder(o int) bool { return o >= -MaxCatalogSortOrder && o <= MaxCatalogSortOrder }

// IsOptionalText：nil，或不超過長度（UTF-16 單位近似：以字元計）、沒有控制字元與不合格的 UTF-8
func IsOptionalText(s *string, max int) bool {
	if s == nil {
		return true
	}
	return utf8.RuneCountInString(*s) <= max && !HasControl(*s)
}

// CleanCatalogText：存進目錄的文字去掉格式字元與行段分隔字元、去頭尾空白；空的回 nil
func CleanCatalogText(s *string, max int) *string {
	if s == nil {
		return nil
	}
	c := CleanLabel(*s, max)
	if c == "" {
		return nil
	}
	return &c
}

func isCount(n int) bool { return n >= 0 && n <= MaxCatalogSessions }

// ValidateLink：通過回空字串，否則回原因（C# 的 CatalogRules.ValidateLink）
func ValidateLink(p *LinkUpsert) string {
	switch {
	case p == nil:
		return "payload 不是物件"
	case !IsLocalAccountID(p.LocalAccountID):
		return "localAccountId 不正確"
	case !IsCatalogProvider(p.Provider):
		return "provider 不正確"
	case p.ConfigKind != ConfigKindSystem && p.ConfigKind != ConfigKindIsolated:
		return "configKind 不正確"
	case p.IdentityKey != nil && !IsIdentityKey(*p.IdentityKey, p.Provider):
		return "identityKey 不正確"
	case p.LogicalAccountID != nil && !IsLogicalAccountID(*p.LogicalAccountID):
		return "logicalAccountId 不正確"
	case !IsLinkStatus(p.Status):
		return "status 不正確"
	case !IsOptionalText(p.StatusText, MaxCatalogText) || !IsOptionalText(p.Email, MaxCatalogEmail) ||
		!IsOptionalText(p.OrgID, MaxCatalogShortText) || !IsOptionalText(p.Plan, MaxCatalogShortText):
		return "文字欄位太長或含控制字元"
	}
	s := p.Sessions
	if !isCount(s.Open) || !isCount(s.Running) || !isCount(s.Waiting) || !isCount(s.Background) ||
		(s.Programs != nil && !isCount(*s.Programs)) || (s.Subagents != nil && !isCount(*s.Subagents)) {
		return "sessions 不正確"
	}
	if CleanLabel(p.Label, MaxCatalogLabel) == "" || !IsCatalogColor(p.Color) || !IsSortOrder(p.SortOrder) {
		return "名稱、顏色或順序不正確"
	}
	return ""
}

// ---- 身分鍵（裝置端；CatalogSyncRules）----

func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// validKey：不超過 400 字、沒有空白、控制字元與不合格的 UTF-8；不合格回空字串
func validKey(key string) string {
	if len(key) > MaxIdentityKey || !utf8.ValidString(key) {
		return ""
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == utf8.RuneError {
			return ""
		}
	}
	return key
}

// IsValidOrgID：1～128 字，不含空白、控制字元與不合格的 UTF-8（auth status、CLI 設定的 organizationUuid 共用）
func IsValidOrgID(org string) bool {
	if org == "" || utf8.RuneCountInString(org) > MaxOrgID {
		return false
	}
	return validKey(org) != ""
}

// EmailIdentityKey：以信箱認身分的種類（codex:、grok:、antigravity:）＋email 小寫；email 未知回空字串
func EmailIdentityKey(prefix, email string) string {
	m := normalizeEmail(email)
	if m == "" {
		return ""
	}
	return validKey(prefix + m)
}

// catalogOrg：Claude 目錄鍵 claude:{org}:{email} 的 {org}；沒有 org 段回空字串
func catalogOrg(key string) string {
	const prefix = "claude:"
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	first := len(prefix) - 1
	last := strings.LastIndexByte(key, ':')
	if last > first+1 {
		return key[first+1 : last]
	}
	return ""
}

func emailOfKey(key string) string { return key[strings.LastIndexByte(key, ':')+1:] }

// ClaudeIdentityKey：Claude 的身分鍵（sync-protocol 13.2，C# 的 CatalogSyncRules.ClaudeIdentityKey）。回空字串＝不送身分鍵（null）：
//   - org 已知 → claude:{org}:{email 小寫}
//   - 沒發布過：沒對應也沒宣告（catalogKey 空）或 email 不明 → 不送；email 和目錄鍵的不同（不分大小寫）→ claude:{email}（讓伺服器標身分不符）；
//     相同 → 不送，除非 orgHint 合格而且和目錄鍵的 org 段不同（區分大小寫）→ claude:{email}。orgHint 絕不寫進身分鍵
//   - 發布過：email 不明沿用；和發布過的相同（序數比較）沿用，不同 → claude:{email}
func ClaudeIdentityKey(email, orgID, published, catalogKey, orgHint string) string {
	mail := normalizeEmail(email)
	org := strings.TrimSpace(orgID)
	if mail != "" && org != "" {
		if k := validKey("claude:" + org + ":" + mail); k != "" {
			return k
		}
		return published
	}
	if published == "" {
		if mail == "" || catalogKey == "" {
			return ""
		}
		if !strings.EqualFold(emailOfKey(catalogKey), mail) {
			return validKey("claude:" + mail)
		}
		if co := catalogOrg(catalogKey); co != "" && IsValidOrgID(orgHint) && co != orgHint {
			return validKey("claude:" + mail)
		}
		return ""
	}
	if mail == "" {
		return published
	}
	if emailOfKey(published) == mail {
		return published
	}
	if k := validKey("claude:" + mail); k != "" {
		return k
	}
	return published
}

// ExpectedEmailOfKey：目錄身分鍵裡的信箱（「在這台登入」的預期信箱）
func ExpectedEmailOfKey(key string) string {
	if i := strings.LastIndexByte(key, ':'); i >= 0 && i+1 < len(key) {
		return key[i+1:]
	}
	return ""
}

// ResolveLinkLogical：link 要帶的邏輯帳戶（sync-protocol 13.1，C# 的 CatalogSyncRules.ResolveLinkLogical）：目錄的對應優先；
// 沒有對應才看宣告：格式合格、目錄裡有而且種類相同、這台還沒連到它、清單裡前面的帳戶還沒宣告它（通過就記進 claimedEarlier）。不成立回空字串
func ResolveLinkLogical(mapped, claimed string, sameProvider, linkedHere, claimedEarlier map[string]bool) string {
	if mapped != "" {
		return mapped
	}
	if !IsLogicalAccountID(claimed) || !sameProvider[claimed] || linkedHere[claimed] {
		return ""
	}
	if claimedEarlier[claimed] {
		return ""
	}
	claimedEarlier[claimed] = true
	return claimed
}

// DuplicateIdentity：同一台兩個本機帳戶身分相同時不發布的那些（sync-protocol 12.6）：沒有帶邏輯帳戶、而且身分鍵和已帶邏輯帳戶的、
// 或清單更前面的未帶邏輯帳戶的相同
func DuplicateIdentity(links []LinkUpsert) map[string]bool {
	owners := map[string]bool{}
	for _, p := range links {
		if p.LogicalAccountID != nil && p.IdentityKey != nil {
			owners[*p.IdentityKey] = true
		}
	}
	dup := map[string]bool{}
	for _, p := range links {
		if p.LogicalAccountID == nil && p.IdentityKey != nil {
			if owners[*p.IdentityKey] {
				dup[p.LocalAccountID] = true
			} else {
				owners[*p.IdentityKey] = true
			}
		}
	}
	return dup
}

// ---- 共享用量 ----

// UsageKeyEncode：時間窗鍵的線上格式（sync-protocol 12.7）：_→__、:→_c、.→_d、空白→_s；其他字元或超過 32 字回空字串
func UsageKeyEncode(key string) string {
	if key == "" {
		return ""
	}
	var b strings.Builder
	for _, c := range key {
		switch {
		case c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-':
			b.WriteRune(c)
		case c == '_':
			b.WriteString("__")
		case c == ':':
			b.WriteString("_c")
		case c == '.':
			b.WriteString("_d")
		case c == ' ':
			b.WriteString("_s")
		default:
			return ""
		}
		if b.Len() > MaxUsageWindowKey {
			return ""
		}
	}
	return b.String()
}

// UsageKeyDecode：UsageKeyEncode 的反向；不是這種跳脫格式的鍵整個照原樣
func UsageKeyDecode(key string) string {
	if !strings.Contains(key, "_") {
		return key
	}
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		if key[i] != '_' {
			b.WriteByte(key[i])
			continue
		}
		if i+1 >= len(key) {
			return key
		}
		switch key[i+1] {
		case '_':
			b.WriteByte('_')
		case 'c':
			b.WriteByte(':')
		case 'd':
			b.WriteByte('.')
		case 's':
			b.WriteByte(' ')
		default:
			return key
		}
		i++
	}
	return b.String()
}

// UsageKeyDecodeAll：同一份用量的鍵一起還原：還原後等於另一個原本的鍵時送原本的鍵；結果仍有重複時整份回原本的鍵
func UsageKeyDecodeAll(keys []string) []string {
	orig := map[string]bool{}
	for _, k := range keys {
		orig[k] = true
	}
	out := make([]string, len(keys))
	seen := map[string]bool{}
	for i, k := range keys {
		d := UsageKeyDecode(k)
		if d != k && orig[d] {
			d = k
		}
		if seen[d] {
			return append([]string(nil), keys...)
		}
		seen[d] = true
		out[i] = d
	}
	return out
}

func isWireKey(k string) bool {
	if len(k) == 0 || len(k) > MaxUsageWindowKey {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// ValidateUsagePublish：電腦上傳的用量（不可信；C# 的 UsageRules.Validate）。通過回空字串
func ValidateUsagePublish(p *UsagePublish) string {
	if p == nil || !IsLogicalAccountID(p.LogicalAccountID) {
		return "格式不正確"
	}
	if p.Term != nil && *p.Term < 1 {
		return "term 不正確"
	}
	u := &p.Usage
	want := UsageSourceAPI
	if p.Term == nil {
		want = UsageSourceSession
	}
	if u.Source != want {
		return "source 與 term 不相符"
	}
	if u.FetchedAt <= 0 || u.Windows == nil || len(u.Windows) > MaxUsageWindows {
		return "時間窗不正確"
	}
	keys := map[string]bool{}
	for _, w := range u.Windows {
		if !isWireKey(w.Key) || keys[w.Key] {
			return "時間窗的鍵不正確"
		}
		keys[w.Key] = true
		if CleanLabel(w.Label, MaxCatalogLabel) != w.Label {
			return "時間窗的名稱不正確"
		}
		if w.Percent != w.Percent || w.Percent < 0 || w.Percent > MaxUsagePercent || (w.ResetsAt != nil && *w.ResetsAt <= 0) {
			return "時間窗的數值不正確"
		}
	}
	if (u.ResetCredits != nil && (*u.ResetCredits < 0 || *u.ResetCredits > MaxResetCredits)) || (u.ResetCreditExpiresAt != nil && *u.ResetCreditExpiresAt <= 0) {
		return "免費重置次數不正確"
	}
	if !IsOptionalText(u.Credits, MaxCatalogShortText) || !IsOptionalText(u.Note, MaxCatalogText) || !IsOptionalText(u.Error, MaxCatalogText) {
		return "文字欄位太長或含控制字元"
	}
	return ""
}

// MergeAssign：UsageAssign 的到達順序不保證：term 較大才覆蓋，同 term 照收，較小的丟掉（C# 的 UsageSyncRules.Merge）
func MergeAssign(cur map[string]UsageAssign, in UsageAssign) map[string]UsageAssign {
	if !IsLogicalAccountID(in.LogicalAccountID) {
		return cur
	}
	if old, ok := cur[in.LogicalAccountID]; ok && in.Term < old.Term {
		return cur
	}
	next := make(map[string]UsageAssign, len(cur)+1)
	for k, v := range cur {
		next[k] = v
	}
	next[in.LogicalAccountID] = in
	return next
}
