package syncproto

import (
	"encoding/json"
	"sync"
)

// 裝置通道（wss://伺服器/ws/v1/device，Authorization: Bearer chd_…）的方法與訊息形狀。
// 連上之後第一個呼叫一定是 Hello，Prove 成功之前伺服器拒絕其他方法（not_proven）。

// 電腦 → 伺服器（call）
const (
	MHello         = "Hello"
	MProve         = "Prove"
	MManifest      = "Manifest"      // 伺服器手上每個對話的摘要（電腦只重送不同的）
	MConversations = "Conversations" // 整份對話清單（伺服器刪掉清單外的）
	MConvSync      = "ConvSync"      // 一個對話的標頭、輸入區與項目（增量或整份）
	MState         = "State"         // 帳戶、CLI 與本機政策（整份取代）
	MCommandResult = "CommandResult"
	MCommandOutput = "CommandOutput"
)

// 伺服器 → 電腦（msg）
const (
	MCommand = "Command" // 遠端指令（信封）
	MNotice  = "Notice"  // 伺服器的通知（shutdown、draining…）
)

// 連線被伺服器關閉的原因（WebSocket 的關閉原因字串）
const (
	CloseRevoked  = "revoked"  // 裝置已撤銷：停止同步，請重新配對
	CloseDraining = "draining" // 伺服器排空中（換版）：退避重連
	CloseReplaced = "replaced" // 同一台的新連線取代了這一條
	CloseSpki     = "spki_mismatch"
)

// 功能
const (
	FeatureConv = "conv1"
	FeatureCmd  = "cmd1"
)

// Policy 是電腦的本機遠端政策（只供伺服器顯示，強制在電腦端）
type Policy struct {
	RemoteControlLevel    string `json:"remoteControlLevel"`
	AllowRemoteFullAccess bool   `json:"allowRemoteFullAccess"`
}

// HelloRequest 是 Hello 的內容
type HelloRequest struct {
	ProtocolVersion    int      `json:"protocolVersion"`
	DeviceID           string   `json:"deviceId"`
	BootID             string   `json:"bootId"`
	AppVersion         string   `json:"appVersion"`
	MachineName        string   `json:"machineName"`
	UserName           string   `json:"userName"`
	NonceD             string   `json:"nonceD"`
	ObservedSpkiSHA256 string   `json:"observedSpkiSha256"`
	Policy             Policy   `json:"policy"`
	Features           []string `json:"features"`
}

// HelloResponse 是 Hello 的回應
type HelloResponse struct {
	ServerTime      int64     `json:"serverTime"`
	NonceS          string    `json:"nonceS"`
	HubSig          string    `json:"hubSig"`
	HubIdentitySpki string    `json:"hubIdentitySpki"`
	Rotation        *Rotation `json:"rotation,omitempty"`
	Features        []string  `json:"features"`
	ServerOrigin    string    `json:"serverOrigin"`
}

// ProveRequest 是 Prove 的內容
type ProveRequest struct {
	DeviceSig string `json:"deviceSig"`
}

// ProveResponse 是 Prove 的回應
type ProveResponse struct {
	TokenRotation string `json:"tokenRotation,omitempty"`
}

// ManifestResponse：本機對話 id → 伺服器手上那份的摘要（ConvDigest）
type ManifestResponse struct {
	Conversations map[string]string `json:"conversations"`
}

// ConvSummary 是對話清單的一列（本機 id、本機帳戶 id；伺服器換成自己的 id）
type ConvSummary struct {
	ID               string `json:"id"`
	AccountID        string `json:"accountId"`
	Provider         string `json:"provider"`
	Title            string `json:"title"`
	UpdatedAt        int64  `json:"updatedAt"`
	WorkingDirectory string `json:"workingDirectory"`
	CustomFolder     bool   `json:"customFolder"`
	Running          bool   `json:"running"`
	Waiting          bool   `json:"waiting"`
	Background       bool   `json:"background"`
}

// ConversationsPublish 是整份對話清單
type ConversationsPublish struct {
	Items []ConvSummary `json:"items"`
}

// ConvSync 是一個對話的變更：Reset 為真時伺服器先清掉這個對話的所有項目（整份重送的第一段）；
// Header、Composer 有帶才換；Items 依 seq 增修（每筆是網頁 Item 的 JSON，伺服器原樣保存）；Removed 是刪掉的項目 id
type ConvSync struct {
	ConversationID string            `json:"conversationId"`
	Reset          bool              `json:"reset,omitempty"`
	Header         json.RawMessage   `json:"header,omitempty"`
	Composer       json.RawMessage   `json:"composer,omitempty"`
	Items          []json.RawMessage `json:"items,omitempty"`
	Removed        []string          `json:"removed,omitempty"`
}

// DeviceState 是電腦的帳戶（網頁的 AccountView）、CLI 狀態與本機政策
type DeviceState struct {
	Accounts []json.RawMessage          `json:"accounts"`
	Cli      map[string]json.RawMessage `json:"cli"`
	Policy   Policy                     `json:"policy"`
}

// CommandDelivery 是伺服器送來的遠端指令
type CommandDelivery struct {
	CommandID string   `json:"commandId"`
	Envelope  Envelope `json:"envelope"`
}

// CommandResult 是電腦回報的結果：state 是 done（中樞已接受）、rejected（帶 code）、unknown
type CommandResult struct {
	CommandID  string `json:"commandId"`
	State      string `json:"state"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
	Tier       *int   `json:"tier,omitempty"`
	FullAccess bool   `json:"fullAccess,omitempty"`
}

// CommandOutput 是指令執行後中樞回給「這個檢視」的網頁訊息（伺服器照白名單轉給發起的瀏覽器）
type CommandOutput struct {
	CommandID string          `json:"commandId"`
	Message   json.RawMessage `json:"message"`
}

// Notice 是伺服器的通知
type Notice struct {
	Kind string `json:"kind"`
	Text string `json:"text,omitempty"`
}

// 結果代碼（docs/web-protocol.md 的 commandResult）
const (
	CodeOffline     = "offline"
	CodePolicy      = "policy"
	CodeStale       = "stale"
	CodeNotOwner    = "not_owner"
	CodeBusy        = "busy"
	CodeExpired     = "expired"
	CodeConflict    = "conflict"
	CodeInvalid     = "invalid"
	CodeUnsupported = "unsupported"
)

var (
	outputsMu sync.RWMutex
	outputs   = map[string]map[string]bool{"send": {"sendRejected": true}, "conversationCreate": {"sendRejected": true}}
)

// RegisterOutputs：登記某個指令的 CommandOutput 允許回哪些 message.type（toast 一律允許）；在 init() 裡呼叫，可重複登記（累加）
func RegisterOutputs(cmd string, types ...string) {
	outputsMu.Lock()
	defer outputsMu.Unlock()
	m := outputs[cmd]
	if m == nil {
		m = map[string]bool{}
		outputs[cmd] = m
	}
	for _, t := range types {
		m[t] = true
	}
}

// OutputAllowed：CommandOutput 的 message.type 白名單（另外都可以回 toast）
func OutputAllowed(cmd, msgType string) bool {
	if msgType == "toast" {
		return true
	}
	outputsMu.RLock()
	defer outputsMu.RUnlock()
	return outputs[cmd][msgType]
}

var (
	featuresMu sync.RWMutex
	features   = []string{FeatureConv, FeatureCmd}
)

// RegisterFeature：登記一個功能旗標（例如 "xfer1"），電腦的 Hello 與伺服器的 HelloResponse 都會帶；在 init() 裡呼叫，重複登記無效
func RegisterFeature(name string) {
	featuresMu.Lock()
	defer featuresMu.Unlock()
	for _, f := range features {
		if f == name {
			return
		}
	}
	features = append(features, name)
}

// Features 回目前登記的所有功能旗標（複本，順序＝登記順序）
func Features() []string {
	featuresMu.RLock()
	defer featuresMu.RUnlock()
	return append([]string(nil), features...)
}
