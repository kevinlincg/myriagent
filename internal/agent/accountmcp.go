package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/claude"
	"github.com/kevinlincg/myriagent/internal/codex"
)

// 儀表板的 MCP（C# 的 AgentHub.AccountMcp.cs、AccountMcpRules.cs；web-protocol 的 mcp／mcpCheck／mcpAction）：
// 以 Claude／Codex 帳戶為單位，在中立的資料夾（cache/mcp-check）開檢查用的程序，只查狀態與授權、不送模型訊息、不耗額度；
// 問完就關，OAuth 等待期間保留程序讓本機回呼完成。授權成功後對同帳戶存活的對話重新連線。只有這台的主視窗收得到。
// 還沒移植：隔離帳戶共用來源的 MCP（--mcp-config）、順便問 CLI 的 skill／hooks／記憶清單（健康度用）。

const (
	mcpMinInterval   = 5 * time.Minute // 不帶 force 的 mcpCheck 在這段時間內查過就不重查
	mcpMaxServers    = 60              // 一個帳戶最多列幾個伺服器
	mcpMaxErrorChars = 300             // 錯誤原因留多少字
)

// 授權時多久問一次狀態、最多等多久、Claude 的 pending 多久問一次與最多等多久（測試改短）
var (
	mcpAuthPollInterval = 2 * time.Second
	mcpAuthLimit        = 5 * time.Minute
	mcpPendingPoll      = time.Second
	mcpPendingLimit     = 15 * time.Second
)

// mcpServer 是一個 MCP 伺服器的狀態（C# 的 AgentMcpServer）：Status 是 connected、failed、needs-auth、pending、disabled（Claude 原樣）；
// Codex 另有 notStarted、starting、cancelled、unknown
type mcpServer struct {
	Name, Status, Error, Transport, Source string
	Tools                                  *int
	AuthStatus                             string
}

// accountMcpState 是一個帳戶的 MCP 狀態（只在記憶體）
type accountMcpState struct {
	servers     []mcpServer
	hasServers  bool  // false＝還沒查到過
	checkedAt   int64 // 毫秒
	checking    bool
	err         string // 上次查詢失敗的原因（查到了就清掉；之前的 servers 照留）
	authorizing string // 正在授權的伺服器
}

// mcpShouldCheck：要不要（重新）查：正在查、正在授權時不查；force 一律查；否則沒查過或超過 mcpMinInterval 才查
func mcpShouldCheck(s *accountMcpState, nowMs int64, force bool) bool {
	if s == nil {
		return true
	}
	return !s.checking && s.authorizing == "" && (force || s.checkedAt == 0 || nowMs-s.checkedAt >= mcpMinInterval.Milliseconds())
}

// mcpAwaitingAuth：還在等使用者授權（或剛授權完、還在連線）
func mcpAwaitingAuth(status string) bool { return status == "needs-auth" || status == "pending" }

func mcpOneLine(s string, max int) string {
	c := strings.Join(strings.Fields(s), " ")
	if r := []rune(c); len(r) > max {
		return strings.TrimRight(string(r[:max]), " ") + "…"
	}
	return c
}

// mcpRenderAccount：一個帳戶的 mcp 項目
func mcpRenderAccount(s *accountMcpState, safeMode bool) map[string]any {
	out := map[string]any{"checking": false, "checkedAt": nil, "error": nil, "authorizing": nil, "safeMode": safeMode, "servers": nil}
	if s == nil {
		return out
	}
	out["checking"] = s.checking
	if s.checkedAt > 0 {
		out["checkedAt"] = s.checkedAt
	}
	if s.err != "" {
		out["error"] = mcpOneLine(s.err, mcpMaxErrorChars)
	}
	if s.authorizing != "" {
		out["authorizing"] = s.authorizing
	}
	if s.hasServers {
		list := []map[string]any{}
		for i, sv := range s.servers {
			if i == mcpMaxServers {
				break
			}
			o := map[string]any{"name": sv.Name, "status": sv.Status}
			if sv.AuthStatus != "" {
				o["authStatus"] = sv.AuthStatus
			}
			if sv.Source != "" {
				o["source"] = sv.Source
			}
			if sv.Transport != "" {
				o["transport"] = sv.Transport
			}
			if sv.Tools != nil {
				o["tools"] = *sv.Tools
			}
			if strings.TrimSpace(sv.Error) != "" {
				o["error"] = mcpOneLine(sv.Error, mcpMaxErrorChars)
			}
			list = append(list, o)
		}
		out["servers"] = list
	}
	return out
}

// ---- CLI 的回應轉成伺服器清單 ----

func nonEmpty(v any) string {
	s, _ := v.(string)
	return s
}

// parseClaudeMcpStatus：mcp_status 的回應（{mcpServers: [{name, status, error, transport, scope, source, tools…}]}）；
// 來源先看 source（外掛的 scope 是 dynamic、source 才是 plugin）；沒有名字的略過。回應不對（舊版、失敗）回 nil, false
func parseClaudeMcpStatus(resp map[string]any) ([]mcpServer, bool) {
	list, ok := resp["mcpServers"].([]any)
	if !ok {
		return nil, false
	}
	out := []mcpServer{}
	for _, x := range list {
		s, _ := x.(map[string]any)
		name := nonEmpty(s["name"])
		if name == "" {
			continue
		}
		sv := mcpServer{Name: name, Status: nonEmpty(s["status"]), Error: nonEmpty(s["error"]), Transport: nonEmpty(s["transport"]), Source: nonEmpty(s["source"])}
		if sv.Status == "" {
			sv.Status = "pending"
		}
		if sv.Transport == "" {
			cfg, _ := s["config"].(map[string]any)
			sv.Transport = nonEmpty(cfg["type"])
		}
		if sv.Source == "" {
			sv.Source = nonEmpty(s["scope"])
		}
		if tools, ok := s["tools"].([]any); ok {
			n := len(tools)
			sv.Tools = &n
		}
		out = append(out, sv)
	}
	return out, true
}

// parseClaudeAuthURL：mcp_authenticate 的授權網址（只收 http、https）
func parseClaudeAuthURL(resp map[string]any) string { return safeAuthURL(nonEmpty(resp["authUrl"])) }

func safeAuthURL(raw string) string {
	u, err := url.Parse(raw)
	if raw == "" || err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.String()
}

// parseCodexMcpServer：mcpServerStatus/list 的一列（C# CodexControlRules.McpServer）
func parseCodexMcpServer(row map[string]any) mcpServer {
	runtime, _ := row["runtimeStatus"].(map[string]any)
	state := nonEmpty(runtime["status"])
	if state == "" {
		state = nonEmpty(runtime["type"])
	}
	if state == "" {
		state = nonEmpty(row["runtimeStatus"]) // 字串型
	}
	errText := nonEmpty(row["toolsError"])
	if errText == "" {
		errText = nonEmpty(runtime["error"])
	}
	status := "unknown"
	switch state {
	case "disabled", "connected", "failed", "cancelled", "notStarted", "starting":
		status = state
	case "connecting":
		status = "starting"
	case "authenticationRequired":
		status = "needs-auth"
	}
	name := nonEmpty(row["name"])
	if name == "" {
		name = "MCP"
	}
	sv := mcpServer{Name: name, Status: status, Error: errText, AuthStatus: nonEmpty(row["authStatus"]), Source: "user"}
	if nonEmpty(row["httpOrigin"]) != "" {
		sv.Transport = "http"
	}
	if nonEmpty(row["pluginId"]) != "" {
		sv.Source = "plugin"
	}
	if tools, ok := row["tools"].(map[string]any); ok {
		n := len(tools)
		sv.Tools = &n
	}
	return sv
}

// ---- 檢查用的程序 ----

// mcpInspector 是一個帳戶檢查 MCP 用的程序（Claude 或 Codex）
type mcpInspector interface {
	// Status 查所有伺服器的狀態
	Status(ctx context.Context) ([]mcpServer, error)
	// Reconnect 重新連線（Codex 是重新載入整份 MCP 設定）
	Reconnect(ctx context.Context, server string) error
	// Authenticate 開始授權，回授權網址（空字串＝不用使用者做什麼）
	Authenticate(ctx context.Context, server string) (string, error)
	Close()
}

// openMcpAuthURL 以預設瀏覽器開授權網址（測試換掉）
var openMcpAuthURL = openInFileManager

// newMcpInspector 開一個檢查用的程序；測試可以換掉。dir 是中立的工作資料夾（裡面沒有 .mcp.json，只看帳戶層的）
var newMcpInspector = startMcpInspector

func startMcpInspector(provider, exe, configDir, dir string) (mcpInspector, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	switch provider {
	case "Claude":
		sess, err := claude.Start(claude.Options{Executable: exe, WorkDir: dir, SessionID: newUUID(), PermissionMode: "default", ConfigDir: configDir}, func(map[string]any) {}, nil)
		if err != nil {
			return nil, fmt.Errorf("Claude 的程序開不起來：%w", err)
		}
		return &claudeMcpInspector{sess: sess}, nil
	case "Codex":
		cl, err := codex.Start(codex.Options{Executable: exe, Args: codex.ProbeArgs(), WorkDir: dir, CodexHome: configDir}, codex.Handlers{Request: func(*codex.Request) {}})
		if err != nil {
			return nil, fmt.Errorf("Codex 的程序開不起來：%w", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := cl.Initialize(ctx, Version); err != nil {
			cl.Kill()
			return nil, fmt.Errorf("Codex 初始化失敗：%w%s", err, codexStderrSuffix(cl))
		}
		return &codexMcpInspector{cl: cl}, nil
	}
	return nil, errors.New("這種帳戶沒有 MCP")
}

type claudeMcpInspector struct{ sess *claude.Session }

func (i *claudeMcpInspector) Close() { go i.sess.Close(2 * time.Second) }

func (i *claudeMcpInspector) Status(ctx context.Context) ([]mcpServer, error) {
	// 遠端的伺服器剛起來時是 pending：每秒再問，到都有結果或 mcpPendingLimit 為止（還是 pending 的照實回）
	deadline := time.Now().Add(mcpPendingLimit)
	for {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		resp, err := i.sess.Control(cctx, map[string]any{"subtype": "mcp_status"})
		cancel()
		if err != nil {
			return nil, mcpControlError(err, "這個版本的 Claude 不回報 MCP 狀態")
		}
		servers, ok := parseClaudeMcpStatus(resp)
		if !ok {
			return nil, errors.New("這個版本的 Claude 不回報 MCP 狀態")
		}
		pending := false
		for _, s := range servers {
			pending = pending || s.Status == "pending"
		}
		if !pending || !time.Now().Before(deadline) {
			return servers, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(mcpPendingPoll):
		}
	}
}

func (i *claudeMcpInspector) Reconnect(ctx context.Context, server string) error {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, err := i.sess.Control(cctx, map[string]any{"subtype": "mcp_reconnect", "serverName": server})
	return mcpControlError(err, "Claude 沒有接受這個操作")
}

func (i *claudeMcpInspector) Authenticate(ctx context.Context, server string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := i.sess.Control(cctx, map[string]any{"subtype": "mcp_authenticate", "serverName": server})
	if err != nil {
		return "", mcpControlError(err, "Claude 沒有接受這個操作")
	}
	return parseClaudeAuthURL(resp), nil
}

// mcpControlError：Control 的錯誤轉成給使用者看的說明（逾時、程序結束、CLI 回的原因）
func mcpControlError(err error, fallback string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("Claude 沒有回應（逾時或程序已結束）")
	}
	msg := err.Error()
	// 「claude 拒絕 mcp_status：原因」只留原因
	if strings.HasPrefix(msg, "claude 拒絕") {
		if _, after, ok := strings.Cut(msg, "："); ok {
			msg = after
		}
	}
	if strings.TrimSpace(msg) == "" {
		return errors.New(fallback)
	}
	return errors.New(strings.TrimSpace(msg))
}

type codexMcpInspector struct{ cl *codex.Client }

func (i *codexMcpInspector) Close() { go i.cl.Close(3 * time.Second) }

func (i *codexMcpInspector) call(method string, params map[string]any) (map[string]any, error) {
	res, err := i.cl.CallTimeout(method, params, 60*time.Second)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "method not found") {
			return nil, errors.New("這個 Codex CLI 版本尚不支援此功能，請先更新 CLI")
		}
		return nil, err
	}
	return res, nil
}

func (i *codexMcpInspector) Status(ctx context.Context) ([]mcpServer, error) {
	var servers []mcpServer
	cursor := ""
	seen := map[string]bool{}
	for {
		p := map[string]any{"cursor": nil}
		if cursor != "" {
			p["cursor"] = cursor
		}
		page, err := i.call("mcpServerStatus/list", p)
		if err != nil {
			return nil, err
		}
		for _, row := range anyList(page["data"]) {
			if m, ok := row.(map[string]any); ok {
				servers = append(servers, parseCodexMcpServer(m))
			}
		}
		cursor = nonEmpty(page["nextCursor"])
		if cursor == "" || seen[cursor] {
			return servers, nil
		}
		seen[cursor] = true
	}
}

func (i *codexMcpInspector) Reconnect(ctx context.Context, server string) error {
	_, err := i.call("config/mcpServer/reload", map[string]any{})
	return err
}

func (i *codexMcpInspector) Authenticate(ctx context.Context, server string) (string, error) {
	res, err := i.call("mcpServer/oauth/login", map[string]any{"name": server, "timeoutSecs": 300})
	if err != nil {
		return "", err
	}
	return safeAuthURL(nonEmpty(res["authorizationUrl"])), nil
}

// ---- 中樞：狀態與指令 ----

type mcpManager struct {
	accounts   map[string]*accountMcpState
	inspectors map[mcpInspector]bool // 還開著的檢查程序（中樞關閉時全部關掉）
}

var (
	mcpManagersMu sync.Mutex
	mcpManagers   = map[*Hub]*mcpManager{}
)

// mcpOf 取出這個中樞的 MCP 狀態（持有 h.mu 時呼叫；第一次用到時建立）
func mcpOf(h *Hub) *mcpManager {
	mcpManagersMu.Lock()
	defer mcpManagersMu.Unlock()
	m := mcpManagers[h]
	if m == nil {
		m = &mcpManager{accounts: map[string]*accountMcpState{}, inspectors: map[mcpInspector]bool{}}
		mcpManagers[h] = m
	}
	return m
}

func init() {
	registerCommand("mcpCheck", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		force, _ := msg["force"].(bool)
		h.requestMcp(force)
	})
	registerCommand("mcpAction", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.mcpAccountAction(v, str(msg, "accountId"), str(msg, "server"), str(msg, "action"))
	})
	registerShutdownHook(func(h *Hub) {
		mcpManagersMu.Lock()
		m := mcpManagers[h]
		delete(mcpManagers, h)
		mcpManagersMu.Unlock()
		if m != nil {
			for i := range m.inspectors {
				i.Close()
			}
		}
	})
}

func (h *Hub) mcpAccounts() []*Account {
	var list []*Account
	for _, a := range h.accounts {
		if a.Provider == "Claude" || a.Provider == "Codex" {
			list = append(list, a)
		}
	}
	return list
}

// mcpOpen：開檢查用的程序並登記（沒持有 h.mu 時呼叫）
func (h *Hub) mcpOpen(accountID string) (mcpInspector, error) {
	h.mu.Lock()
	a := h.account(accountID)
	if a == nil {
		h.mu.Unlock()
		return nil, errors.New("這個帳戶已被移除")
	}
	var exe string
	if cli := h.clis[a.Provider]; cli != nil {
		exe = cli.path
	}
	provider, configDir, dir := a.Provider, a.ConfigDir, filepath.Join(h.root, "cache", "mcp-check")
	h.mu.Unlock()
	if exe == "" {
		return nil, fmt.Errorf("這台電腦沒有安裝 %s", provider)
	}
	i, err := newMcpInspector(provider, exe, configDir, dir)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	mcpOf(h).inspectors[i] = true
	h.mu.Unlock()
	return i, nil
}

func (h *Hub) mcpClose(i mcpInspector) {
	h.mu.Lock()
	delete(mcpOf(h).inspectors, i)
	h.mu.Unlock()
	i.Close()
}

// requestMcp：mcpCheck：切到儀表板時送（不帶 force：5 分鐘內查過就只重送），明細的「重新檢查」帶 force。精簡模式的帳戶不載入 MCP，不查
func (h *Hub) requestMcp(force bool) {
	m := mcpOf(h)
	now := nowMs()
	for _, a := range h.mcpAccounts() {
		if a.SafeMode {
			continue
		}
		s := m.accounts[a.ID]
		if !mcpShouldCheck(s, now, force) {
			continue
		}
		if s == nil {
			s = &accountMcpState{}
			m.accounts[a.ID] = s
		}
		s.checking = true
		go h.checkAccountMcp(a.ID)
	}
	h.postMcp()
}

func (h *Hub) checkAccountMcp(accountID string) {
	servers, err := h.mcpQuery(accountID)
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	if s := mcpOf(h).accounts[accountID]; s != nil {
		s.checking = false
		applyMcpStatus(s, servers, err)
	}
	h.postMcp()
}

// mcpQuery：開程序、問狀態、關掉（沒持有 h.mu 時呼叫）
func (h *Hub) mcpQuery(accountID string) ([]mcpServer, error) {
	i, err := h.mcpOpen(accountID)
	if err != nil {
		return nil, err
	}
	defer h.mcpClose(i)
	return i.Status(context.Background())
}

func applyMcpStatus(s *accountMcpState, servers []mcpServer, err error) {
	s.checkedAt = nowMs()
	if err == nil {
		s.servers, s.hasServers, s.err = servers, true, ""
		return
	}
	s.err = err.Error()
	if s.err == "" {
		s.err = "查不到 MCP 狀態"
	}
}

// mcpAccountAction：mcpAction：authenticate（需要授權的伺服器）在瀏覽器開授權頁、等到授權完成；reconnect 在檢查用的程序重新連線並重新檢查。
// 都只認這個帳戶最近一次查到的伺服器名稱；成功後對這個帳戶開著的對話送重新連線。結果只對送指令的視窗提示
func (h *Hub) mcpAccountAction(v *View, accountID, server, action string) {
	a := h.account(accountID)
	if a == nil || (a.Provider != "Claude" && a.Provider != "Codex") || a.SafeMode || (action != "authenticate" && action != "reconnect") {
		return
	}
	s := mcpOf(h).accounts[a.ID]
	known := false
	if s != nil {
		for _, sv := range s.servers {
			known = known || sv.Name == server
		}
	}
	if server == "" || !known {
		h.toast(v, "找不到這個 MCP 伺服器，請先重新檢查")
		return
	}
	if s.checking || s.authorizing != "" {
		h.toast(v, "這個帳戶的 MCP 正在檢查或授權，請稍候")
		return
	}
	if action == "authenticate" {
		s.authorizing = server
		go h.authorizeMcp(v, a.ID, server)
	} else {
		s.checking = true
		go h.reconnectMcp(v, a.ID, server)
	}
	h.postMcp()
}

// mcpToast：結果只對送指令的視窗提示（沒持有 h.mu 時呼叫）
func (h *Hub) mcpToast(v *View, text string, isErr bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if isErr {
		h.toastLevel(v, text, "error")
	} else {
		h.toast(v, text)
	}
	h.kick()
}

func (h *Hub) authorizeMcp(v *View, accountID, server string) {
	defer func() {
		h.mu.Lock()
		if s := mcpOf(h).accounts[accountID]; s != nil {
			s.authorizing = ""
		}
		h.postMcp()
		h.kick()
		h.mu.Unlock()
	}()
	i, err := h.mcpOpen(accountID)
	if err != nil {
		h.mcpToast(v, fmt.Sprintf("MCP 伺服器「%s」授權失敗：%s", server, err.Error()), true)
		return
	}
	defer h.mcpClose(i)
	authURL, err := i.Authenticate(context.Background(), server)
	if err != nil {
		h.mcpToast(v, fmt.Sprintf("MCP 伺服器「%s」：%s", server, err.Error()), true)
		return
	}
	if authURL != "" {
		openMcpAuthURL(authURL) // 以預設瀏覽器開（只收 http、https）
		h.mcpToast(v, fmt.Sprintf("已在瀏覽器開啟 MCP 伺服器「%s」的授權頁，完成後這裡會自動更新", server), false)
	}
	deadline := time.Now().Add(mcpAuthLimit)
	for {
		servers, err := i.Status(context.Background())
		if err == nil {
			var cur *mcpServer
			for k := range servers {
				if servers[k].Name == server {
					cur = &servers[k]
				}
			}
			h.mu.Lock()
			if s := mcpOf(h).accounts[accountID]; s != nil {
				applyMcpStatus(s, servers, nil)
			}
			h.postMcp()
			h.mu.Unlock()
			var now, auth string
			if cur != nil {
				now, auth = cur.Status, cur.AuthStatus
			}
			authorized := auth == "oAuth" || auth == "bearerToken"
			if authorized || (auth != "notLoggedIn" && now != "starting" && !mcpAwaitingAuth(now)) {
				reconnected := 0
				if now == "connected" {
					h.mu.Lock()
					reconnected = h.reconnectLiveConversations(accountID, server)
					h.mu.Unlock()
				}
				if authorized || now == "connected" {
					text := fmt.Sprintf("MCP 伺服器「%s」已授權", server)
					if reconnected > 0 {
						text += fmt.Sprintf("，開著的 %d 個對話已重新連線", reconnected)
					}
					h.mcpToast(v, text, false)
				} else {
					h.mcpToast(v, fmt.Sprintf("MCP 伺服器「%s」尚未確認授權，請到明細看狀態", server), true)
				}
				return
			}
		}
		// 不用使用者做什麼（沒有授權網址）卻還是要授權：不再等
		if authURL == "" || !time.Now().Before(deadline) {
			why := "在 5 分鐘內沒有完成授權"
			if authURL == "" {
				why = "沒有給授權網址"
			}
			h.mcpToast(v, fmt.Sprintf("MCP 伺服器「%s」%s，可以再按一次授權", server, why), true)
			return
		}
		time.Sleep(mcpAuthPollInterval)
	}
}

func (h *Hub) reconnectMcp(v *View, accountID, server string) {
	defer func() {
		h.mu.Lock()
		if s := mcpOf(h).accounts[accountID]; s != nil {
			s.checking = false
		}
		h.postMcp()
		h.kick()
		h.mu.Unlock()
	}()
	i, err := h.mcpOpen(accountID)
	if err != nil {
		h.mcpToast(v, fmt.Sprintf("MCP 伺服器「%s」重新連線失敗：%s", server, err.Error()), true)
		return
	}
	defer h.mcpClose(i)
	actErr := i.Reconnect(context.Background(), server)
	servers, statusErr := i.Status(context.Background())
	h.mu.Lock()
	if s := mcpOf(h).accounts[accountID]; s != nil {
		applyMcpStatus(s, servers, statusErr)
	}
	h.mu.Unlock()
	now := ""
	for _, sv := range servers {
		if sv.Name == server {
			now = sv.Status
		}
	}
	switch {
	case now == "connected":
		h.mu.Lock()
		n := h.reconnectLiveConversations(accountID, server)
		h.mu.Unlock()
		text := fmt.Sprintf("MCP 伺服器「%s」連得上", server)
		if n > 0 {
			text += fmt.Sprintf("，開著的 %d 個對話已重新連線", n)
		}
		h.mcpToast(v, text, false)
	case actErr == nil && (now == "notStarted" || now == "starting" || now == "unknown"):
		h.mcpToast(v, fmt.Sprintf("已重新載入 MCP 伺服器「%s」的設定，目前尚未確認連線", server), false)
	default:
		text := fmt.Sprintf("MCP 伺服器「%s」還是連不上", server)
		if actErr != nil {
			text += "：" + actErr.Error()
		}
		h.mcpToast(v, text, true)
	}
}

// reconnectLiveConversations：這個帳戶開著程序的對話都送重新連線（Claude 是 mcp_reconnect、Codex 是 config/mcpServer/reload）
// （授權好之後用上新的權杖、伺服器恢復之後接回來）；不開新的程序。回傳送了幾個（結果不等）。呼叫時持有 h.mu
func (h *Hub) reconnectLiveConversations(accountID, server string) int {
	n := 0
	for _, c := range h.convs {
		if c.Meta.AccountID != accountID {
			continue
		}
		switch c.Meta.Provider {
		case "Claude":
			if c.sess != nil && c.sess.Alive() {
				_ = c.sess.ControlAsync(map[string]any{"subtype": "mcp_reconnect", "serverName": server})
				n++
			}
		case "Codex":
			if p := codexOf(c); p != nil && p.cl.Alive() {
				cl := p.cl
				go func() { _, _ = cl.CallTimeout("config/mcpServer/reload", map[string]any{}, 60*time.Second) }()
				n++
			}
		}
	}
	return n
}

// postMcp：mcp 訊息給所有主視窗（呼叫時持有 h.mu）
func (h *Hub) postMcp() {
	m := mcpOf(h)
	view := map[string]any{}
	for _, a := range h.mcpAccounts() {
		view[a.ID] = mcpRenderAccount(m.accounts[a.ID], a.SafeMode)
	}
	msg := map[string]any{"type": "mcp", "mcp": map[string]any{"accounts": view}}
	for v := range h.views {
		if v.ready && v.mode == "main" {
			h.sendTo(v, msg)
		}
	}
}
