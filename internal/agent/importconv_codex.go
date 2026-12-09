package agent

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/render"
)

// 匯入 Codex 的歷史對話（C# ExternalConversationImporter.ScanCodexAccount、ExternalConversationRules.ParseCodexRolloutJsonl、
// CodexThreadHistory.ListAsync／ImportAsync）：優先在來源帳戶的短命 app-server 用 thread/list 列出、thread/items/list 讀完整紀錄；
// app-server 不可用、格式舊或索引還沒收進舊逐字稿時，退回唯讀掃描 sessions/**/rollout-*.jsonl。

var errCodexCursorLoop = errors.New("Codex 傳回重複的分頁游標")

var (
	codexRolloutIDRe = regexp.MustCompile(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)
)

// codexThreadIDFromFileName：rollout-yyyy-MM-ddTHH-mm-ss-<threadId>.jsonl 結尾的 UUID；不符回空字串
func codexThreadIDFromFileName(name string) string {
	base := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	if !strings.HasPrefix(strings.ToLower(base), "rollout-") {
		return ""
	}
	if m := codexRolloutIDRe.FindStringSubmatch(base); m != nil {
		return m[1]
	}
	return ""
}

// parseCodexSessionIndexTitles：session_index.jsonl 的自訂／自動標題（threadId 小寫 → 標題）
func parseCodexSessionIndexTitles(lines []string) map[string]string {
	out := map[string]string{}
	for _, raw := range lines {
		obj := parseJSONLine(raw)
		if obj == nil {
			continue
		}
		id := strings.TrimSpace(str(obj, "id"))
		name := importClean(firstNonBlank(str(obj, "thread_name"), str(obj, "title")))
		if id != "" && name != "" {
			out[strings.ToLower(id)] = name
		}
	}
	return out
}

func parseJSONLine(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "{") {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return nil
	}
	return obj
}

func readCodexIndexTitles(dir string) map[string]string {
	p := filepath.Join(dir, "session_index.jsonl")
	if _, err := os.Stat(p); err != nil {
		return map[string]string{}
	}
	return parseCodexSessionIndexTitles(readLinesShared(p, importHeadScan, importTailScan))
}

func newImportItem(kind, text string, at int64) *Item {
	it := &Item{Kind: kind, Status: "Done", Text: text, Time: at}
	if kind == "User" {
		it.HTML = renderUserText(text)
	} else {
		it.HTML = render.Markdown(text)
	}
	return it
}

// finalizeImport：共用的收尾（C# FinalizeImportData）：沒有使用者或代理訊息就不匯入
func finalizeImport(sessionID, explicitTitle, workDir string, first, last, fallback int64, items []*Item) *externalImport {
	sessionID = strings.TrimSpace(sessionID)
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
	hasMsg := false
	for _, it := range items {
		if it.Kind == "User" || it.Kind == "Assistant" {
			hasMsg = true
		}
	}
	if !hasMsg {
		return nil
	}
	title := explicitTitle
	if title == "" {
		title = importClean(firstNonBlank(firstUser, firstAssistant, "匯入的對話"))
		if title == "" {
			title = "匯入的對話"
		}
	}
	created, updated := first, last
	if created == 0 {
		created = last
	}
	if created == 0 {
		created = fallback
	}
	if updated == 0 {
		updated = fallback
	}
	if updated < created {
		updated = created
	}
	return &externalImport{SessionID: sessionID, Title: title, WorkingDirectory: strings.TrimSpace(workDir), CreatedAt: created, UpdatedAt: updated, Items: items}
}

// importTimestamp：ISO 字串、Unix 秒或毫秒（>1e10）→ 毫秒（C# TryParseTimestamp）
func importTimestamp(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		n := int64(x)
		if n > 10_000_000_000 {
			return n, true
		}
		return n * 1000, true
	case string:
		if strings.TrimSpace(x) == "" {
			return 0, false
		}
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, strings.TrimSpace(x)); err == nil {
				return t.UnixMilli(), true
			}
		}
	}
	return 0, false
}

// codexDescribeRolloutTool：rollout 裡的工具呼叫 → 名稱、種類、一行摘要、細節
func codexDescribeRolloutTool(name, rawArgs string) (toolName, kind, title, detail string) {
	switch name {
	case "exec_command", "shell_command", "shell", "local_shell":
		cmd := rawArgs
		if obj := parseJSONLine(rawArgs); obj != nil {
			cmd = firstNonBlank(str(obj, "cmd"), str(obj, "command"), rawArgs)
		}
		return "執行指令", "bash", firstLine(cmd), strings.TrimSpace(cmd)
	case "apply_patch":
		return "套用修補", "edit", firstLine(rawArgs), strings.TrimSpace(rawArgs)
	}
	return name, "other", firstLine(firstNonBlank(rawArgs, name)), strings.TrimSpace(rawArgs)
}

// parseCodexRollout：Codex rollout（.jsonl）→ 對話項目；子代理的 rollout 或沒有任何訊息回 nil
func parseCodexRollout(fallbackThreadID string, lines []string, fallbackTime int64, fallbackTitle string) *externalImport {
	threadID := strings.TrimSpace(fallbackThreadID)
	workDir := ""
	explicitTitle := importClean(fallbackTitle)
	var first, last int64
	var items, eventItems []*Item
	tools := map[string]*Item{}
	hasResponse := false
	for _, raw := range lines {
		obj := parseJSONLine(raw)
		if obj == nil {
			continue
		}
		ts, hasTS := importTimestamp(obj["timestamp"])
		if hasTS {
			if first == 0 {
				first = ts
			}
			if ts > last {
				last = ts
			}
		}
		at := fallbackTime
		if hasTS {
			at = ts
		}
		payload, _ := obj["payload"].(map[string]any)
		if payload == nil {
			continue
		}
		switch str(obj, "type") {
		case "session_meta":
			if src, _ := payload["source"].(map[string]any); src != nil && src["subagent"] != nil {
				return nil
			}
			if firstNonBlank(str(payload, "parent_thread_id"), str(payload, "parentThreadId")) != "" {
				return nil
			}
			if id := str(payload, "id"); id != "" {
				threadID = id
			}
			if cwd := str(payload, "cwd"); cwd != "" && filepath.IsAbs(cwd) && workDir == "" {
				workDir = cwd
			}
		case "event_msg":
			switch str(payload, "type") {
			case "user_message":
				if m := strings.TrimSpace(str(payload, "message")); m != "" {
					eventItems = append(eventItems, newImportItem("User", m, at))
				}
			case "agent_message":
				if m := strings.TrimSpace(str(payload, "message")); m != "" {
					eventItems = append(eventItems, newImportItem("Assistant", m, at))
				}
			}
		case "response_item":
			switch str(payload, "type") {
			case "message":
				var parts []string
				switch str(payload, "role") {
				case "user":
					for _, b := range anyList(payload["content"]) {
						bm, _ := b.(map[string]any)
						if t := str(bm, "type"); t == "input_text" || t == "text" {
							if s := codexCleanUserBlock(str(bm, "text")); s != "" {
								parts = append(parts, s)
							}
						}
					}
					if len(parts) > 0 {
						hasResponse = true
						items = append(items, newImportItem("User", strings.Join(parts, "\n\n"), at))
					}
				case "assistant":
					for _, b := range anyList(payload["content"]) {
						bm, _ := b.(map[string]any)
						if t := str(bm, "type"); t == "output_text" || t == "text" {
							if s := strings.TrimSpace(str(bm, "text")); s != "" {
								parts = append(parts, s)
							}
						}
					}
					if len(parts) > 0 {
						hasResponse = true
						items = append(items, newImportItem("Assistant", strings.Join(parts, "\n\n"), at))
					}
				}
			case "reasoning":
				var parts []string
				for _, s := range anyList(payload["summary"]) {
					sm, _ := s.(map[string]any)
					if t := strings.TrimSpace(str(sm, "text")); t != "" {
						parts = append(parts, t)
					}
				}
				if len(parts) > 0 {
					items = append(items, newImportItem("Thinking", strings.Join(parts, "\n\n"), at))
				}
			case "function_call", "custom_tool_call":
				name := firstNonBlank(str(payload, "name"), "工具")
				tn, kind, title, detail := codexDescribeRolloutTool(name, firstNonBlank(str(payload, "arguments"), str(payload, "input")))
				it := &Item{Kind: "Tool", Status: "Done", Time: at, ToolName: tn, ToolKind: kind, Title: title, Detail: detail}
				items = append(items, it)
				if id := str(payload, "call_id"); id != "" {
					tools[id] = it
				}
			case "function_call_output", "custom_tool_call_output":
				if it := tools[str(payload, "call_id")]; it != nil {
					if out := str(payload, "output"); strings.TrimSpace(out) != "" {
						it.Output = truncateTail(out, importToolOutputCh)
					}
				}
			}
		}
	}
	chosen := eventItems
	if hasResponse {
		chosen = items
	}
	return finalizeImport(threadID, explicitTitle, workDir, first, last, fallbackTime, chosen)
}

// scanCodexRollouts：退回掃描 sessions/**/rollout-*.jsonl
func scanCodexRollouts(accountID, label, dir string) []externalCandidate {
	sessions := filepath.Join(dir, "sessions")
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	_ = filepath.WalkDir(sessions, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		n := strings.ToLower(d.Name())
		if strings.HasPrefix(n, "rollout-") && strings.HasSuffix(n, ".jsonl") {
			if fi, err := d.Info(); err == nil {
				files = append(files, file{p, fi.ModTime()})
			}
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if len(files) > importMaxFiles {
		files = files[:importMaxFiles]
	}
	titles := readCodexIndexTitles(dir)
	var out []externalCandidate
	for _, f := range files {
		lines := readLinesShared(f.path, importHeadScan, importTailScan)
		if len(lines) == 0 {
			continue
		}
		fallbackID := codexThreadIDFromFileName(f.path)
		fallbackTitle := titles[strings.ToLower(fallbackID)]
		parsed := parseCodexRollout(fallbackID, lines, f.mod.UnixMilli(), fallbackTitle)
		if parsed == nil {
			continue
		}
		if fallbackTitle == "" {
			if t := titles[strings.ToLower(parsed.SessionID)]; t != "" {
				parsed.Title = t
			}
		}
		out = append(out, candidateOf("Codex", accountID, label, f.path, parsed, f.mod.UnixMilli()))
	}
	return out
}

// candidateOf：解析結果 → 清單的一筆候選（C# ToCandidate）
func candidateOf(provider, accountID, label, path string, parsed *externalImport, fileMod int64) externalCandidate {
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
	if fileMod > updated {
		updated = fileMod
	}
	return externalCandidate{SourceKey: externalSourceKey(provider, accountID, path), AccountID: accountID, AccountLabel: label, Provider: provider,
		SessionID: parsed.SessionID, Title: parsed.Title, WorkingDirectory: parsed.WorkingDirectory, UpdatedAt: updated, MessageCount: msgs, FilePath: path}
}

// scanCodexAccount：有 Codex CLI 時先問 app-server（thread/list），不行就退回掃描逐字稿
func scanCodexAccount(exe, root, accountID, label, dir string) []externalCandidate {
	if exe != "" {
		if _, err := os.Stat(dir); err == nil {
			if found, ok := codexListThreads(exe, root, dir, accountID, label, importMaxFiles); ok {
				return found
			}
		} else {
			return nil
		}
	}
	return scanCodexRollouts(accountID, label, dir)
}

// codexListThreads：thread/list 列出頂層對話（C# CodexThreadHistory.ListAsync）。ok=false 表示要退回掃描逐字稿：
// app-server 起不來／出錯、舊版沒有 historyMode，或清單是空的而 sessions 資料夾還在（舊逐字稿可能尚未進入 CLI 的索引）
func codexListThreads(exe, root, dir, accountID, label string, limit int) (out []externalCandidate, ok bool) {
	ch, err := openCodexHistory(exe, dir, root)
	if err != nil {
		log.Printf("Codex 歷史清單改用本機逐字稿：%v", err)
		return nil, false
	}
	defer ch.close()
	query := map[string]any{"sortKey": "updated_at", "sourceKinds": []any{"cli", "vscode", "exec", "appServer", "unknown"}}
	cursors := map[string]bool{}
	for len(out) < limit {
		n := limit - len(out)
		if n > 50 {
			n = 50
		}
		query["limit"] = n
		page, err := ch.read("thread/list", query)
		if err != nil {
			log.Printf("Codex 歷史清單改用本機逐字稿：%v", err)
			return nil, false
		}
		rows, isList := page["data"].([]any)
		if !isList {
			return nil, false
		}
		for _, r := range rows {
			th, _ := r.(map[string]any)
			if th == nil {
				continue
			}
			if _, has := th["historyMode"]; !has || th["historyMode"] == nil {
				return nil, false
			}
			id := str(th, "id")
			if !codexUUIDRe.MatchString(id) || str(th, "parentThreadId") != "" {
				continue
			}
			id = strings.ToLower(id)
			out = append(out, externalCandidate{SourceKey: externalSourceKey("Codex", accountID, id), AccountID: accountID, AccountLabel: label,
				Provider: "Codex", SessionID: id, Title: codexHistoryTitle(th), WorkingDirectory: str(th, "cwd"),
				UpdatedAt: threadSeconds(th, "updatedAt") * 1000, CodexHome: dir})
		}
		next := str(page, "nextCursor")
		if next == "" || cursors[next] {
			break
		}
		cursors[next] = true
		query["cursor"] = next
	}
	if len(out) == 0 {
		if st, err := os.Stat(filepath.Join(dir, "sessions")); err == nil && st.IsDir() {
			return nil, false
		}
	}
	return out, true
}

func threadSeconds(m map[string]any, key string) int64 {
	if f, ok := m[key].(float64); ok {
		return int64(f)
	}
	return 0
}

// codexHistoryItem：thread/items/list 的一個項目 → 對話項目；沒有內容的文字項目回 nil（C# CodexThreadHistory.ToItem）
func codexHistoryItem(row map[string]any, fallback int64) *Item {
	at := fallback
	if ms, ok := row["startedAtMs"].(float64); ok {
		at = int64(ms)
	}
	switch str(row, "type") {
	case "userMessage":
		if t := codexUserText(row); strings.TrimSpace(t) != "" {
			return newImportItem("User", t, at)
		}
		return nil
	case "agentMessage", "plan":
		if t := str(row, "text"); strings.TrimSpace(t) != "" {
			return newImportItem("Assistant", t, at)
		}
		return nil
	case "reasoning":
		var lines []string
		src := anyList(row["summary"])
		if len(src) == 0 {
			src = anyList(row["content"])
		}
		for _, x := range src {
			if s, ok := x.(string); ok {
				lines = append(lines, s)
			}
		}
		if t := strings.Join(lines, "\n"); strings.TrimSpace(t) != "" {
			return newImportItem("Thinking", t, at)
		}
		return nil
	}
	r := codexHistoryRow(row, 0)
	it := &Item{Kind: "Tool", Time: at, ToolKind: "other", Status: str(r, "status")}
	it.Title, _ = r["title"].(string)
	it.Detail, _ = r["detail"].(string)
	it.Output, _ = r["output"].(string)
	it.ToolName = it.Title
	switch str(row, "type") {
	case "commandExecution":
		it.ToolKind = "bash"
	case "fileChange":
		it.ToolKind = "edit"
		_, it.FilePath, it.Diff, it.DiffStats = codexFileChanges(row)
	case "mcpToolCall", "dynamicToolCall":
		it.ToolKind = "mcp"
	case "subAgentActivity", "collabAgentToolCall":
		it.ToolKind = "agent"
	case "webSearch":
		it.ToolKind = "web"
	}
	return it
}

// codexImportThread：用 thread/items/list 讀完整紀錄。保留頭尾：先讀到的提問留下，長對話把中段讓給最近的內容
func codexImportThread(exe, root string, c externalCandidate) (*externalImport, error) {
	ch, err := openCodexHistory(exe, c.CodexHome, root)
	if err != nil {
		return nil, err
	}
	defer ch.close()
	thread, err := ch.meta(c.SessionID, false)
	if err != nil {
		return nil, err
	}
	created := threadSeconds(thread, "createdAt") * 1000
	var items []*Item
	type sized struct {
		it   *Item
		size int
	}
	var tail []sized
	headSize, tailSize, omitted := 0, 0, 0
	query := map[string]any{"threadId": c.SessionID, "limit": 50, "sortDirection": "asc"}
	cursors := map[string]bool{}
	for {
		data, next, err := ch.page(thread, query, false)
		if err != nil {
			return nil, err
		}
		for _, e := range data {
			em, _ := e.(map[string]any)
			row, _ := em["item"].(map[string]any)
			if row == nil {
				continue
			}
			it := codexHistoryItem(row, created)
			if it == nil {
				continue
			}
			size := len(it.Text) + len(it.Detail) + len(it.Output) + 128
			if headSize < importFullHead {
				headSize += size
				items = append(items, it)
				continue
			}
			tail = append(tail, sized{it, size})
			tailSize += size
			for tailSize > importFullTail && len(tail) > 1 {
				tailSize -= tail[0].size
				tail = tail[1:]
				omitted++
			}
		}
		cur, _ := next.(string)
		if cur == "" {
			break
		}
		if cursors[cur] {
			return nil, errCodexCursorLoop
		}
		cursors[cur] = true
		query["cursor"] = cur
	}
	if omitted > 0 && len(items) > 0 {
		last := items[len(items)-1]
		items = append(items, &Item{Kind: "Notice", Status: "Done", Time: last.Time,
			HTML: render.Text("已略過中段 " + itoa(omitted) + " 個歷史項目，完整紀錄可在 Codex 查看")})
	}
	for _, s := range tail {
		items = append(items, s.it)
	}
	if len(items) == 0 {
		return nil, nil
	}
	return &externalImport{SessionID: c.SessionID, Title: codexHistoryTitle(thread), WorkingDirectory: str(thread, "cwd"),
		CreatedAt: created, UpdatedAt: threadSeconds(thread, "updatedAt") * 1000, Items: items}, nil
}

// loadExternalCodexRollout：讀 rollout 檔的完整紀錄；標題取同一個 CODEX_HOME 的 session_index.jsonl
func loadExternalCodexRollout(c externalCandidate) *externalImport {
	fi, err := os.Stat(c.FilePath)
	if err != nil {
		return nil
	}
	lines := readLinesShared(c.FilePath, importFullHead, importFullTail)
	if len(lines) == 0 {
		return nil
	}
	title := ""
	for d := filepath.Dir(c.FilePath); d != filepath.Dir(d); d = filepath.Dir(d) {
		if strings.EqualFold(filepath.Base(d), "sessions") {
			title = readCodexIndexTitles(filepath.Dir(d))[strings.ToLower(c.SessionID)]
			break
		}
	}
	return parseCodexRollout(c.SessionID, lines, fi.ModTime().UnixMilli(), title)
}
