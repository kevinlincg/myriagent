package agent

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Codex 裝置碼登入（照 C# 的 CodexDeviceCodeRules.cs、RemoteLoginUrlRules.cs、AccountManager.LoginCodexDeviceCodeAsync；設計 6.4）。
// 本機的 accountLogin 帶 method:"deviceCode"：app-server 的 account/login/start {type:"chatgptDeviceCode"} 拿到驗證碼與網址
// （主機一定在白名單），顯示在 accountLogin 訊息的 message 與 deviceCode，不開瀏覽器（使用者可能在手機核准），等 account/login/completed。
// 不支援、回應不合格、失敗都不退回一般登入；取消或逾時送 account/login/cancel。
// 驗證碼與 loginId 不進記錄檔、錯誤訊息與同步 payload（錯誤文字先遮掉兩者才記）。
// 〔還沒移植〕Grok 的裝置碼登入、瀏覽器發起的遠端登入（accountLoginDevice／accountLoginCode）：見 remotelogin.go。

// codexDeviceCode：app-server 給的裝置碼（已驗證）。expiresAt 是毫秒
type codexDeviceCode struct {
	loginID   string
	userCode  string
	verifyURL string
	expiresAt int64
}

const (
	deviceCodeStartType   = "chatgptDeviceCode"
	deviceCodeMaxURL      = 2048
	deviceCodeMaxLoginID  = 128
	deviceCodeMaxFields   = 32
	deviceCodeMaxFieldLen = 64
	deviceCodeMaxLogged   = 300
	// 秒的時間戳記上限：絕對時間小於它就當成秒（1973 年的毫秒值，正常的毫秒時間戳記不會這麼小）
	deviceCodeSecondsLimit = 100_000_000_000
	// 9999 年的毫秒（AccountIdentityRules.MaxUnixMs）
	deviceCodeMaxUnixMs = 253402300799000
)

// deviceCodeMethod：accountLogin 的 method 值
const deviceCodeMethod = "deviceCode"

// deviceCodeMaxLifetime：裝置碼登入最長等多久（設計 6.4：15 分鐘逾時就 account/login/cancel；測試可縮短）
var deviceCodeMaxLifetime = 15 * time.Minute

// verificationHosts：驗證網址的主機白名單（C# RemoteLoginUrlRules.VerificationHosts；電腦送出前與伺服器轉給瀏覽器前用同一份）
var verificationHosts = map[string]bool{"auth.openai.com": true, "accounts.x.ai": true}

// claudeLoginHosts：Claude 遠端登入網址的主機白名單（RemoteLoginUrlRules.ClaudeLoginHosts）
var claudeLoginHosts = map[string]bool{"claude.com": true, "claude.ai": true}

// isAllowedHTTPSUrl：絕對網址、https、沒有帳號密碼、預設埠、主機（不分大小寫）在白名單
func isAllowedHTTPSUrl(raw string, hosts map[string]bool) bool {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	return hosts[strings.ToLower(u.Hostname())]
}

// isAllowedVerificationURL：只有可見的 ASCII（沒有空白與控制字元）、不超過 2048 字，其餘照主機白名單。
// 電腦這邊只會比伺服器更嚴：這裡收的網址，伺服器一定照樣轉給瀏覽器
func isAllowedVerificationURL(raw string) bool {
	if raw == "" || len(raw) > deviceCodeMaxURL {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= ' ' || raw[i] >= 0x7F {
			return false
		}
	}
	return isAllowedHTTPSUrl(raw, verificationHosts)
}

// isAllowedClaudeLoginURL：Claude 的登入網址只收 https 的 claude.com／claude.ai
func isAllowedClaudeLoginURL(raw string) bool { return isAllowedHTTPSUrl(raw, claudeLoginHosts) }

// isValidUserCode：驗證碼：4～32 字，只有 A-Z、0-9、'-'
func isValidUserCode(code string) bool {
	if len(code) < 4 || len(code) > 32 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func isValidDeviceLoginID(id string) bool {
	if id == "" || len(id) > deviceCodeMaxLoginID {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// wholeNumber：JSON 數字裡的整數（浮點、字串、null 都不算）
func wholeNumber(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}

// deviceCodeExpiresAt：到期（毫秒）：伺服器給的絕對時間（小於 1973 年的毫秒值當成秒）、相對秒數，和 now＋15 分鐘取最早者。
// 0、負數、超過 9999 年的值不採用；都沒有就是 now＋15 分鐘。伺服器說已經過期時照實回傳（比 now 早）
func deviceCodeExpiresAt(now time.Time, atMs, inSec *int64) int64 {
	nowMs := now.UnixMilli()
	result := nowMs + deviceCodeMaxLifetime.Milliseconds()
	if atMs != nil && *atMs > 0 {
		ms := *atMs
		if ms < deviceCodeSecondsLimit {
			ms *= 1000
		}
		if ms <= deviceCodeMaxUnixMs && ms < result {
			result = ms
		}
	}
	if inSec != nil && *inSec > 0 && *inSec <= (deviceCodeMaxUnixMs-nowMs)/1000 {
		if t := nowMs + *inSec*1000; t < result {
			result = t
		}
	}
	return result
}

// parseDeviceCodeStart：解讀 account/login/start 的 result（各欄位一律檢查型別，null 當成沒有）：type 有給就要是
// chatgptDeviceCode；loginId、userCode、驗證網址（verificationUrl，沒有這個欄位才看 verificationUri）合格；已經到期不合格。任一項不合格回 nil
func parseDeviceCodeStart(result map[string]any, now time.Time) *codexDeviceCode {
	if result == nil {
		return nil
	}
	if t, ok := result["type"]; ok && t != nil {
		if s, isStr := t.(string); !isStr || s != deviceCodeStartType {
			return nil
		}
	}
	loginID, ok := result["loginId"].(string)
	if !ok || !isValidDeviceLoginID(loginID) {
		return nil
	}
	userCode, ok := result["userCode"].(string)
	if !ok || !isValidUserCode(userCode) {
		return nil
	}
	urlValue := result["verificationUrl"]
	if urlValue == nil {
		urlValue = result["verificationUri"]
	}
	verify, ok := urlValue.(string)
	if !ok || !isAllowedVerificationURL(verify) {
		return nil
	}
	var at, in *int64
	if n, ok := wholeNumber(result["expiresAt"]); ok {
		at = &n
	}
	if n, ok := wholeNumber(result["expiresIn"]); ok {
		in = &n
	}
	exp := deviceCodeExpiresAt(now, at, in)
	if exp <= now.UnixMilli() {
		return nil
	}
	return &codexDeviceCode{loginID: loginID, userCode: userCode, verifyURL: verify, expiresAt: exp}
}

// deviceCodeRefusal：不能用裝置碼登入時給使用者的說明；可以用回空字串。隔離帳戶一律可以，系統預設帳戶只在本來就未登入時可以
// （登在已登入的預設資料夾會撤銷使用者原本的登入，含 VS Code 擴充）。拒絕時不起 app-server、也不落進一般登入
func deviceCodeRefusal(a *Account) string {
	switch a.Provider {
	case "Codex":
		if a.IsSystemDefault && a.status != "notLoggedIn" {
			return "這台預設的 Codex 帳戶不是未登入狀態，用裝置碼登入會撤銷原本的登入（含 VS Code 擴充）；請改新增一個 Codex 帳戶再用裝置碼登入"
		}
		return ""
	case "Grok":
		// 〔還沒移植〕Grok 的裝置碼登入（C# LoginGrokDeviceCodeAsync）
		return "這一版還不支援 Grok 的裝置碼登入，請改用一般登入"
	}
	return "只有 Codex、Grok 帳戶能用裝置碼登入"
}

// canDeviceCodeLogin：帳戶選單要不要有「用裝置碼登入」（AccountView.deviceCodeLogin）：目前只有 Codex，而且不在登入中
func canDeviceCodeLogin(a *Account) bool {
	return a.Provider == "Codex" && deviceCodeRefusal(a) == "" && !a.rt.loginBusy
}

// redactDeviceCode：Codex 回的錯誤寫進記錄檔前遮掉驗證碼與 loginId（不分大小寫）、最多 300 字；空白回空字串
func redactDeviceCode(text string, code *codexDeviceCode) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	out := replaceFold(text, code.userCode, "[已遮蔽]")
	out = replaceFold(out, code.loginID, "[已遮蔽]")
	if r := []rune(out); len(r) > deviceCodeMaxLogged {
		out = string(r[:deviceCodeMaxLogged])
	}
	return out
}

// replaceFold：不分大小寫取代（old 為空不動）
func replaceFold(s, old, repl string) string {
	if old == "" {
		return s
	}
	lower, lo := strings.ToLower(s), strings.ToLower(old)
	if len(lower) != len(s) {
		return s // 大小寫轉換改變了長度（罕見的 Unicode）：不冒險切錯位置
	}
	var b strings.Builder
	for {
		i := strings.Index(lower, lo)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(repl)
		s, lower = s[i+len(old):], lower[i+len(lo):]
	}
}

// deviceCodeProgress：登入進度的文字（不含 loginId）：「請在手機或其他電腦打開 {網址}，輸入驗證碼 {碼}（{n} 分鐘內有效）」，n 無條件進位、最少 1
func deviceCodeProgress(code *codexDeviceCode, now time.Time) string {
	left := code.expiresAt - now.UnixMilli()
	minutes := int64(math.Max(1, math.Ceil(float64(left)/60000)))
	return fmt.Sprintf("請在手機或其他電腦打開 %s，輸入驗證碼 %s（%d 分鐘內有效）", code.verifyURL, code.userCode, minutes)
}

// fieldNames：回應的欄位名稱（依名稱排序；看不懂回應時寫進記錄檔，不記任何值）：最多 32 個、每個最多 64 字
func fieldNames(m map[string]any) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		if r := []rune(k); len(r) > deviceCodeMaxFieldLen {
			k = string(r[:deviceCodeMaxFieldLen])
		}
		names = append(names, k)
	}
	sort.Strings(names)
	if len(names) > deviceCodeMaxFields {
		names = names[:deviceCodeMaxFields]
	}
	return names
}

// deviceCodeView：送給網頁的 deviceCode（不含 loginId）
func deviceCodeView(code *codexDeviceCode) map[string]any {
	return map[string]any{"userCode": code.userCode, "verificationUrl": code.verifyURL, "expiresAt": code.expiresAt}
}

// loginProgressCode：進行中的裝置碼進度（帶 deviceCode）。呼叫時持有 h.mu
func (h *Hub) loginProgressCode(accountID, message string, code *codexDeviceCode) {
	h.broadcast(map[string]any{"type": "accountLogin", "accountId": accountID, "message": message, "done": false, "success": nil,
		"deviceCode": deviceCodeView(code)})
}

// loginCodexDeviceCode：Codex 裝置碼登入。回 (成功, 錯誤)；失敗的說明以進度訊息告訴使用者（不帶驗證碼的字串進錯誤）
func (h *Hub) loginCodexDeviceCode(ctx context.Context, a *Account, in loginInput, progress func(string)) (bool, error) {
	c, err := startCodexAppServer(ctx, in.cliPath, in.env, ensureDir(in.r.cacheDir))
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("無法啟動 Codex：%v", err)
	}
	defer c.close()
	completed := make(chan [2]any, 1)
	c.setNotify(func(method string, params map[string]any) {
		if method == "account/login/completed" {
			ok, _ := params["success"].(bool)
			msg, _ := params["error"].(string)
			select {
			case completed <- [2]any{ok, msg}:
			default:
			}
		}
	})
	start, err := c.callMap(ctx, "account/login/start", map[string]any{"type": deviceCodeStartType}, 30*time.Second)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		// 舊版 Codex 不認得 chatgptDeviceCode（也可能逾時或程序結束）：說明後結束，不退回一般登入
		log.Printf("Codex 裝置碼登入無法開始：%v", err)
		progress("這個版本的 Codex 不支援裝置碼登入，請更新 Codex 或改用一般登入")
		return false, nil
	}
	now := time.Now()
	code := parseDeviceCodeStart(start, now)
	if code == nil {
		// 看不懂或不安全的回應（主機不在白名單、欄位不合格）：有 loginId 就請 app-server 取消；不顯示驗證碼
		if id, _ := start["loginId"].(string); id != "" {
			_, _ = c.call(context.Background(), "account/login/cancel", map[string]any{"loginId": id}, 10*time.Second)
		}
		log.Printf("Codex 裝置碼登入的回應不合格，已取消（欄位：%s）", strings.Join(fieldNames(start), "、"))
		progress("Codex 回傳的登入資訊不合格，已取消")
		return false, nil
	}
	h.mu.Lock()
	a.rt.deviceCode = code
	h.loginProgressCode(a.ID, deviceCodeProgress(code, now), code)
	h.mu.Unlock()
	h.kick()
	defer func() {
		h.mu.Lock()
		a.rt.deviceCode = nil
		h.mu.Unlock()
	}()
	wait := time.Duration(code.expiresAt-time.Now().UnixMilli()) * time.Millisecond
	wait = max(wait, 0)
	if wait > deviceCodeMaxLifetime {
		wait = deviceCodeMaxLifetime
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-completed:
		ok, _ := r[0].(bool)
		if ok {
			return true, nil
		}
		if text, _ := r[1].(string); redactDeviceCode(text, code) != "" {
			log.Printf("Codex 裝置碼登入沒有完成：%s", redactDeviceCode(text, code))
		}
		progress("登入沒有完成：請先在 ChatGPT 的安全性設定開啟裝置碼登入，或改用一般登入")
		return false, nil
	case <-c.exited:
		progress("Codex 程序已結束，登入沒有完成")
		return false, nil
	case <-timer.C:
	case <-ctx.Done():
	}
	// 取消或逾時：請 app-server 撤回這次登入（驗證碼之後就不能用了）
	_, _ = c.call(context.Background(), "account/login/cancel", map[string]any{"loginId": code.loginID}, 10*time.Second)
	if ctx.Err() == nil {
		progress("驗證碼已過期，登入沒有完成")
	}
	return false, nil
}

func init() {
	// 網頁（重新）載入後，進行中、還沒到期的裝置碼登入對這個視窗重送一則進度（彈出視窗不送）
	registerAfterInit(func(h *Hub, v *View) {
		if v.mode != "main" {
			return
		}
		now := time.Now()
		for _, a := range h.accounts {
			if code := a.rt.deviceCode; code != nil && a.rt.loginBusy && code.expiresAt > now.UnixMilli() {
				h.sendTo(v, map[string]any{"type": "accountLogin", "accountId": a.ID, "message": deviceCodeProgress(code, now),
					"done": false, "success": nil, "deviceCode": deviceCodeView(code)})
			}
		}
	})
}

// afterInitHooks：送完 init 之後對同一個視窗再送的訊息（持有 h.mu）
var afterInitHooks []func(h *Hub, v *View)

func registerAfterInit(f func(h *Hub, v *View)) { afterInitHooks = append(afterInitHooks, f) }
