package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 帳戶連結的本機紀錄 sync/account-links.json（不加欄位到 Account）：每個本機帳戶的
//   - claim：「在這台登入」宣告要連到的邏輯帳戶（伺服器連好之後以目錄的對應為準，宣告留著無害）
//   - orgId／orgEmail：auth status 給的 Claude 組織與當時的信箱（信箱換了就不再採用）
//   - published：發布過的身分鍵（sync-protocol 13.2：org 一時查不到時沿用，不讓身分鍵跳來跳去）
// 不放權杖或任何憑證內容。檔案只在 h.mu 底下讀寫。

type accountLinkEntry struct {
	Claim     string `json:"logicalAccountId,omitempty"`
	OrgID     string `json:"orgId,omitempty"`
	OrgEmail  string `json:"orgEmail,omitempty"`
	Published string `json:"identityKey,omitempty"`
}

type accountLinkFile struct {
	Accounts map[string]*accountLinkEntry `json:"accounts"`
}

func accountLinksPath(root string) string { return filepath.Join(syncDir(root), "account-links.json") }

// accountLinks：這台的連結紀錄（第一次用時讀檔；持有 h.mu）
func (cs *catState) accountLinks(root string) map[string]*accountLinkEntry {
	if cs.links != nil {
		return cs.links
	}
	cs.links = map[string]*accountLinkEntry{}
	if b, err := os.ReadFile(accountLinksPath(root)); err == nil {
		var f accountLinkFile
		if json.Unmarshal(b, &f) == nil {
			for id, e := range f.Accounts {
				if e != nil && syncproto.IsLocalAccountID(id) {
					cs.links[id] = e
				}
			}
		}
	}
	return cs.links
}

func (cs *catState) saveAccountLinks(root string) {
	_ = os.MkdirAll(syncDir(root), 0o700)
	writeJSON(accountLinksPath(root), accountLinkFile{Accounts: cs.links})
}

// linkEntry：取（沒有就建）某個本機帳戶的紀錄
func (cs *catState) linkEntry(root, local string) *accountLinkEntry {
	m := cs.accountLinks(root)
	e := m[local]
	if e == nil {
		e = &accountLinkEntry{}
		m[local] = e
	}
	return e
}

// forgetAccountLink：本機帳戶移除時刪掉它的紀錄
func (cs *catState) forgetAccountLink(root, local string) {
	if _, ok := cs.accountLinks(root)[local]; ok {
		delete(cs.links, local)
		cs.saveAccountLinks(root)
	}
}

// claudeAuthOrgID：`claude auth status --json` 輸出裡 loggedIn 那個物件的 orgId（C# 的 ResolveClaudeOrgId 第一個來源）；不合格回空字串
func claudeAuthOrgID(output string) string {
	obj := findJSONObject(output, "loggedIn")
	if obj == nil {
		return ""
	}
	org, _ := obj["orgId"].(string)
	org = strings.TrimSpace(org)
	if !syncproto.IsValidOrgID(org) {
		return ""
	}
	return org
}

// claudeOrgHint：未確認的設定檔組織只用來比對宣告，不拿它建立身分鍵。
func claudeOrgHint(a *Account, resolved string) string {
	if resolved != "" {
		return ""
	}
	legacy, path := a.claudeGlobalConfigPaths()
	if pathExists(legacy) {
		path = legacy
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var c struct {
		OAuth struct {
			Email string `json:"emailAddress"`
			Org   string `json:"organizationUuid"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(b, &c) != nil || !strings.EqualFold(c.OAuth.Email, a.email) || a.email == "" || !syncproto.IsValidOrgID(c.OAuth.Org) {
		return ""
	}
	return c.OAuth.Org
}

// catalogLoginEmail：只有宣告目錄帳戶的 Claude 登入才帶預期信箱。持有 h.mu。
func (h *Hub) catalogLoginEmail(a *Account) string {
	if a.Provider != "Claude" {
		return ""
	}
	s := syncerOf(h)
	if s == nil {
		return ""
	}
	cs := catOf(s)
	e := cs.accountLinks(s.root)[a.ID]
	if e == nil || e.Claim == "" {
		return ""
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	ca := cs.accountLocked(e.Claim)
	if ca == nil || ca.ExpectedEmail == nil {
		return ""
	}
	return *ca.ExpectedEmail
}

func catalogClaudeLoginArgs(email string) []string {
	args := []string{"auth", "login", "--claudeai"}
	if validLoginEmail(email) {
		args = append(args, "--email", email)
	}
	return args
}

// validLoginEmail：C# 的 LoginEmailArgument，避免信箱內容成為 CLI 旗標或命令文字。
func validLoginEmail(email string) bool {
	if email == "" || len(email) > 254 || email[0] == '-' {
		return false
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at == len(email)-1 || strings.LastIndexByte(email, '@') != at {
		return false
	}
	for i, c := range []byte(email) {
		if i == at {
			continue
		}
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || i < at && (c == '_' || c == '+')) {
			return false
		}
	}
	return true
}
