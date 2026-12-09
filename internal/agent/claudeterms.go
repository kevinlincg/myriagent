package agent

import (
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Claude 帳戶要先回答 Anthropic 更新的使用條款（照 C# 的 ClaudeStartupFailureRules.cs、AgentHub.ClaudeTerms.cs；
// CLI 2.1.337 的 startup_failure_reason consumer_terms_*；web-protocol 的 Header.claudeTerms、claudeTermsTerminal）：
// app 開的 claude 沒有終端機可以詢問，直接拒絕啟動，那個帳戶的對話全部開不了。錯誤訊息照常加進對話（中文說明），
// 另外在輸入框上方常駐一行：要在終端機回答的給「開終端機處理」（以這個帳戶的設定資料夾開互動的 claude），要到網頁同意的給網址。
// 只在記憶體：CLI 下次成功啟動（system init）、換了帳戶就拿掉。

// claudeStartupFailureVar：請 CLI 把啟動失敗寫成結構化的 result（沒設時有些原因只印在 stderr）
const claudeStartupFailureVar = "CLAUDE_CODE_STARTUP_FAILURE_RESULTS=1"

// claudeStartupFailure：result 帶的啟動失敗原因
type claudeStartupFailure struct {
	reason   string
	message  string // 給使用者看的說明（中文；CLI 的原文接在後面）
	terms    string // "terminal"／"web"：要先回答使用條款時怎麼回答；其他原因是空字串
	termsURL string // 到網頁同意時的網址（只收 claude.ai／claude.com／anthropic.com 的 https）
}

// claudeStartupFailureOf：result 帶了 startup_failure_reason 就是啟動失敗；沒有回 nil
func claudeStartupFailureOf(result map[string]any) *claudeStartupFailure {
	reason, _ := result["startup_failure_reason"].(string)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil
	}
	var texts []string
	if errs, ok := result["errors"].([]any); ok {
		for _, e := range errs {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				texts = append(texts, strings.TrimSpace(s))
			}
		}
	}
	original := strings.Join(texts, "\n")
	f := &claudeStartupFailure{reason: reason}
	switch reason {
	case "consumer_terms_review_in_terminal":
		f.terms = "terminal"
	case "consumer_terms_accept_on_web":
		f.terms = "web"
		f.termsURL = claudeTermsURL(original)
	}
	f.message = describeClaudeStartupFailure(reason, original, f.termsURL)
	return f
}

// describeClaudeStartupFailure：給使用者看的說明：已知原因一句中文、說明怎麼處理，後面接 CLI 的原文（不認得的原因只有原文）
func describeClaudeStartupFailure(reason, cliText, termsURL string) string {
	var head string
	switch reason {
	case "consumer_terms_review_in_terminal":
		head = "這個 Claude 帳戶還沒回答 Anthropic 更新的使用條款，app 開的 Claude 沒有終端機可以詢問，所以拒絕開始。" +
			"請在對話所在的電腦按輸入框上方的「開終端機處理」，在跳出的視窗裡看完並回答，關掉視窗後再送一次。"
	case "consumer_terms_accept_on_web":
		head = "這個 Claude 帳戶要先到 claude.ai 同意 Anthropic 更新的使用條款才能使用（網頁登入的要是同一個帳戶），同意之後再送一次。"
		if termsURL != "" {
			// 網址自成一段：後面接著中文時 Markdown 的自動連結會把中文也算進網址
			head += "\n\n" + termsURL
		}
	case "resume_target_not_found":
		head = "找不到要接續的 Claude 對話紀錄（可能被刪除或搬走了），這次沒有開始。"
	case "cwd_unavailable":
		head = "工作資料夾不見了或讀不到（被刪除、搬走或沒有權限），Claude 拒絕開始。請換一個工作資料夾再送。"
	case "config_file_invalid":
		head = "Claude 的設定檔不是正確的 JSON，修好之前每次都會拒絕開始（原文說明了是哪個檔、怎麼修）。"
	case "shell_tool_missing":
		head = "這台電腦找不到 Git Bash，PowerShell 也不能用，Claude 沒有可以執行指令的工具，拒絕開始。"
	case "temp_dir_unusable":
		head = "Claude 的暫存資料夾不安全或建立不了，拒絕開始。"
	case "session_held_by_background":
		head = "這個 Claude 對話正在別處以背景工作階段執行，現在不能接續。"
	case "cli_version_too_old":
		head = "這個 Claude Code 版本太舊，Anthropic 不再接受，請更新 Claude Code。"
	case "proxy_invalid":
		head = "代理伺服器（proxy）的設定不是完整的網址，Claude 拒絕開始。"
	case "org_signin_ended":
		head = "這個帳戶的組織登入已經結束（Claude 已移除那個登入），請重新登入。"
	case "org_config_refused":
		head = "組織的設定拒絕了這個登入（工作階段過期、被撤銷，或組織不讓這個帳戶用 Claude Code），請重新登入或請管理員處理。"
	case "org_config_required_unavailable":
		head = "組織要求的設定載入不了（網路或 Anthropic 暫時有問題），可以稍後再試。"
	case "worktree_unverified":
		head = "這個對話的 worktree 現在檢查不了，可以稍後再試。"
	case "worktree_resume_refused":
		head = "這個對話的 worktree 沒有通過安全檢查，Claude 拒絕接續。"
	}
	tail := strings.TrimSpace(cliText)
	if head == "" {
		if tail != "" {
			return "Claude 拒絕開始（" + reason + "）：" + tail
		}
		return "Claude 拒絕開始（" + reason + "）"
	}
	if tail != "" {
		return head + "\n\n" + tail
	}
	return head
}

var claudeTermsHosts = []string{"claude.ai", "claude.com", "anthropic.com"}

var claudeTermsURLPattern = regexp.MustCompile(`https://[^\s<>"'）」]+`)

// claudeTermsURL：說明裡的同意網址：第一個 https 網址、主機是 claude.ai／claude.com／anthropic.com（含子網域）；沒有回空字串
func claudeTermsURL(text string) string {
	for _, m := range claudeTermsURLPattern.FindAllString(text, -1) {
		cand := strings.TrimRight(m, ".,;)）」>\"'")
		u, err := url.Parse(cand)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			continue
		}
		host := strings.ToLower(u.Hostname())
		for _, h := range claudeTermsHosts {
			if host == h || strings.HasSuffix(host, "."+h) {
				return u.String()
			}
		}
	}
	return ""
}

// claudeTermsState：這個對話要先回答的使用條款（accountID：被拒絕的是哪個帳戶，對話換了帳戶就不算）
type claudeTermsState struct {
	accountID string
	action    string
	url       string
}

// noteClaudeTerms：啟動失敗的 result 要先回答使用條款時記下來，標頭多一行處理的入口。呼叫時持有 h.mu
func (h *Hub) noteClaudeTerms(c *Conv, f *claudeStartupFailure) {
	if f == nil || f.terms == "" {
		return
	}
	c.terms = &claudeTermsState{accountID: c.Meta.AccountID, action: f.terms, url: f.termsURL}
	c.dirtyHeader = true
}

// forgetClaudeTerms：CLI 成功啟動了，不用再回答。呼叫時持有 h.mu
func (c *Conv) forgetClaudeTerms() {
	if c.terms != nil {
		c.terms = nil
		c.dirtyHeader = true
	}
}

// headerClaudeTerms：標頭的 claudeTerms：{account, action:"terminal"|"web", url}；沒有或換了帳戶是 nil。呼叫時持有 h.mu
func (h *Hub) headerClaudeTerms(c *Conv) any {
	t := c.terms
	if t == nil || t.accountID != c.Meta.AccountID {
		return nil
	}
	label := "這個帳戶"
	if a := h.account(t.accountID); a != nil {
		label = a.Label
	}
	var u any
	if t.url != "" {
		u = t.url
	}
	return map[string]any{"account": label, "action": t.action, "url": u}
}

// consoleDirLauncher：可以指定工作資料夾的終端機（systemConsole、directConsole）；沒有的退回家目錄
type consoleDirLauncher interface {
	StartIn(path string, args, env []string, title, workDir string) (consoleProc, string, error)
}

func init() {
	registerCommand("claudeTermsTerminal", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.openClaudeTermsTerminal(v, c)
	})
}

// openClaudeTermsTerminal：開終端機回答使用條款（claudeTermsTerminal）：以這個帳戶的設定資料夾開互動的 claude，
// 工作資料夾是對話的（不存在時用使用者資料夾）。結果只送 toast。換了帳戶、沒有 claudeTerms、不是終端機的不做事。呼叫時持有 h.mu
func (h *Hub) openClaudeTermsTerminal(v *View, c *Conv) {
	if c == nil || c.terms == nil || c.terms.action != "terminal" || c.terms.accountID != c.Meta.AccountID {
		return
	}
	a := h.account(c.terms.accountID)
	if a == nil || a.Provider != "Claude" {
		h.toastLevel(v, "找不到這個 Claude 帳戶", "error")
		return
	}
	cli := h.clis["Claude"]
	if cli == nil || cli.path == "" {
		h.toastLevel(v, "找不到 Claude Code，請先在設定頁安裝", "error")
		return
	}
	home, _ := os.UserHomeDir()
	cwd := c.workDir(h)
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		cwd = home
	}
	console := h.ar().console
	var (
		proc   consoleProc
		manual string
		err    error
	)
	if d, ok := console.(consoleDirLauncher); ok {
		proc, manual, err = d.StartIn(cli.path, nil, accountEnv(a), "Claude", cwd)
	} else {
		proc, manual, err = console.Start(cli.path, nil, accountEnv(a), "Claude")
	}
	switch {
	case err == errNoTerminal:
		h.toastLevel(v, "找不到可以開啟的終端機，請自己在終端機執行："+manual+"，看完並回答更新的使用條款後再送一次", "error")
	case err != nil:
		h.toastLevel(v, "開不了終端機視窗："+err.Error(), "error")
	default:
		// 視窗是使用者自己關的，不必等它（開出去的程序在背景由 shell 收尾）
		if proc != nil {
			go proc.Wait(a.lifetime())
		}
		h.toastLevel(v, "已開啟終端機視窗：在裡面看完並回答更新的使用條款，關掉視窗後再送一次", "info")
	}
}
