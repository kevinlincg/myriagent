package agent

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 匯入 Grok 的歷史對話（C# ExternalConversationImporter.ScanGrokAccount、ExternalConversationRules.ParseGrokFile／ParseGrokSidecarMetadata）：
// 唯讀掃描帳戶資料夾的 sessions、conversations 底下的 *.jsonl／*.json 明文對話（新式 sessions/<編碼的工作資料夾>/<uuid>/chat_history.jsonl，
// 旁邊的 prompt_context.json、summary.json 提供工作資料夾、標題與更新時間；舊式是單檔）。

const importMaxSidecar = 64 * 1024

var grokIgnoredFiles = map[string]bool{
	"prompt_history.jsonl": true, "summary.json": true, "prompt_context.json": true, "metadata.json": true,
	"tool_calls.json": true, "subagents.json": true, "state.json": true,
}

func readSmallShared(path string) string {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() <= 0 || fi.Size() > importMaxSidecar {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToValidUTF8(string(b), ""), "\ufeff")
}

type grokSidecar struct {
	SessionID, WorkingDirectory, Title string
	UpdatedAt                          int64
}

// parseGrokSidecarMetadata：prompt_context.json、summary.json 與 URL 編碼的專案資料夾名稱 → 工作資料夾、標題、更新時間
func parseGrokSidecarMetadata(promptContext, summary, encodedProject string) (cwd, title string, updated int64) {
	if obj := parseJSONLine(promptContext); obj != nil {
		if c := strings.TrimSpace(firstNonBlank(str(obj, "working_directory"), str(obj, "workingDirectory"), str(obj, "cwd"))); c != "" && filepath.IsAbs(c) {
			cwd = c
		}
	}
	if cwd == "" && encodedProject != "" && !strings.EqualFold(encodedProject, "sessions") && !strings.EqualFold(encodedProject, "conversations") {
		if d, err := url.PathUnescape(encodedProject); err == nil && filepath.IsAbs(d) {
			cwd = d
		}
	}
	if obj := parseJSONLine(summary); obj != nil {
		title = importClean(firstNonBlank(str(obj, "generated_title"), str(obj, "title")))
		for _, k := range []string{"updated_at", "updatedAt"} {
			if ts, ok := importTimestamp(obj[k]); ok {
				updated = ts
				break
			}
		}
	}
	return
}

func readGrokSidecar(file, fallbackSession string) grokSidecar {
	if strings.EqualFold(filepath.Base(file), "chat_history.jsonl") {
		dir := filepath.Dir(file)
		sid := fallbackSession
		if sid == "" {
			sid = filepath.Base(dir)
		}
		cwd, title, upd := parseGrokSidecarMetadata(readSmallShared(filepath.Join(dir, "prompt_context.json")),
			readSmallShared(filepath.Join(dir, "summary.json")), filepath.Base(filepath.Dir(dir)))
		return grokSidecar{sid, cwd, title, upd}
	}
	sid := fallbackSession
	if sid == "" {
		sid = strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	}
	return grokSidecar{SessionID: sid}
}

func grokContentText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, e := range x {
			em, _ := e.(map[string]any)
			if t := firstNonBlank(str(em, "text"), str(em, "content")); strings.TrimSpace(t) != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

// parseGrokFile：Grok 本機明文 JSON／JSONL 對話檔（含 chat_history.jsonl 的思考摘要與工具呼叫）；沒有明文對話內容回 nil
func parseGrokFile(fallbackSession string, lines []string, fallbackTime int64, sc grokSidecar) *externalImport {
	if len(lines) == 0 {
		return nil
	}
	validDir := ""
	if sc.WorkingDirectory != "" && filepath.IsAbs(sc.WorkingDirectory) {
		validDir = strings.TrimSpace(sc.WorkingDirectory)
	}
	fallbackTitle := importClean(sc.Title)
	joined := strings.TrimSpace(strings.Join(lines, "\n"))
	if strings.HasPrefix(joined, "{") {
		var single map[string]any
		if json.Unmarshal([]byte(joined), &single) == nil {
			if msgs, ok := single["messages"].([]any); ok {
				sid := firstNonBlank(str(single, "sessionId"), str(single, "id"), fallbackSession)
				cwd := firstNonBlank(str(single, "cwd"), str(single, "workingDirectory"), validDir)
				if cwd != "" && !filepath.IsAbs(cwd) {
					cwd = validDir
				}
				title := firstNonBlank(importClean(str(single, "title")), fallbackTitle)
				created, _ := importTimestamp(single["createdAt"])
				updated, ok := importTimestamp(single["updatedAt"])
				if !ok {
					updated = sc.UpdatedAt
				}
				var items []*Item
				for _, m := range msgs {
					mm, _ := m.(map[string]any)
					text := firstNonBlank(str(mm, "content"), str(mm, "text"))
					if strings.TrimSpace(text) == "" {
						continue
					}
					switch str(mm, "role") {
					case "user":
						items = append(items, newImportItem("User", strings.TrimSpace(text), fallbackTime))
					case "assistant":
						items = append(items, newImportItem("Assistant", strings.TrimSpace(text), fallbackTime))
					}
				}
				return finalizeImport(sid, title, cwd, created, updated, fallbackTime, items)
			}
		}
	}
	sessionID, workDir, title := fallbackSession, validDir, fallbackTitle
	var first, last int64 = 0, sc.UpdatedAt
	var items []*Item
	tools := map[string]*Item{}
	for _, line := range lines {
		obj := parseJSONLine(line)
		if obj == nil {
			continue
		}
		var ts int64
		hasTS := false
		for _, k := range []string{"timestamp", "createdAt", "created_at"} {
			if obj[k] != nil {
				ts, hasTS = importTimestamp(obj[k])
				break
			}
		}
		if hasTS {
			if first == 0 {
				first = ts
			}
			if ts > last {
				last = ts
			}
		}
		if s := firstNonBlank(str(obj, "sessionId"), str(obj, "session_id")); s != "" {
			sessionID = s
		}
		if c := firstNonBlank(str(obj, "cwd"), str(obj, "workingDirectory"), str(obj, "working_directory")); c != "" && filepath.IsAbs(c) {
			workDir = c
		}
		if t := importClean(str(obj, "title")); t != "" {
			title = t
		}
		role := firstNonBlank(str(obj, "role"), str(obj, "type"))
		text := grokContentText(obj["content"])
		if text == "" {
			text = str(obj, "text")
		}
		at := fallbackTime
		if hasTS {
			at = ts
		}
		switch role {
		case "user":
			if strings.TrimSpace(text) != "" {
				items = append(items, newImportItem("User", strings.TrimSpace(text), at))
			}
		case "assistant":
			if s := strings.TrimSpace(firstNonBlank(str(obj, "summary"), str(obj, "reasoning_summary"), str(obj, "reasoning_content"), str(obj, "thinking"))); s != "" {
				items = append(items, newImportItem("Thinking", s, at))
			}
			for _, tc := range anyList(obj["tool_calls"]) {
				tm, _ := tc.(map[string]any)
				if tm == nil {
					continue
				}
				fn, _ := tm["function"].(map[string]any)
				name := firstNonBlank(str(fn, "name"), str(tm, "name"), "工具")
				args := str(fn, "arguments")
				if args == "" && tm["arguments"] != nil {
					args = compactJSON(tm["arguments"])
				}
				tn, kind, ttl, detail := codexDescribeRolloutTool(name, args)
				it := &Item{Kind: "Tool", Status: "Done", Time: at, ToolName: tn, ToolKind: kind, Title: ttl, Detail: detail}
				items = append(items, it)
				if id := str(tm, "id"); id != "" {
					tools[id] = it
				}
			}
			if strings.TrimSpace(text) != "" {
				items = append(items, newImportItem("Assistant", strings.TrimSpace(text), at))
			}
		case "tool":
			if it := tools[firstNonBlank(str(obj, "tool_call_id"), str(obj, "toolCallId"))]; it != nil && strings.TrimSpace(text) != "" {
				it.Output = truncateTail(text, importToolOutputCh)
			}
		}
	}
	return finalizeImport(sessionID, title, workDir, first, last, fallbackTime, items)
}

func scanGrokAccount(accountID, label, dir string) []externalCandidate {
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	for _, sub := range []string{"sessions", "conversations"} {
		_ = filepath.WalkDir(filepath.Join(dir, sub), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			ext := strings.ToLower(filepath.Ext(name))
			if (ext != ".jsonl" && ext != ".json") || grokIgnoredFiles[strings.ToLower(name)] {
				return nil
			}
			if ext == ".json" {
				if _, err := os.Stat(filepath.Join(filepath.Dir(p), "chat_history.jsonl")); err == nil {
					return nil
				}
			}
			if fi, err := d.Info(); err == nil {
				files = append(files, file{p, fi.ModTime()})
			}
			return nil
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if len(files) > importMaxFiles {
		files = files[:importMaxFiles]
	}
	var out []externalCandidate
	for _, f := range files {
		sc := readGrokSidecar(f.path, "")
		lines := readLinesShared(f.path, importHeadScan, importTailScan)
		if len(lines) == 0 {
			continue
		}
		if parsed := parseGrokFile(sc.SessionID, lines, f.mod.UnixMilli(), sc); parsed != nil {
			out = append(out, candidateOf("Grok", accountID, label, f.path, parsed, f.mod.UnixMilli()))
		}
	}
	return out
}

func loadExternalGrok(c externalCandidate) *externalImport {
	fi, err := os.Stat(c.FilePath)
	if err != nil {
		return nil
	}
	lines := readLinesShared(c.FilePath, importFullHead, importFullTail)
	if len(lines) == 0 {
		return nil
	}
	return parseGrokFile(c.SessionID, lines, fi.ModTime().UnixMilli(), readGrokSidecar(c.FilePath, c.SessionID))
}
