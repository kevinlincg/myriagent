package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 自動重新命名跨代理（C# AutoTitleRules.PlanAccounts／MethodFor／BuildCodexArgs／BuildAntigravityArgs／BuildGrokArgs／ParseCodex／ParseAntigravity／ParseGrok、
// AutoTitleRunner）：四種 CLI 都能單發無頭呼叫模型，所以這個對話的帳戶先試，再借用其他已登入、還有額度的帳戶（同種代理優先）。

var agyTitleConvIDRe = regexp.MustCompile(`(?:brain[\\/]|"?(?:conversation_id|conversationId)"?\s*[=:]\s*"?)([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)

// ---- 額度（C# AccountSwitchRules.HasQuota／AppliesToModel） ----

func isDefaultModel(m string) bool {
	m = strings.TrimSpace(m)
	return m == "" || strings.EqualFold(m, "default")
}

// windowAppliesToModel：時間窗管不管這個模型：模型專屬的每週上限（weekly:Opus）只管名稱含它的模型，
// Antigravity 的模型分桶只管對應家族；帳戶預設模型一律算，其他時間窗都算
func windowAppliesToModel(w usageWindow, model string) bool {
	if strings.HasPrefix(w.Key, "weekly:") {
		if isDefaultModel(model) {
			return true
		}
		scope := strings.TrimSpace(strings.TrimPrefix(w.Key, "weekly:"))
		return scope == "" || strings.Contains(strings.ToLower(model), strings.ToLower(scope))
	}
	if strings.HasPrefix(w.Key, agyUsageKeyPrefix) && !isDefaultModel(model) {
		m := strings.ToLower(strings.TrimSpace(model))
		gemini := strings.Contains(m, "gemini")
		third := strings.Contains(m, "claude") || strings.Contains(m, "gpt") || strings.Contains(m, "o3") || strings.Contains(m, "o4")
		key, label := strings.ToLower(w.Key), w.Label
		geminiBucket := strings.Contains(key, "gemini") || (label != "" && strings.Contains(label, "Gemini") && !strings.Contains(label, "Claude"))
		thirdBucket := strings.Contains(key, "3p") || strings.Contains(key, "claude") || (label != "" && strings.Contains(label, "Claude/GPT"))
		if gemini && thirdBucket {
			return false
		}
		if third && geminiBucket {
			return false
		}
	}
	return true
}

// hasQuota：還有額度：適用的時間窗（重置時間已過的先歸零）都沒有鎖定、使用率未滿 100%。沒有用量資料不算沒額度
func hasQuota(windows []usageWindow, model string, nowMs int64) bool {
	for _, w := range applyUsageResets(windows, nowMs) {
		if windowAppliesToModel(w, model) && (w.Locked || w.Percent >= 100) {
			return false
		}
	}
	return true
}

// titleModel：產生標題用的模型（看額度時只算管這個模型的時間窗）：Claude 是 atModel，其他用帳戶預設
func titleModel(provider string) string {
	if provider == "Claude" {
		return atModel
	}
	return ""
}

// planTitleAccounts：依序嘗試產生標題的帳戶：這個對話的帳戶先（它的代理能產生標題、不是未登入或沒安裝、用量快照看得出還有額度），
// 再借用其他已登入訂閱（ready）、還有額度的帳戶：同種代理優先、再照代理的順序、同種照帳戶順序
func (h *Hub) planTitleAccounts(ownID string, nowMs int64) []*Account {
	usable := func(a *Account) bool {
		var windows []usageWindow
		if a.rt.usage != nil {
			windows = a.rt.usage.Windows
		}
		return hasQuota(windows, titleModel(a.Provider), nowMs)
	}
	var plan []*Account
	own := h.account(ownID)
	if own != nil && usable(own) && own.status != "notLoggedIn" && own.status != "notInstalled" {
		plan = append(plan, own)
	}
	type cand struct {
		a     *Account
		order int
	}
	var others []cand
	for i, a := range h.accounts {
		if (own == nil || a.ID != own.ID) && a.status == "ready" && usable(a) {
			others = append(others, cand{a, i})
		}
	}
	provRank := func(p string) int {
		for i, x := range providerKeys {
			if x == p {
				return i
			}
		}
		return len(providerKeys)
	}
	sort.SliceStable(others, func(i, j int) bool {
		si, sj := 1, 1
		if own != nil {
			if others[i].a.Provider == own.Provider {
				si = 0
			}
			if others[j].a.Provider == own.Provider {
				sj = 0
			}
		}
		if si != sj {
			return si < sj
		}
		if pi, pj := provRank(others[i].a.Provider), provRank(others[j].a.Provider); pi != pj {
			return pi < pj
		}
		if others[i].order != others[j].order {
			return others[i].order < others[j].order
		}
		return others[i].a.ID < others[j].a.ID
	})
	for _, o := range others {
		plan = append(plan, o.a)
	}
	return plan
}

// ---- 跑 CLI ----

// runTitleRequest：依帳戶的代理種類跑一次（背景執行緒呼叫）
func runTitleRequest(ctx context.Context, r autoTitleRequest) autoTitleResult {
	switch r.provider {
	case "Codex":
		return runCodexTitle(ctx, r)
	case "Antigravity":
		return runAgyTitle(ctx, r)
	case "Grok":
		return runGrokTitle(ctx, r)
	}
	return runClaudeTitle(ctx, r)
}

func titleTempDir() string {
	d := filepath.Join(titleCacheDir(), "autotitle-tmp")
	_ = os.MkdirAll(d, 0o755)
	return d
}

// codexTitleArgs：指示是提示、節錄從 stdin 附在後面、不留紀錄、非 git 資料夾也照跑、唯讀沙箱、低推理強度，最後的回覆寫進 outputFile
func codexTitleArgs(outputFile string) []string {
	return []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "--color", "never",
		"-c", `model_reasoning_effort="low"`, "--output-last-message", outputFile, atInstructions}
}

func runCodexTitle(ctx context.Context, r autoTitleRequest) autoTitleResult {
	out := filepath.Join(titleTempDir(), "codex-"+newUUID()+".txt")
	defer os.Remove(out)
	stdout, stderr, code, timedOut := runTitleProc(ctx, r.exe, codexTitleArgs(out), r.env, r.excerpt)
	b, _ := os.ReadFile(out)
	return parseCodexTitle(code, stdout, stderr, string(b), timedOut)
}

// parseCodexTitle：成功（結束碼 0）取最後回覆檔的內容；失敗說明原因（stderr 裡的錯誤行，沒有就最後一行）
func parseCodexTitle(code int, stdout, stderr, lastMessage string, timedOut bool) autoTitleResult {
	if timedOut {
		return autoTitleResult{err: "執行逾時"}
	}
	if code == 0 {
		if t := cleanTitle(lastMessage); t != "" {
			return autoTitleResult{title: t}
		}
		return autoTitleResult{err: "模型沒有回標題"}
	}
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(stderr+"\n"+stdout, "\r", ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	reason := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if u := strings.ToUpper(lines[i]); strings.HasPrefix(u, "ERROR") {
			reason = lines[i]
			break
		}
	}
	if reason == "" && len(lines) > 0 {
		reason = lines[len(lines)-1]
	}
	if reason == "" {
		return autoTitleResult{err: "結束碼 " + itoa(code)}
	}
	return autoTitleResult{err: "結束碼 " + itoa(code) + "：" + clipTitleRunes(reason, 160)}
}

// agyTitleArgs：指示與節錄併進 -p 提示、JSON 輸出、唯讀規劃模式、沙箱、低推理強度、停用斜線指令；指定 logFile 時放在 -p 前面
func agyTitleArgs(excerpt, logFile string) []string {
	var args []string
	if logFile != "" {
		args = append(args, "--log-file", logFile)
	}
	return append(args, "--output-format", "json", "--print-timeout", "20s", "--disable-slash-commands", "--sandbox",
		"--mode", "plan", "--effort", "low", "-p", atInstructions+"\n\n"+excerpt)
}

func runAgyTitle(ctx context.Context, r autoTitleRequest) autoTitleResult {
	logFile := filepath.Join(titleTempDir(), "agy-"+newUUID()+".log")
	stdout, stderr, code, timedOut := runTitleProc(ctx, r.exe, agyTitleArgs(r.excerpt, logFile), r.env, "")
	res, convID := parseAgyTitle(code, stdout, stderr, timedOut)
	if convID == "" {
		if b, err := os.ReadFile(logFile); err == nil {
			if len(b) > 16*1024 {
				b = b[:16*1024]
			}
			if m := agyTitleConvIDRe.FindStringSubmatch(string(b)); m != nil {
				convID = m[1]
			}
		}
	}
	_ = os.Remove(logFile)
	cleanupAgyTitleArtifacts(r.configDir, convID)
	return res
}

// lastJSONObject：整段是 JSON 物件就用它，不然取最後一行是 JSON 物件的
func lastJSONObject(stdout string) map[string]any {
	t := strings.TrimSpace(stdout)
	if t == "" {
		return nil
	}
	var m map[string]any
	if strings.HasPrefix(t, "{") && json.Unmarshal([]byte(t), &m) == nil {
		return m
	}
	lines := strings.Split(strings.ReplaceAll(t, "\r", ""), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "{") && json.Unmarshal([]byte(l), &m) == nil {
			return m
		}
	}
	return nil
}

// parseAgyTitle：agy -p --output-format json：成功取 response；回傳 conversation_id 供清理臨時對話檔
func parseAgyTitle(code int, stdout, stderr string, timedOut bool) (autoTitleResult, string) {
	js := lastJSONObject(stdout)
	convID := firstNonBlank(str(js, "conversation_id"), str(js, "conversationId"))
	if timedOut {
		return autoTitleResult{err: "執行逾時"}, convID
	}
	isErr, _ := js["is_error"].(bool)
	if strings.EqualFold(str(js, "status"), "ERROR") {
		isErr = true
	}
	if code == 0 && js != nil && !isErr {
		if t := cleanTitle(firstNonBlank(str(js, "response"), str(js, "result"))); t != "" {
			return autoTitleResult{title: t}, convID
		}
		return autoTitleResult{err: "模型沒有回標題"}, convID
	}
	errText := ""
	switch e := js["error"].(type) {
	case string:
		errText = e
	case map[string]any:
		errText = str(e, "message")
	}
	reason := titleFirstLine(errText)
	if reason == "" {
		reason = titleFirstLine(stderr)
	}
	if reason == "" && js == nil {
		reason = titleFirstLine(stdout)
	}
	if reason == "" {
		return autoTitleResult{err: "結束碼 " + itoa(code)}, convID
	}
	return autoTitleResult{err: "結束碼 " + itoa(code) + "：" + reason}, convID
}

// cleanupAgyTitleArtifacts：刪掉 agy 為了產生標題留下的臨時對話（conversations/<id>.db* 與 brain/<id>）；id 不是 UUID 就不動
func cleanupAgyTitleArtifacts(agyHome, convID string) {
	id := strings.ToLower(strings.TrimSpace(convID))
	if agyHome == "" || !codexUUIDRe.MatchString(id) {
		return
	}
	for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
		_ = os.Remove(filepath.Join(agyHome, "conversations", id+suffix))
	}
	_ = os.RemoveAll(filepath.Join(agyHome, "brain", id))
}

// grokTitleArgs：節錄寫在暫存檔以 --prompt-file 傳入（本身即非互動列印模式）、指定 sessionId 以便結束後清理、單輪、低推理強度、停用工具與子代理與網頁搜尋
func grokTitleArgs(promptFile, sessionID string) []string {
	return []string{"--prompt-file", promptFile, "-s", sessionID, "--output-format", "json", "--system-prompt-override", atInstructions,
		"--reasoning-effort", "low", "--max-turns", "1", "--disable-web-search", "--no-subagents", "--no-plan", "--tools", ""}
}

func runGrokTitle(ctx context.Context, r autoTitleRequest) autoTitleResult {
	sid := newUUID()
	promptFile := filepath.Join(titleTempDir(), "grok-"+newUUID()+".txt")
	if err := os.WriteFile(promptFile, []byte(r.excerpt), 0o600); err != nil {
		return autoTitleResult{err: err.Error()}
	}
	defer os.Remove(promptFile)
	stdout, stderr, code, timedOut := runTitleProc(ctx, r.exe, grokTitleArgs(promptFile, sid), r.env, "")
	cleanupGrokTitleSession(r.configDir, sid)
	return parseGrokTitle(code, stdout, stderr, timedOut)
}

// parseGrokTitle：grok --output-format json：相容 JSON 封套（result／response）與純文字輸出
func parseGrokTitle(code int, stdout, stderr string, timedOut bool) autoTitleResult {
	if timedOut {
		return autoTitleResult{err: "執行逾時"}
	}
	js := lastJSONObject(stdout)
	text := stdout
	if js != nil {
		text = firstNonBlank(str(js, "result"), str(js, "response"))
	}
	isErr, _ := js["is_error"].(bool)
	if code == 0 && !isErr {
		if t := cleanTitle(text); t != "" {
			return autoTitleResult{title: t}
		}
		return autoTitleResult{err: "模型沒有回標題"}
	}
	reason := ""
	if isErr {
		reason = titleFirstLine(text)
	}
	if reason == "" {
		reason = titleFirstLine(stderr)
	}
	if reason == "" {
		if js == nil {
			reason = titleFirstLine(stdout)
		} else {
			reason = titleFirstLine(str(js, "error"))
		}
	}
	if reason == "" {
		return autoTitleResult{err: "結束碼 " + itoa(code)}
	}
	return autoTitleResult{err: "結束碼 " + itoa(code) + "：" + reason}
}

// cleanupGrokTitleSession：刪掉 grok 為了產生標題留下的 session（sessions/<專案>/<id>）；專案資料夾空了（或只剩 prompt_history.jsonl）也刪
func cleanupGrokTitleSession(grokHome, sessionID string) {
	id := strings.ToLower(strings.TrimSpace(sessionID))
	root := filepath.Join(grokHome, "sessions")
	if grokHome == "" || !codexUUIDRe.MatchString(id) {
		return
	}
	projects, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, p := range projects {
		target := filepath.Join(root, p.Name(), id)
		if st, err := os.Stat(target); err != nil || !st.IsDir() {
			continue
		}
		_ = os.RemoveAll(target)
		rest, _ := os.ReadDir(filepath.Join(root, p.Name()))
		if len(rest) == 0 || (len(rest) == 1 && !rest[0].IsDir() && strings.EqualFold(rest[0].Name(), "prompt_history.jsonl")) {
			_ = os.RemoveAll(filepath.Join(root, p.Name()))
		}
	}
}
