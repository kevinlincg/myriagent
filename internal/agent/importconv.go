package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/render"
)

// 匯入本機外部 CLI 的歷史對話（web-protocol 的 listExternalConversations／importExternalConversation；
// C# AgentHub.ExternalImport.cs、ExternalConversationImporter.cs、ExternalConversationRules.cs）：唯讀掃描帳戶設定資料夾裡的逐字稿，
// 列出尚未匯入的，使用者點選後讀完整紀錄建立 SessionStarted=true 的正式對話，之後以原 CLI session 續接。
// 四種 CLI 都支援：Claude（projects/*/*.jsonl，這個檔）、Codex（importconv_codex.go：thread/list 與 rollout）、
// Antigravity（importconv_agy.go）、Grok（importconv_grok.go）。工作資料夾只認這台存在的資料夾

const (
	importHeadScan     = 1024 * 1024
	importTailScan     = 512 * 1024
	importFullHead     = 512 * 1024
	importFullTail     = 8*1024*1024 - 512*1024
	importMaxFiles     = 120
	importMaxResults   = 100
	importMaxTitle     = 60
	importToolOutputCh = 20000
)

func init() {
	registerCommand("listExternalConversations", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.listExternalConversations(v, str(msg, "requestId"))
	})
	registerCommand("importExternalConversation", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.importExternalConversation(v, str(msg, "sourceKey"), msg["paneId"])
	})
}

type externalCandidate struct {
	SourceKey, AccountID, AccountLabel, Provider string
	SessionID, Title, WorkingDirectory, FilePath string
	UpdatedAt                                    int64
	MessageCount                                 int
	CodexHome                                    string // Codex：用 app-server 的 thread API 匯入時的來源 CODEX_HOME（沒有檔案路徑）
}

type externalImport struct {
	SessionID, Title, WorkingDirectory string
	CreatedAt, UpdatedAt               int64
	Items                              []*Item
}

// importCaches：每個 Hub 最近一次掃描的快取（sourceKey → 候選；網頁只能用宿主算的雜湊鍵點選，不能傳任意路徑）
var importCaches sync.Map // *Hub → *importCache

type importCache struct {
	mu sync.Mutex
	m  map[string]externalCandidate
}

func cacheOf(h *Hub) *importCache {
	c, _ := importCaches.LoadOrStore(h, &importCache{m: map[string]externalCandidate{}})
	return c.(*importCache)
}

func (h *Hub) listExternalConversations(v *View, requestID string) {
	type target struct{ id, label, provider, dir string }
	var targets []target
	for _, a := range h.accounts {
		targets = append(targets, target{a.ID, a.Label, a.Provider, a.resolveConfigDir()})
	}
	codexExe := ""
	if cli := h.clis["Codex"]; cli != nil {
		codexExe = cli.path
	}
	root := h.root
	existing := map[string]bool{}
	for _, c := range h.convs {
		if !c.Meta.IsDraft && c.Meta.SessionID != "" {
			existing[externalSessionKey(c.Meta.Provider, c.Meta.AccountID, c.Meta.SessionID)] = true
		}
	}
	go func() {
		bySession := map[string]externalCandidate{}
		seenDir := map[string]bool{}
		for _, t := range targets {
			if t.dir == "" || seenDir[t.id+"|"+t.dir] {
				continue
			}
			seenDir[t.id+"|"+t.dir] = true
			var found []externalCandidate
			switch t.provider {
			case "Claude":
				found = scanClaudeAccount(t.id, t.label, t.dir)
			case "Codex":
				found = scanCodexAccount(codexExe, root, t.id, t.label, t.dir)
			case "Antigravity":
				found = scanAgyAccount(t.id, t.label, t.dir)
			case "Grok":
				found = scanGrokAccount(t.id, t.label, t.dir)
			}
			for _, cand := range found {
				key := externalSessionKey(cand.Provider, cand.AccountID, cand.SessionID)
				if existing[key] {
					continue
				}
				if prev, ok := bySession[key]; !ok || cand.UpdatedAt > prev.UpdatedAt {
					bySession[key] = cand
				}
			}
		}
		found := make([]externalCandidate, 0, len(bySession))
		for _, c := range bySession {
			found = append(found, c)
		}
		sort.Slice(found, func(i, j int) bool { return found[i].UpdatedAt > found[j].UpdatedAt })
		if len(found) > importMaxResults {
			found = found[:importMaxResults]
		}
		cache := cacheOf(h)
		cache.mu.Lock()
		cache.m = map[string]externalCandidate{}
		items := make([]map[string]any, 0, len(found))
		for _, c := range found {
			cache.m[c.SourceKey] = c
			var wd any
			if c.WorkingDirectory != "" {
				wd = c.WorkingDirectory
			}
			items = append(items, map[string]any{
				"sourceKey": c.SourceKey, "provider": c.Provider, "accountId": c.AccountID, "accountLabel": c.AccountLabel,
				"sessionId": c.SessionID, "title": c.Title, "workingDirectory": wd, "updatedAt": c.UpdatedAt, "messageCount": c.MessageCount,
			})
		}
		cache.mu.Unlock()
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := h.views[v]; ok {
			h.sendTo(v, map[string]any{"type": "externalConversations", "requestId": requestID, "items": items})
		}
		h.kick()
	}()
}

func (h *Hub) importExternalConversation(v *View, sourceKey string, paneID any) {
	if strings.TrimSpace(sourceKey) == "" {
		return
	}
	cache := cacheOf(h)
	cache.mu.Lock()
	cand, ok := cache.m[sourceKey]
	cache.mu.Unlock()
	if !ok {
		h.toastLevel(v, "找不到這筆外部對話，請重新整理清單後再試", "error")
		return
	}
	if existing := h.findBySession(cand.Provider, cand.AccountID, cand.SessionID); existing != nil {
		cache.mu.Lock()
		delete(cache.m, sourceKey)
		cache.mu.Unlock()
		h.openExisting(v, existing)
		return
	}
	codexExe := ""
	if cli := h.clis["Codex"]; cli != nil {
		codexExe = cli.path
	}
	root := h.root
	go func() {
		data, loadErr := loadExternal(cand, codexExe, root)
		validDir := ""
		if data != nil && data.WorkingDirectory != "" {
			if fi, err := os.Stat(data.WorkingDirectory); err == nil && fi.IsDir() {
				validDir = data.WorkingDirectory
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if data == nil {
			msg := "無法讀取這筆外部對話紀錄（檔案可能已被移除或無對話內容）"
			if loadErr != nil {
				msg = loadErr.Error()
			}
			h.toastLevel(v, msg, "error")
			return
		}
		if existing := h.findBySession(cand.Provider, cand.AccountID, data.SessionID); existing != nil {
			cache.mu.Lock()
			delete(cache.m, sourceKey)
			cache.mu.Unlock()
			h.openExisting(v, existing)
			return
		}
		a := h.account(cand.AccountID)
		if a == nil && cand.Provider != "Codex" {
			for _, x := range h.accounts {
				if x.Provider == cand.Provider {
					a = x
					break
				}
			}
		}
		if a == nil {
			h.toastLevel(v, "找不到對應的帳戶，請先新增或確認帳戶存在", "error")
			return
		}
		d := h.conversationDefault(a.Provider)
		model := "default"
		if d.Model != nil {
			model = *d.Model
		}
		meta := ConvMeta{ID: newID("c"), AccountID: a.ID, Provider: a.Provider, Title: data.Title, Model: model, Effort: "default",
			Permission: d.Permission, CreatedAt: data.CreatedAt, UpdatedAt: data.UpdatedAt, SessionID: data.SessionID, SessionStarted: true}
		if validDir != "" {
			meta.WorkingDirectory, meta.CustomFolder = validDir, true
		}
		c := &Conv{Meta: meta}
		c.init()
		for _, it := range data.Items {
			c.Meta.Seq++
			it.Seq = c.Meta.Seq
			it.ID = "i" + itoa(int(c.Meta.Seq))
			c.Items = append(c.Items, it)
		}
		c.dirtyItems = map[string]bool{}
		h.convs[meta.ID] = c
		cache.mu.Lock()
		delete(cache.m, sourceKey)
		cache.mu.Unlock()
		c.save(h)
		h.pushConversations()
		h.pushAccounts()
		if _, open := h.views[v]; open {
			v.open[meta.ID] = true
			h.sendTo(v, h.conversationMsg(c, paneID))
			h.fireConvEvent(convOpened, v, c)
			h.sendTo(v, map[string]any{"type": "focusConversation", "conversationId": meta.ID})
			h.toastLevel(v, "已匯入對話「"+meta.Title+"」，可直接輸入訊息續接", "success")
		}
	}()
}

// externalSessionKey：清單去重用的鍵；Codex 的 thread 屬於帳戶（各帳戶各有自己的 CODEX_HOME），其他種類只看 session
func externalSessionKey(provider, accountID, sessionID string) string {
	if provider != "Codex" {
		accountID = ""
	}
	return provider + "|" + accountID + "|" + strings.ToLower(strings.TrimSpace(sessionID))
}

// loadExternal：讀完整紀錄；Codex 用 app-server 列出的（沒有檔案）走 thread API，其餘讀逐字稿檔
func loadExternal(c externalCandidate, codexExe, root string) (*externalImport, error) {
	switch c.Provider {
	case "Claude":
		return loadExternalClaude(c), nil
	case "Codex":
		if c.CodexHome != "" {
			if codexExe == "" {
				return nil, errors.New("請先安裝 Codex CLI")
			}
			return codexImportThread(codexExe, root, c)
		}
		return loadExternalCodexRollout(c), nil
	case "Antigravity":
		return loadExternalAgy(c), nil
	case "Grok":
		return loadExternalGrok(c), nil
	}
	return nil, nil
}

func (h *Hub) findBySession(provider, accountID, sessionID string) *Conv {
	for _, c := range h.convs {
		if !c.Meta.IsDraft && c.Meta.Provider == provider && (provider != "Codex" || c.Meta.AccountID == accountID) && strings.EqualFold(c.Meta.SessionID, sessionID) {
			return c
		}
	}
	return nil
}

// openExisting：已經在清單裡的直接開啟原對話（持有 h.mu）
func (h *Hub) openExisting(v *View, c *Conv) {
	if _, ok := h.views[v]; !ok {
		return
	}
	v.open[c.Meta.ID] = true
	h.sendTo(v, h.conversationMsg(c, nil))
	h.fireConvEvent(convOpened, v, c)
	h.sendTo(v, map[string]any{"type": "focusConversation", "conversationId": c.Meta.ID})
	h.toast(v, "這個對話已在清單中，已為你開啟")
}

// ---- 掃描與解析（Claude） ----

func externalSourceKey(provider, accountID, path string) string {
	raw := provider + "|" + accountID + "|" + strings.ToLower(strings.ReplaceAll(strings.TrimSpace(path), "/", `\`))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])[:32]
}

func scanClaudeAccount(accountID, label, configDir string) []externalCandidate {
	projects := filepath.Join(configDir, "projects")
	dirs, err := os.ReadDir(projects)
	if err != nil {
		return nil
	}
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(projects, d.Name()))
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".jsonl") || strings.HasPrefix(strings.ToLower(name), "agent-") {
				continue
			}
			if fi, err := e.Info(); err == nil {
				files = append(files, file{filepath.Join(projects, d.Name(), name), fi.ModTime()})
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if len(files) > importMaxFiles {
		files = files[:importMaxFiles]
	}
	var out []externalCandidate
	for _, f := range files {
		lines := readLinesShared(f.path, importHeadScan, importTailScan)
		if len(lines) == 0 {
			continue
		}
		fallbackID := strings.TrimSuffix(filepath.Base(f.path), ".jsonl")
		parsed := parseClaudeJSONL(fallbackID, lines, f.mod.UnixMilli())
		if parsed == nil {
			continue
		}
		msgs := 0
		for _, it := range parsed.Items {
			if it.Kind == "User" || it.Kind == "Assistant" {
				msgs++
			}
		}
		if msgs < 1 {
			msgs = 1
		}
		updated := parsed.UpdatedAt
		if f.mod.UnixMilli() > updated {
			updated = f.mod.UnixMilli()
		}
		out = append(out, externalCandidate{
			SourceKey: externalSourceKey("Claude", accountID, f.path), AccountID: accountID, AccountLabel: label, Provider: "Claude",
			SessionID: parsed.SessionID, Title: parsed.Title, WorkingDirectory: parsed.WorkingDirectory, UpdatedAt: updated,
			MessageCount: msgs, FilePath: f.path,
		})
	}
	return out
}

func loadExternalClaude(c externalCandidate) *externalImport {
	fi, err := os.Stat(c.FilePath)
	if err != nil {
		return nil
	}
	lines := readLinesShared(c.FilePath, importFullHead, importFullTail)
	if len(lines) == 0 {
		return nil
	}
	return parseClaudeJSONL(c.SessionID, lines, fi.ModTime().UnixMilli())
}

// readLinesShared：唯讀讀逐字稿的行（CLI 可能正在寫）；檔案太大只讀開頭與結尾（各自丟掉被截斷的半行）
func readLinesShared(path string, headBytes, tailBytes int) []string {
	f, err := os.Open(path)
	if err != nil {
		log.Printf("讀取外部 CLI 對話檔失敗（%s）：%v", path, err)
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() <= 0 {
		return nil
	}
	size := fi.Size()
	split := func(b []byte, dropFirst, dropLast bool) []string {
		s := strings.TrimPrefix(string(bytes.ToValidUTF8(b, nil)), "\ufeff")
		parts := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
		if dropFirst && len(parts) > 0 {
			parts = parts[1:]
		}
		if dropLast && len(parts) > 0 {
			parts = parts[:len(parts)-1]
		}
		var out []string
		for _, p := range parts {
			if strings.TrimSpace(p) != "" {
				out = append(out, p)
			}
		}
		return out
	}
	if size <= int64(headBytes)+int64(tailBytes) {
		b, _ := io.ReadAll(f)
		return split(b, false, false)
	}
	var lines []string
	if headBytes > 0 {
		b := make([]byte, headBytes)
		n, _ := io.ReadFull(f, b)
		lines = append(lines, split(b[:n], false, true)...)
	}
	if tailBytes > 0 {
		off := size - int64(tailBytes)
		if off < int64(headBytes) {
			off = int64(headBytes)
		}
		b := make([]byte, size-off)
		n, _ := f.ReadAt(b, off)
		lines = append(lines, split(b[:n], true, false)...)
	}
	return lines
}

var (
	claudeCmdName = regexp.MustCompile(`(?is)<command-name>\s*([^<]+?)\s*</command-name>`)
	claudeCmdArgs = regexp.MustCompile(`(?is)<command-args>\s*(.*?)\s*</command-args>`)
)

// importClean：取第一個有字的行，太長截在 importMaxTitle 加「…」
func importClean(raw string) string {
	for _, l := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return truncateRunesEllipsis(l, importMaxTitle)
		}
	}
	return ""
}

func truncateRunesEllipsis(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// cleanClaudeUserText：使用者訊息裡 CLI 自己加的系統區塊不算（task-notification、local-command、system-reminder）；
// 斜線指令還原成「/指令 參數」，/clear 不算訊息
func cleanClaudeUserText(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	lower := strings.ToLower(t)
	for _, p := range []string{"<task-notification>", "<local-command-caveat>", "<local-command-stdout>", "<system-reminder>"} {
		if strings.HasPrefix(lower, p) {
			return ""
		}
	}
	if m := claudeCmdName.FindStringSubmatch(t); m != nil {
		cmd := strings.TrimSpace(m[1])
		args := ""
		if a := claudeCmdArgs.FindStringSubmatch(t); a != nil {
			args = strings.TrimSpace(a[1])
		}
		if strings.EqualFold(cmd, "/clear") {
			return ""
		}
		if args == "" {
			return cmd
		}
		return cmd + " " + args
	}
	return t
}

func toolResultTextOf(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			m, _ := b.(map[string]any)
			if str(m, "type") == "text" && str(m, "text") != "" {
				parts = append(parts, str(m, "text"))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func parseTimestampMs(v any) (int64, bool) {
	s, _ := v.(string)
	if s == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// parseClaudeJSONL：Claude 逐字稿 → 對話項目；沒有任何使用者或代理訊息回 nil
func parseClaudeJSONL(fallbackSession string, lines []string, fallbackTime int64) *externalImport {
	sessionID := strings.TrimSpace(fallbackSession)
	workDir, explicitTitle := "", ""
	hasCustom := false
	var first, last int64
	var items []*Item
	tools := map[string]*Item{}
	newItem := func(kind, text string, at int64) *Item {
		it := &Item{Kind: kind, Status: "Done", Text: text, Time: at}
		switch kind {
		case "User":
			it.HTML = renderUserText(text)
		default:
			it.HTML = render.Markdown(text)
		}
		return it
	}
	for _, raw := range lines {
		raw = strings.TrimSpace(raw)
		if !strings.HasPrefix(raw, "{") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) != nil {
			continue
		}
		if b, _ := obj["isSidechain"].(bool); b {
			continue
		}
		if b, _ := obj["isMeta"].(bool); b {
			continue
		}
		ts, hasTS := parseTimestampMs(obj["timestamp"])
		if hasTS {
			if first == 0 {
				first = ts
			}
			if ts > last {
				last = ts
			}
		}
		if s := str(obj, "sessionId"); s != "" && sessionID == "" {
			sessionID = s
		}
		if cwd := str(obj, "cwd"); cwd != "" && filepath.IsAbs(cwd) {
			workDir = cwd
		}
		typ := str(obj, "type")
		switch {
		case typ == "custom-title" && str(obj, "customTitle") != "":
			if t := importClean(str(obj, "customTitle")); t != "" {
				explicitTitle, hasCustom = t, true
			}
			continue
		case typ == "ai-title" && !hasCustom && str(obj, "aiTitle") != "":
			if t := importClean(str(obj, "aiTitle")); t != "" {
				explicitTitle = t
			}
			continue
		case typ == "summary" && explicitTitle == "" && str(obj, "summary") != "":
			explicitTitle = importClean(str(obj, "summary"))
			continue
		}
		message, _ := obj["message"].(map[string]any)
		if message == nil {
			continue
		}
		at := fallbackTime
		if hasTS {
			at = ts
		}
		switch typ {
		case "user":
			switch content := message["content"].(type) {
			case string:
				if t := cleanClaudeUserText(content); t != "" {
					items = append(items, newItem("User", t, at))
				}
			case []any:
				var parts []string
				for _, b := range content {
					block, _ := b.(map[string]any)
					switch str(block, "type") {
					case "tool_result":
						if it := tools[str(block, "tool_use_id")]; it != nil {
							if out := toolResultTextOf(block["content"]); strings.TrimSpace(out) != "" {
								it.Output = truncateTail(out, importToolOutputCh)
							}
							if e, _ := block["is_error"].(bool); e {
								it.Status = "Failed"
							}
						}
					case "text":
						if t := cleanClaudeUserText(str(block, "text")); t != "" {
							parts = append(parts, t)
						}
					}
				}
				if len(parts) > 0 {
					items = append(items, newItem("User", strings.Join(parts, "\n\n"), at))
				}
			}
		case "assistant":
			blocks, _ := message["content"].([]any)
			for _, b := range blocks {
				block, _ := b.(map[string]any)
				switch str(block, "type") {
				case "thinking":
					if t := strings.TrimSpace(str(block, "thinking")); t != "" {
						items = append(items, newItem("Thinking", t, at))
					}
				case "text":
					if t := strings.TrimSpace(str(block, "text")); t != "" {
						items = append(items, newItem("Assistant", t, at))
					}
				case "tool_use":
					input, _ := block["input"].(map[string]any)
					d := describeTool(str(block, "name"), input)
					it := &Item{Kind: "Tool", Status: "Done", Time: at, ToolName: d.Name, ToolKind: d.Kind, Title: d.Title,
						Detail: d.Detail, FilePath: d.File, Diff: d.Diff, DiffStats: d.Stats}
					items = append(items, it)
					if id := str(block, "id"); id != "" {
						tools[id] = it
					}
				}
			}
		}
	}
	if sessionID == "" || len(items) == 0 {
		return nil
	}
	var firstUser, firstAssistant string
	for _, it := range items {
		if it.Kind == "User" && firstUser == "" {
			firstUser = it.Text
		}
		if it.Kind == "Assistant" && firstAssistant == "" {
			firstAssistant = it.Text
		}
	}
	if firstUser == "" && firstAssistant == "" {
		return nil
	}
	title := explicitTitle
	if title == "" {
		src := firstUser
		if src == "" {
			src = firstAssistant
		}
		if title = importClean(src); title == "" {
			title = "匯入的對話"
		}
	}
	created, updated := first, last
	if created == 0 {
		created = last
	}
	if created == 0 {
		created = fallbackTime
	}
	if updated == 0 {
		updated = fallbackTime
	}
	if updated < created {
		updated = created
	}
	return &externalImport{SessionID: sessionID, Title: title, WorkingDirectory: workDir, CreatedAt: created, UpdatedAt: updated, Items: items}
}
