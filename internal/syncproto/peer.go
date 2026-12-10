package syncproto

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 電腦對電腦的遠端操作（sync-protocol 14.7，peer1）：桌面像瀏覽器一樣，經自己的裝置連線對另一台電腦下型錄裡的指令。
// 電腦 → 伺服器（call）PeerCmd，回 PeerCmdResult；伺服器 → 電腦（msg）PeerReply 把結果、輸出與 toast 送回發起的那台。

const (
	FeaturePeer = "peer1"
	MPeerCmd    = "PeerCmd"
	MPeerReply  = "PeerReply"
)

// PeerCmdResult 的 error 代碼（同瀏覽器的 Cmd，另加 disabled：伺服器沒有開放電腦對電腦的操作）
const (
	PeerErrDisabled     = "disabled"
	PeerErrNotAvailable = "not_available"
	PeerErrInvalid      = "invalid"
	PeerErrRateLimited  = "rate_limited"
	PeerErrUnavailable  = "unavailable"
)

// PeerCmd：commandId（ULID）與一個型錄裡的指令物件（不含 commandId）
type PeerCmd struct {
	CommandID string         `json:"commandId"`
	Cmd       map[string]any `json:"cmd"`
}

// PeerCmdResult 同瀏覽器 Cmd 的回應
type PeerCmdResult struct {
	Accepted  bool   `json:"accepted"`
	CommandID string `json:"commandId,omitempty"`
	Error     string `json:"error,omitempty"`
}

// PeerReply：伺服器送回發起電腦的一則訊息（commandResult、toast、sendRejected 或型錄白名單裡的輸出）
type PeerReply struct {
	CommandID string          `json:"commandId"`
	Message   json.RawMessage `json:"message"`
}

// UnnamedDevice 電腦名稱是空的時信封的標籤
const UnnamedDevice = "另一台電腦"

// DeviceLabel：裝置發起的信封標籤＝電腦名稱去掉控制、格式、行段分隔字元與不成對的字元、去頭尾空白、截成 64 個字元；
// 一定通過 IsValidIssuerLabel，空的是 UnnamedDevice
func DeviceLabel(name string) string {
	var sb strings.Builder
	for i := 0; i < len(name); {
		r, n := utf8.DecodeRuneInString(name[i:])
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
	if utf8.RuneCountInString(out) > MaxIssuerLabelRunes {
		out = string([]rune(out)[:MaxIssuerLabelRunes])
	}
	out = strings.TrimRightFunc(out, unicode.IsSpace)
	if out == "" || !IsValidIssuerLabel(out) {
		return UnnamedDevice
	}
	return out
}

// PeerReplyAllowed：這則回覆可以轉給發起的檢視嗎：commandResult、toast、sendRejected，或型錄給這個指令的輸出白名單
// （伺服器已經檢查過，電腦再擋一次：被入侵的伺服器不能藉這條路送 init 之類的訊息）
func PeerReplyAllowed(cmd, msgType string) bool {
	switch msgType {
	case "commandResult", "toast", "sendRejected":
		return true
	}
	return OutputAllowed(cmd, msgType)
}
