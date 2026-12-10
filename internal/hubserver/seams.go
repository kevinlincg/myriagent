package hubserver

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"net/http"
	"time"
)

// 伺服器端的擴充點（第二波）：新功能在自己檔案的 init() 登記，不改共用檔案。登記只能在 init() 裡做（執行期唯讀，不加鎖）。

var browserCmds = map[string]func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult{}

// registerBrowserCmd 登記一個由伺服器自己處理的瀏覽器指令：持有 g.mu 呼叫；核心指令之後、型錄轉發之前查，所以不會蓋掉核心指令
func registerBrowserCmd(name string, f func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult) {
	browserCmds[name] = f
}

var deviceCalls = map[string]func(g *gateway, c *deviceConn, data json.RawMessage) (any, error){}

// registerDeviceCall 登記一個電腦 → 伺服器的 call：已通過 Prove 才會呼叫，不持有 g.mu；回傳值就是 ret，錯誤用 syncproto.CodeError
func registerDeviceCall(method string, f func(g *gateway, c *deviceConn, data json.RawMessage) (any, error)) {
	deviceCalls[method] = f
}

var routes []routeEntry

type routeEntry struct {
	pattern string
	make    func(s *Server) http.HandlerFunc
}

// registerRoute 登記一條 HTTP 路由（pattern 用 ServeMux 的格式，如 "GET /api/v1/media/{id}"）；Handler() 建 mux 時一併掛上
func registerRoute(pattern string, make func(s *Server) http.HandlerFunc) {
	routes = append(routes, routeEntry{pattern, make})
}

var schemaExtra []string

// registerSchema 登記額外的資料表／索引：一律用 CREATE … IF NOT EXISTS（每次開啟都會跑，要能重複執行）。
// 第二波只在 schemaVersion=2 這一次改版本號；套件不要自己動它。
func registerSchema(stmts ...string) { schemaExtra = append(schemaExtra, stmts...) }

var browserInits = map[string]func(g *gateway, bc *browserConn) any{}

// registerBrowserInit 登記 init 訊息多帶的欄位（key 不可和既有欄位同名；持有 g.mu）
func registerBrowserInit(key string, f func(g *gateway, bc *browserConn) any) { browserInits[key] = f }

var provenHooks, goneHooks []func(g *gateway, c *deviceConn)

// registerProvenHook 登記「電腦通過 Prove 上線」之後的處理（持有 g.mu，在 deviceProven 尾端）
func registerProvenHook(f func(g *gateway, c *deviceConn)) { provenHooks = append(provenHooks, f) }

// registerGoneHook 登記「電腦離線」之後的處理（持有 g.mu，只在這條連線還是現行連線時呼叫）
func registerGoneHook(f func(g *gateway, c *deviceConn)) { goneHooks = append(goneHooks, f) }

var gatewayTicks []func(g *gateway, now time.Time)

// registerGatewayTick 登記每秒一次的週期工作（持有 g.mu，要快）
func registerGatewayTick(f func(g *gateway, now time.Time)) { gatewayTicks = append(gatewayTicks, f) }

var outputRewriters = map[string]func(g *gateway, deviceID string, msg map[string]any) (map[string]any, bool){}

// registerOutputRewriter 登記某個指令的 CommandOutput 改寫：在白名單通過之後、對話 id 換成伺服器 id 之前呼叫（持有 g.mu）；ok=false 丟掉這則
func registerOutputRewriter(cmd string, f func(g *gateway, deviceID string, msg map[string]any) (map[string]any, bool)) {
	outputRewriters[cmd] = f
}

// convItemHooks 在項目交易成功後、持有 g.mu 時執行（供媒體索引）。
var convItemHooks []func(g *gateway, deviceID, conversationID string, msg *syncproto.ConvSync)
