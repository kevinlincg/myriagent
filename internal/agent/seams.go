package agent

import (
	"context"
	"encoding/json"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 同步與對話的擴充點（第二波）：新功能在自己檔案的 init() 登記，不改共用檔案。登記只能在 init() 裡做（執行期唯讀，不加鎖）。

// ---- hub → 電腦的訊息、連線後的初始上傳 ----

var syncMsgHandlers = map[string]func(s *syncer, conn *syncConn, data json.RawMessage){}

// registerSyncMsg 登記一種伺服器 → 電腦的 msg（method 例如 "StatsUpdate"）；在 syncConn.HandleMsg 呼叫（讀取迴圈裡，要久的請自己開 goroutine）
func registerSyncMsg(method string, f func(s *syncer, conn *syncConn, data json.RawMessage)) {
	syncMsgHandlers[method] = f
}

var syncOnlineHooks []func(ctx context.Context, s *syncer, conn *syncConn) error

// registerSyncOnline 登記連上之後要做的初始上傳：在連線的 goroutine 裡、第一次 sendList／sendState 之後依登記順序呼叫；回錯誤＝這條連線重連
func registerSyncOnline(f func(ctx context.Context, s *syncer, conn *syncConn) error) {
	syncOnlineHooks = append(syncOnlineHooks, f)
}

// ---- 遠端執行 ----

// remoteExec 是一個已登記的遠端指令執行者
type remoteExec struct {
	facts func(h *Hub, cmd map[string]any) syncproto.TierFacts
	run   func(r *syncRemote, cid string, cmd map[string]any, view *View) (code, msg string)
}

var remoteExecs = map[string]*remoteExec{}

// registerRemoteExec 登記一個 RouteDevice 指令的執行者：有登記的指令不要求 accountId、也不走 h.handle，改呼叫 run
// （回 code=="" 表示完成，否則以 code／msg 拒絕）。facts 在持有 h.mu 時呼叫，算層級用的事實（可為 nil＝不知道）。
func registerRemoteExec(name string, facts func(h *Hub, cmd map[string]any) syncproto.TierFacts,
	run func(r *syncRemote, cid string, cmd map[string]any, view *View) (code, msg string)) {
	remoteExecs[name] = &remoteExec{facts: facts, run: run}
}

// ---- 上傳的項目與對話政策 ----

var wireItemHooks []func(s *syncer, c *Conv, m map[string]any)

// registerWireItemHook 登記上傳項目的改寫：在 syncWireItem 組好 map（含 requestDigest）之後、大小檢查之前依序呼叫（持有 h.mu；s、c 在無對話脈絡的呼叫可能是 nil）
func registerWireItemHook(f func(s *syncer, c *Conv, m map[string]any)) {
	wireItemHooks = append(wireItemHooks, f)
}

var publishFilters []func(h *Hub, c *Conv) (send, metaOnly bool)

// registerPublishFilter 登記對話的同步政策：send=false 完全不上傳；metaOnly=true 只送清單、標頭與輸入區（不送項目）。
// 多個過濾器取最嚴的（任一個 send=false 就不送、任一個 metaOnly 就只送中繼資料）；持有 h.mu 時呼叫。
func registerPublishFilter(f func(h *Hub, c *Conv) (send, metaOnly bool)) {
	publishFilters = append(publishFilters, f)
}

func syncPublishPolicy(h *Hub, c *Conv) (send, metaOnly bool) {
	send = true
	for _, f := range publishFilters {
		s, m := f(h, c)
		send = send && s
		metaOnly = metaOnly || m
	}
	return send, metaOnly
}

// syncLogicalIDOf：這台的某個本機帳戶在伺服器上的邏輯帳戶 id：帳戶目錄裡有連結取它的邏輯帳戶，沒有取推得的 id（sync_catalog.go）
func syncLogicalIDOf(s *syncer, localAccountID string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	if s.cfg == nil {
		s.mu.Unlock()
		return ""
	}
	dev := s.cfg.DeviceID
	s.mu.Unlock()
	if id := catalogLogicalOf(s, dev, localAccountID); id != "" {
		return id
	}
	return syncproto.LogicalAccountID(dev, localAccountID)
}

// ---- 對話刪除與指令攔截 ----

var deleteHooks []func(h *Hub, c *Conv) (handled bool)

// registerDeleteHook 登記對話刪除前的處理（例如移進垃圾桶）：回 true＝已自己處理對話資料夾，deleteConversation 不再 RemoveAll；持有 h.mu
func registerDeleteHook(f func(h *Hub, c *Conv) (handled bool)) {
	deleteHooks = append(deleteHooks, f)
}

func runDeleteHooks(h *Hub, c *Conv) bool {
	for _, f := range deleteHooks {
		if f(h, c) {
			return true
		}
	}
	return false
}

var commandInterceptors []func(h *Hub, v *View, msg map[string]any) bool

// registerCommandInterceptor 登記網頁指令的攔截：在分派之前依序呼叫，回 true＝已處理、不再往下（例如帶別台 deviceId 的指令轉給對方）；持有 h.mu
func registerCommandInterceptor(f func(h *Hub, v *View, msg map[string]any) bool) {
	commandInterceptors = append(commandInterceptors, f)
}

func interceptCommand(h *Hub, v *View, msg map[string]any) bool {
	for _, f := range commandInterceptors {
		if f(h, v, msg) {
			return true
		}
	}
	return false
}
