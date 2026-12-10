package syncproto

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// 遠端指令的型錄（RemoteCommandCatalog、RemoteCommandShapeRules、RemoteTierRules 的 Go 版子集）：伺服器簽之前、電腦執行之前都照它檢查。
// 只有這裡列的指令能由瀏覽器轉給電腦執行；伺服器自己處理的、只在電腦本機的、沒列名的一律不簽、電腦一律拒絕。

// Route 是指令要轉給誰
type Route int

const (
	RouteOwner  Route = iota + 1 // 對話的擁有者電腦（第一個欄位是 conversationId）
	RouteDevice                  // 指定的電腦（帶 deviceId 或由伺服器挑）
)

type fieldKind int

const (
	fString    fieldKind = iota // 一般字串 ≤4096
	fText                       // 送進代理的文字 ≤16000
	fEnum                       // 列舉（只收列出的名稱）
	fStringOpt                  // 可以是 null 的字串
	fAnswers                    // {題目 id: [字串…]}
	fConvID                     // 伺服器上的對話 id
	fAccount                    // 帳戶 id（伺服器換成目標電腦的本機 id）
	// 以下是第二波加的欄位種類（新的種類一律加在最後面）
	fBool           // true／false
	fDeviceID       // 電腦 id（d_…）
	fRequestID      // 請求 id（ULID）
	fUploads        // [{uploadId,name,size,sha256}]（上傳清單）
	fLogicalAccount // 邏輯帳戶 id（la_…）
	fTextN          // 有自訂長度上限的字串（field.max，以字元計）
	fEnumOpt        // 可以是 null 的列舉
	fCustom         // 自訂檢查（field.validate；v 不是 nil 才會呼叫）
)

type field struct {
	kind     fieldKind
	required bool
	enum     []string
	max      int               // fTextN 的字元上限
	validate func(v any) error // fCustom 的檢查
}

// 給各套件的 catalog_<套件>.go 組欄位用的小工具
func reqField(k fieldKind) field         { return field{kind: k, required: true} }
func optField(k fieldKind) field         { return field{kind: k} }
func textN(max int, required bool) field { return field{kind: fTextN, required: required, max: max} }
func enumOpt(required bool, names ...string) field {
	return field{kind: fEnumOpt, required: required, enum: names}
}
func custom(required bool, f func(v any) error) field {
	return field{kind: fCustom, required: required, validate: f}
}

// maxUploads 是一個指令最多帶幾個上傳
const maxUploads = 32

// CommandSpec 是一個遠端指令的路由與形狀
type CommandSpec struct {
	Route  Route
	fields map[string]field
}

const (
	MaxRemoteString = 4096
	MaxRemoteText   = 16000
	MaxRemoteBody   = 96 * 1024
)

func conv(extra map[string]field) map[string]field {
	m := map[string]field{"cmd": {kind: fString, required: true}, "conversationId": {kind: fConvID, required: true}}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

var catalog = map[string]CommandSpec{
	"send":         {RouteOwner, conv(map[string]field{"text": {kind: fText, required: true}})},
	"stop":         {RouteOwner, conv(nil)},
	"cancelQueued": {RouteOwner, conv(map[string]field{"id": {kind: fString, required: true}})},
	"approve": {RouteOwner, conv(map[string]field{"itemId": {kind: fString, required: true},
		"choice": {kind: fEnum, required: true, enum: []string{"allow", "allowSession", "deny"}}, "message": {kind: fStringOpt},
		"requestDigest": {kind: fString, required: true}})},
	"approvePlan": {RouteOwner, conv(map[string]field{"itemId": {kind: fString, required: true},
		"choice": {kind: fEnum, required: true, enum: []string{"acceptEdits", "manual", "keepPlanning"}}, "message": {kind: fStringOpt},
		"requestDigest": {kind: fString, required: true}})},
	"answer": {RouteOwner, conv(map[string]field{"itemId": {kind: fString, required: true}, "answers": {kind: fAnswers, required: true},
		"requestDigest": {kind: fString, required: true}})},
	"skipQuestion": {RouteOwner, conv(map[string]field{"itemId": {kind: fString, required: true}, "requestDigest": {kind: fStringOpt}})},
	"rename":       {RouteOwner, conv(map[string]field{"title": {kind: fString, required: true}})},
	"delete":       {RouteOwner, conv(nil)},
	"setOption": {RouteOwner, conv(map[string]field{"key": {kind: fEnum, required: true, enum: []string{"model", "effort", "permission"}},
		"value": {kind: fString, required: true}})},
	"setAccount":  {RouteOwner, conv(map[string]field{"accountId": {kind: fAccount, required: true}})},
	"setFolder":   {RouteOwner, conv(map[string]field{"path": {kind: fString, required: true}})},
	"resetFolder": {RouteOwner, conv(nil)},
	"conversationCreate": {RouteDevice, map[string]field{"cmd": {kind: fString, required: true},
		"accountId":      {kind: fAccount, required: true},
		"permissionMode": {kind: fEnum, required: true, enum: []string{"Ask", "AcceptEdits", "Plan", "Auto", "FullAccess"}},
		"model":          {kind: fStringOpt}, "effort": {kind: fStringOpt}, "folder": {kind: fStringOpt}, "title": {kind: fStringOpt},
		"text": {kind: fText}}},
}

// RegisterCommand 在 init() 裡登記一個遠端指令進型錄（各套件的 catalog_<套件>.go 也可以直接寫 catalog 這張表）；同名重複登記以後者為準
func RegisterCommand(name string, spec CommandSpec) { catalog[name] = spec }

// DeviceCommandSpec 組一個最簡單的 RouteDevice 指令的形狀：cmd 加上這些必填字串欄位
func DeviceCommandSpec(required ...string) CommandSpec {
	f := map[string]field{"cmd": {kind: fString, required: true}}
	for _, k := range required {
		f[k] = field{kind: fString, required: true}
	}
	return CommandSpec{Route: RouteDevice, fields: f}
}

// LookupCommand 回型錄裡的指令（不在型錄的回 false）
func LookupCommand(name string) (CommandSpec, bool) {
	s, ok := catalog[name]
	return s, ok
}

// RemoteCommandNames 是型錄裡所有的指令（測試與伺服器的分類用）
func RemoteCommandNames() []string {
	out := make([]string, 0, len(catalog))
	for k := range catalog {
		out = append(out, k)
	}
	return out
}

// Project：瀏覽器的指令物件只留型錄列的鍵（網頁指令多帶的欄位忽略），回新的物件；不在型錄回 false
func Project(cmd map[string]any) (map[string]any, bool) {
	name, _ := cmd["cmd"].(string)
	spec, ok := catalog[name]
	if !ok {
		return nil, false
	}
	out := map[string]any{}
	for k := range spec.fields {
		if v, ok := cmd[k]; ok {
			out[k] = v
		}
	}
	return out, true
}

// CheckShape：形狀比網頁指令嚴——只收型錄列的鍵（多一個就拒絕）、型別與長度照型錄、列舉只收名稱（大小寫不同也拒絕）
func CheckShape(cmd map[string]any) error {
	name, _ := cmd["cmd"].(string)
	spec, ok := catalog[name]
	if !ok {
		return fmt.Errorf("不在型錄的指令 %q", name)
	}
	for k := range cmd {
		if _, ok := spec.fields[k]; !ok {
			return fmt.Errorf("不認得的鍵 %q", k)
		}
	}
	for k, f := range spec.fields {
		v, present := cmd[k]
		if !present {
			if f.required {
				return fmt.Errorf("缺少 %s", k)
			}
			continue
		}
		if v == nil {
			if f.kind == fStringOpt || f.kind == fEnumOpt {
				continue
			}
			return fmt.Errorf("%s 不能是 null", k)
		}
		if err := checkField(k, f, v); err != nil {
			return err
		}
	}
	return nil
}

func checkField(k string, f field, v any) error {
	switch f.kind {
	case fString, fStringOpt, fAccount:
		s, ok := v.(string)
		limit := MaxRemoteString
		if f.max > 0 {
			limit = f.max
		}
		if !ok || utf8.RuneCountInString(s) > limit {
			return fmt.Errorf("%s 不是字串或太長", k)
		}
	case fText:
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(s) > MaxRemoteText {
			return fmt.Errorf("%s 不是字串或太長", k)
		}
	case fConvID:
		s, ok := v.(string)
		if !ok || !IsConversationID(s) {
			return fmt.Errorf("%s 不是對話 id", k)
		}
	case fEnum:
		s, ok := v.(string)
		if !ok || !contains(f.enum, s) {
			return fmt.Errorf("%s 不是允許的值", k)
		}
	case fBool:
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s 不是布林值", k)
		}
	case fDeviceID:
		if s, ok := v.(string); !ok || !IsDeviceID(s) {
			return fmt.Errorf("%s 不是電腦 id", k)
		}
	case fRequestID:
		if s, ok := v.(string); !ok || !IsULID(s) {
			return fmt.Errorf("%s 不是請求 id", k)
		}
	case fLogicalAccount:
		if s, ok := v.(string); !ok || !IsLogicalAccountID(s) {
			return fmt.Errorf("%s 不是邏輯帳戶 id", k)
		}
	case fTextN:
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(s) > f.max {
			return fmt.Errorf("%s 不是字串或太長", k)
		}
	case fEnumOpt:
		s, ok := v.(string)
		if !ok || !contains(f.enum, s) {
			return fmt.Errorf("%s 不是允許的值", k)
		}
	case fCustom:
		if f.validate == nil {
			return fmt.Errorf("%s 沒有檢查函式", k)
		}
		return f.validate(v)
	case fUploads:
		arr, ok := v.([]any)
		if !ok || len(arr) > maxUploads {
			return fmt.Errorf("%s 不是上傳清單或太多", k)
		}
		for _, x := range arr {
			m, ok := x.(map[string]any)
			id, _ := m["uploadId"].(string)
			name, _ := m["name"].(string)
			size, sok := m["size"].(float64)
			sha, _ := m["sha256"].(string)
			if !ok || len(m) != 4 || id == "" || len(id) > 64 || name == "" || utf8.RuneCountInString(name) > 255 || !sok || size < 0 || len(sha) != 64 {
				return fmt.Errorf("%s 的項目格式不對", k)
			}
		}
	case fAnswers:
		m, ok := v.(map[string]any)
		if !ok || len(m) == 0 || len(m) > 64 {
			return fmt.Errorf("%s 要是有答案的物件", k)
		}
		for q, a := range m {
			arr, ok := a.([]any)
			if !ok || len(q) > MaxRemoteString || len(arr) > 64 {
				return fmt.Errorf("%s 的答案格式不對", k)
			}
			for _, x := range arr {
				s, ok := x.(string)
				if !ok || utf8.RuneCountInString(s) > MaxRemoteText {
					return fmt.Errorf("%s 的答案格式不對", k)
				}
			}
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TierFacts 是算層級用的事實：nil＝不知道（伺服器端當成最低、電腦端當成最高）
type TierFacts struct {
	Mode       *string // 對話目前的權限模式（Ask／AcceptEdits／Plan／Auto／FullAccess）
	TargetMode *string // setOption permission、conversationCreate 實際會設成的模式
	FolderSafe *bool   // setFolder／新對話的資料夾是本機選過的、不在禁止清單
}

// Tier 是層級（0～2）與要不要「允許遠端完全自動」
type Tier struct {
	Level      int
	FullAccess bool
}

// Max：層級取大、FullAccess 取 OR（只升不降）
func (t Tier) Max(o Tier) Tier {
	if o.Level > t.Level {
		t.Level = o.Level
	}
	t.FullAccess = t.FullAccess || o.FullAccess
	return t
}

var (
	tier0     = Tier{0, false}
	tier1     = Tier{1, false}
	tier2     = Tier{2, false}
	tier2Full = Tier{2, true}
)

// EvaluateTier（RemoteTierRules.Evaluate）：0＝stop；1＝取消佇列、略過問卷、改名、恢復預設資料夾、拒絕或一般的核准、改模型與強度、
// 改成每步詢問或規劃、本機選過的資料夾；代理輸入（send、answer、附言）是 1，對話是完全自動時 2＋FullAccess；其他是 2。
// server 為 true 時事實不明取最低（伺服器只是提示），電腦端取最高；最後兩者取較高
func EvaluateTier(cmd map[string]any, f TierFacts, server bool) Tier {
	name, _ := cmd["cmd"].(string)
	str := func(k string) string { s, _ := cmd[k].(string); return s }
	switch name {
	case "stop":
		return tier0
	case "cancelQueued", "skipQuestion", "rename", "resetFolder", "deviceLayout", "scheduleAgent":
		return tier1
	case "send", "answer":
		return agentInput(f.Mode, server)
	case "approve":
		t := tier2
		switch str("choice") {
		case "allow":
			// 卡片的風險分類 Go 版沒有：電腦端一律當成非一般（2），伺服器當成一般（1）
			if server {
				t = tier1
			}
		case "deny":
			t = tier1
		}
		return t.Max(message(cmd, f, server))
	case "approvePlan":
		t := tier1
		if str("choice") == "acceptEdits" {
			t = tier2
		}
		return t.Max(message(cmd, f, server))
	case "setOption":
		switch str("key") {
		case "model", "effort":
			return tier1
		default:
			return modeTier(target(str("value"), f.TargetMode, server))
		}
	case "setFolder":
		if folderSafe(f, server) {
			return tier1
		}
		return tier2
	case "delete", "setAccount", "scheduleAction", "timedSave", "timedAction":
		return tier2
	case "conversationCreate":
		mode := target(str("permissionMode"), f.TargetMode, server)
		t := modeTier(mode)
		if v, ok := cmd["folder"].(string); ok && v != "" && !folderSafe(f, server) {
			t = t.Max(tier2)
		}
		if strings.TrimSpace(str("text")) != "" {
			t = t.Max(agentInput(mode, server))
		}
		return t
	}
	if r := tierRules[name]; r != nil {
		return r(cmd, f, server)
	}
	return tier2Full
}

var tierRules = map[string]func(cmd map[string]any, f TierFacts, server bool) Tier{}

// registerTier 在 init() 裡登記一個指令的層級（catalog_<套件>.go 用；上面寫死的指令優先，沒登記的一律 2＋FullAccess）
func registerTier(name string, rule func(cmd map[string]any, f TierFacts, server bool) Tier) {
	tierRules[name] = rule
}

func agentInput(mode *string, server bool) Tier {
	full := !server
	if mode != nil {
		full = *mode == "FullAccess"
	}
	if full {
		return tier2Full
	}
	return tier1
}

func message(cmd map[string]any, f TierFacts, server bool) Tier {
	if s, _ := cmd["message"].(string); strings.TrimSpace(s) == "" {
		return tier0
	}
	return agentInput(f.Mode, server)
}

func modeTier(mode *string) Tier {
	if mode == nil {
		return tier2Full
	}
	switch *mode {
	case "Ask", "Plan":
		return tier1
	case "AcceptEdits", "Auto":
		return tier2
	}
	return tier2Full
}

// target：電腦一律用事實（不明＝最高）；伺服器用事實，沒有時用指令寫的名稱，default／空字串當成最低的每步詢問
func target(requested string, fact *string, server bool) *string {
	if fact != nil || !server {
		return fact
	}
	if contains([]string{"Ask", "AcceptEdits", "Plan", "Auto", "FullAccess"}, requested) {
		return &requested
	}
	ask := "Ask"
	return &ask
}

func folderSafe(f TierFacts, server bool) bool {
	if f.FolderSafe != nil {
		return *f.FolderSafe
	}
	return server
}

// PolicyAllows：電腦的本機政策（Off／View 不收任何指令；Control 收 0～2，FullAccess 要 allowRemoteFullAccess）
func PolicyAllows(level string, allowFull bool, t Tier) bool {
	if level != "Control" {
		return false
	}
	if t.FullAccess && !allowFull {
		return false
	}
	return t.Level >= 0 && t.Level <= 2
}
