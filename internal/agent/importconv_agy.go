package agent

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 匯入 Antigravity 的歷史對話（C# ExternalConversationImporter.ScanAntigravityAccount、ExternalConversationRules.ParseAntigravityTranscriptJsonl、
// AntigravityTranscriptRules）：唯讀掃描 brain/<對話 id>/.system_generated/logs/transcript_full.jsonl（沒有就用 transcript.jsonl）。
// invoke_subagent 派生的子代理對話不列。
// 與 C# 的差異：回覆附的媒體（step.media）不帶（這一版的項目還沒有代理媒體欄位）。

var (
	agyUserRequestRe = regexp.MustCompile(`(?is)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	agyCwdRe         = regexp.MustCompile(`Command Working Directory:\s*([^\r\n<]+)`)
	agySubagentIDRe  = regexp.MustCompile(`"conversation_?[iI]d"\s*:\s*"([0-9a-fA-F\-]{8,64})"`)
)

// agyParamName：參數名稱比對（忽略大小寫與底線）
func agyParamName(a, b string) bool {
	return strings.EqualFold(strings.ReplaceAll(a, "_", ""), strings.ReplaceAll(b, "_", ""))
}

func agyFindToken(obj map[string]any, names ...string) any {
	for _, n := range names {
		for k, v := range obj {
			if agyParamName(k, n) {
				return v
			}
		}
	}
	return nil
}

// agyFindString：參數值（字串、數字、布林都轉成字串）；沒有或空字串回 ""
func agyFindString(obj map[string]any, names ...string) string {
	for _, n := range names {
		for k, v := range obj {
			if !agyParamName(k, n) {
				continue
			}
			switch x := v.(type) {
			case string:
				if x != "" {
					return x
				}
			case float64:
				return strconv.FormatFloat(x, 'f', -1, 64)
			case bool:
				return strconv.FormatBool(x)
			}
		}
	}
	return ""
}

// agyUnwrapArgs：transcript.jsonl（精簡版）的參數值常被再做一次 JSON 字串編碼，transcript_full.jsonl 是直接值：統一解成乾淨的值
func agyUnwrapArgs(raw map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			out[k] = v
			continue
		}
		t := strings.TrimSpace(s)
		if len(t) >= 2 && ((t[0] == '"' && t[len(t)-1] == '"') || (t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']')) {
			var inner any
			if json.Unmarshal([]byte(t), &inner) == nil {
				out[k] = inner
				continue
			}
		}
		switch t {
		case "true":
			out[k] = true
		case "false":
			out[k] = false
		default:
			out[k] = s
		}
	}
	return out
}

type agyToolCall struct {
	Name string
	Args map[string]any
}

type agyStep struct {
	Index             int
	Type              string
	Thinking, Content string
	ToolCalls         []agyToolCall
	Raw               map[string]any
	Time              int64
}

// parseAgyLine：逐字稿的一行；格式不符或沒有 step_index 回 nil（C# AntigravityTranscriptRules.ParseLine）
func parseAgyLine(line string) *agyStep {
	obj := parseJSONLine(line)
	if obj == nil {
		return nil
	}
	idx, ok := obj["step_index"].(float64)
	if !ok {
		if s, isStr := obj["step_index"].(string); isStr {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil {
				return nil
			}
			idx, ok = float64(n), true
		}
	}
	if !ok {
		return nil
	}
	st := &agyStep{Index: int(idx), Type: str(obj, "type"), Raw: obj}
	st.Thinking = strings.TrimSpace(str(obj, "thinking"))
	st.Content = str(obj, "content")
	if strings.TrimSpace(st.Content) == "" {
		st.Content = ""
	}
	for _, c := range anyList(obj["tool_calls"]) {
		cm, _ := c.(map[string]any)
		if cm == nil {
			continue
		}
		args, _ := cm["args"].(map[string]any)
		if args == nil {
			args = parseJSONLine(str(cm, "args"))
		}
		st.ToolCalls = append(st.ToolCalls, agyToolCall{Name: firstNonBlank(str(cm, "name"), str(cm, "tool_name")), Args: agyUnwrapArgs(args)})
	}
	return st
}

// agyToolDiff：寫檔／改檔工具依完整參數算紅綠差異
func agyToolDiff(name string, args map[string]any) ([]DiffLine, *DiffStats) {
	if name == "" || len(args) == 0 {
		return nil, nil
	}
	switch strings.ToLower(name) {
	case "write_file", "write_to_file":
		if c := agyFindString(args, "Content", "CodeContent"); c != "" {
			return diffNewFile(c)
		}
	case "edit_file", "replace_file_content":
		o, n := agyFindString(args, "Target", "TargetContent", "OldString", "OldText"), agyFindString(args, "Replacement", "ReplacementContent", "NewString", "NewText")
		if o != "" || n != "" {
			return diffLines(o, n)
		}
	case "multi_replace_file_content":
		chunks, _ := agyFindToken(args, "ReplacementChunks", "Edits").([]any)
		var all []DiffLine
		stats := &DiffStats{}
		for _, c := range chunks {
			cm, _ := c.(map[string]any)
			o, n := agyFindString(cm, "TargetContent", "Target", "OldString"), agyFindString(cm, "ReplacementContent", "Replacement", "NewString")
			if o == "" && n == "" {
				continue
			}
			d, st := diffLines(o, n)
			all = append(all, d...)
			stats.Add += st.Add
			stats.Del += st.Del
		}
		if len(all) > 0 {
			return all, stats
		}
	}
	return nil, nil
}

var agyKnownTools = map[string][2]string{
	"run_command": {"執行指令", "bash"}, "command_status": {"查看指令狀態", "bash"}, "send_command_input": {"傳送指令輸入", "bash"},
	"manage_task": {"管理背景工作", "other"}, "view_file": {"讀取檔案", "read"}, "read_file": {"讀取檔案", "read"}, "read_resource": {"讀取資源", "read"},
	"write_to_file": {"寫入檔案", "write"}, "write_file": {"寫入檔案", "write"}, "replace_file_content": {"修改檔案", "edit"},
	"edit_file": {"修改檔案", "edit"}, "multi_replace_file_content": {"修改檔案", "edit"}, "sed_file": {"修改檔案", "edit"},
	"notebook_edit": {"修改筆記本", "edit"}, "list_dir": {"列出資料夾", "search"}, "find_by_name": {"尋找檔案", "search"},
	"grep_search": {"搜尋內容", "search"}, "search_web": {"網路搜尋", "web"}, "read_url_content": {"讀取網頁", "web"},
	"open_browser_url": {"開啟網頁", "web"}, "read_browser_page": {"讀取網頁", "web"}, "invoke_subagent": {"子代理", "agent"},
	"define_subagent": {"定義子代理", "agent"}, "browser_subagent": {"瀏覽器子代理", "agent"}, "manage_subagents": {"管理子代理", "agent"},
	"send_message": {"傳送代理訊息", "agent"}, "run_workflow": {"執行工作流", "agent"}, "swarm": {"代理蜂群", "agent"},
	"update_steps": {"更新步驟清單", "plan"}, "ask_question": {"詢問使用者", "question"}, "schedule": {"排程計時", "other"},
	"call_mcp_tool": {"MCP 工具", "mcp"}, "list_resources": {"MCP 資源", "mcp"}, "generate_image": {"產生圖片", "image"},
}

func agyGuessTool(key string) (string, string) {
	k := strings.ToLower(key)
	kind := "other"
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(k, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("subagent"):
		kind = "agent"
	case has("browser", "url", "web"):
		kind = "web"
	case has("command", "shell", "terminal"):
		kind = "bash"
	case has("mcp"):
		kind = "mcp"
	case has("search", "find", "grep", "list_dir"):
		kind = "search"
	case has("replace", "edit"):
		kind = "edit"
	case has("write"):
		kind = "write"
	case has("view", "read"):
		kind = "read"
	case has("image"):
		kind = "image"
	}
	if key == "" {
		return "工具", kind
	}
	return key, kind
}

var (
	agyPathParams = []string{"AbsolutePath", "TargetFile", "FilePath", "File", "Path"}
	agyBodyParams = []string{"AbsolutePath", "TargetFile", "FilePath", "File", "Path", "Content", "CodeContent", "Target", "TargetContent", "Replacement", "ReplacementContent", "ReplacementChunks"}
)

func agyWithout(params map[string]any, names []string) map[string]any {
	out := map[string]any{}
	for k, v := range params {
		drop := false
		for _, n := range names {
			if agyParamName(k, n) {
				drop = true
			}
		}
		if !drop {
			out[k] = v
		}
	}
	return out
}

func agyLocalPath(uriOrPath string) string {
	t := strings.TrimSpace(uriOrPath)
	if strings.HasPrefix(strings.ToLower(t), "file://") {
		u, err := url.Parse(t)
		if err != nil || u.Host != "" && u.Host != "localhost" {
			return ""
		}
		return u.Path
	}
	if filepath.IsAbs(t) {
		return t
	}
	return ""
}

// describeAgyTool：逐字稿的工具呼叫 → 工具卡（C# AntigravityStepRules.DescribeTool；子代理的 subagent_info 逐字稿裡沒有，不處理）
func describeAgyTool(toolName string, params map[string]any, hasDiff bool) toolDesc {
	key := toolName
	k, known := agyKnownTools[strings.ToLower(key)]
	name, kind := k[0], k[1]
	if !known {
		name, kind = agyGuessTool(key)
	}
	dump := func(m map[string]any) string {
		if len(m) == 0 {
			return ""
		}
		return truncate(indentJSON(m), maxToolDetail)
	}
	switch strings.ToLower(key) {
	case "run_workflow":
		title := firstNonBlank(agyFindString(params, "Description"), filepathBase(agyFindString(params, "ScriptPath")), name)
		detail := dump(params)
		if s := agyFindString(params, "Script"); s != "" {
			detail = truncate(s, maxToolDetail)
		}
		return toolDesc{Name: name, Kind: kind, Title: firstLine(title), Detail: detail, File: agyLocalPath(agyFindString(params, "ScriptPath"))}
	case "swarm":
		action, member := agyFindString(params, "action"), agyFindString(params, "name")
		title := name
		switch {
		case strings.EqualFold(action, "add") && member != "":
			title = "新增成員：" + member
		case strings.EqualFold(action, "kill") && member != "":
			title = "結束成員：" + member
		case strings.EqualFold(action, "model") && member != "":
			title = "切換成員模型：" + member
		case strings.EqualFold(action, "title") && agyFindString(params, "title") != "":
			title = "命名蜂群：" + agyFindString(params, "title")
		case action != "":
			title = "蜂群操作：" + action
		}
		detail := dump(params)
		if b := agyFindString(params, "brief"); b != "" {
			detail = truncate(b, maxToolDetail)
		}
		return toolDesc{Name: name, Kind: kind, Title: firstLine(title), Detail: detail}
	}
	if kind == "agent" {
		role := agyFindString(params, "Role", "TaskName", "Name")
		subType := agyFindString(params, "TypeName")
		prompt := agyFindString(params, "Prompt", "Task", "Message", "Description")
		title := firstNonBlank(role, subType, prompt, firstNonBlank(toolName, name))
		if role != "" && subType != "" {
			title = role + "（" + subType + "）"
		}
		detail := dump(params)
		if prompt != "" {
			detail = truncate(prompt, maxToolDetail)
		}
		return toolDesc{Name: name, Kind: kind, Title: firstLine(title), Detail: detail}
	}
	path := agyFindString(params, agyPathParams...)
	command := agyFindString(params, "CommandLine", "Command")
	query := agyFindString(params, "Query", "Pattern", "SearchPattern", "Url", "DirectoryPath", "SearchPath", "SearchDirectory")
	title := firstNonBlank(command, path, query, agyFindString(params, "Summary", "Description", "Title", "Prompt", "Task", "toolSummary"), firstNonBlank(toolName, name))
	file := ""
	if kind == "read" || kind == "write" || kind == "edit" {
		file = path
	}
	strip := agyPathParams
	if hasDiff && (kind == "write" || kind == "edit") {
		strip = agyBodyParams
	}
	shown := params
	if file != "" {
		shown = agyWithout(params, strip)
	}
	detail := command
	if detail == "" {
		detail = dump(shown)
	}
	return toolDesc{Name: name, Kind: kind, Title: firstLine(title), Detail: detail, File: file}
}

func filepathBase(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Base(p)
}

// agySubagentIDs：逐字稿中 invoke_subagent 派生的子代理對話 id（主清單要排除）
func agySubagentIDs(lines []string) map[string]bool {
	ids := map[string]bool{}
	expect := false
	for _, raw := range lines {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		lower := strings.ToLower(raw)
		hasSpawn := strings.Contains(lower, "spawnstepindex")
		if !(strings.Contains(lower, "invoke_subagent") || hasSpawn || expect) {
			continue
		}
		obj := parseJSONLine(raw)
		if obj == nil {
			continue
		}
		invoke := false
		for _, c := range anyList(obj["tool_calls"]) {
			cm, _ := c.(map[string]any)
			if strings.EqualFold(firstNonBlank(str(cm, "name"), str(cm, "tool_name")), "invoke_subagent") {
				invoke = true
			}
		}
		if expect || hasSpawn {
			for _, m := range agySubagentIDRe.FindAllStringSubmatch(str(obj, "content"), -1) {
				if id := strings.TrimSpace(m[1]); id != "" {
					ids[id] = true
				}
			}
		}
		expect = invoke
	}
	return ids
}

func cleanAgyUserText(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	lower := strings.ToLower(t)
	if strings.HasPrefix(lower, "<system_message>") || strings.HasPrefix(lower, "<context_summary>") {
		return ""
	}
	if m := agyUserRequestRe.FindStringSubmatch(t); m != nil {
		return strings.TrimSpace(m[1])
	}
	return t
}

// parseAgyTranscript：Antigravity 逐字稿 → 對話項目；沒有使用者訊息或是子代理對話回 nil
func parseAgyTranscript(sessionID string, lines []string, fallbackTime int64) *externalImport {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	workDir := ""
	var first, last int64
	steps := map[int]*agyStep{}
	for _, raw := range lines {
		st := parseAgyLine(raw)
		if st == nil {
			continue
		}
		st.Time = fallbackTime
		if ts, ok := importTimestamp(st.Raw["created_at"]); ok {
			if first == 0 {
				first = ts
			}
			if ts > last {
				last = ts
			}
			st.Time = ts
		}
		if workDir == "" && st.Content != "" {
			if m := agyCwdRe.FindStringSubmatch(st.Content); m != nil {
				if c := strings.TrimSpace(m[1]); filepath.IsAbs(c) {
					workDir = c
				}
			}
		}
		if (strings.EqualFold(st.Type, "SYSTEM_PROMPT") || st.Index <= 2) && strings.Contains(strings.ToLower(st.Content), "<subagent_reminder>") {
			return nil
		}
		steps[st.Index] = st
	}
	idx := make([]int, 0, len(steps))
	for i := range steps {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	var items []*Item
	hasUser := false
	for _, i := range idx {
		st := steps[i]
		if strings.EqualFold(str(st.Raw, "source"), "SYSTEM") {
			continue
		}
		switch {
		case strings.EqualFold(st.Type, "USER_INPUT"):
			if t := cleanAgyUserText(st.Content); t != "" {
				hasUser = true
				items = append(items, newImportItem("User", t, st.Time))
			}
		case strings.EqualFold(st.Type, "PLANNER_RESPONSE"):
			if st.Thinking != "" {
				items = append(items, newImportItem("Thinking", st.Thinking, st.Time))
			}
			for _, call := range st.ToolCalls {
				if strings.TrimSpace(call.Name) == "" {
					continue
				}
				diff, stats := agyToolDiff(call.Name, call.Args)
				d := describeAgyTool(call.Name, call.Args, len(diff) > 0)
				items = append(items, &Item{Kind: "Tool", Status: "Done", Time: st.Time, ToolName: d.Name, ToolKind: d.Kind, Title: d.Title,
					Detail: d.Detail, FilePath: d.File, Diff: diff, DiffStats: stats})
			}
			if t := strings.TrimSpace(st.Content); t != "" {
				items = append(items, newImportItem("Assistant", t, st.Time))
			}
		}
	}
	if !hasUser {
		return nil
	}
	return finalizeImport(sessionID, "", workDir, first, last, fallbackTime, items)
}

// agyTranscriptPath：對話的逐字稿（完整版優先）
func agyTranscriptPath(brainDir string) string {
	logs := filepath.Join(brainDir, ".system_generated", "logs")
	for _, n := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
		if st, err := os.Stat(filepath.Join(logs, n)); err == nil && !st.IsDir() {
			return filepath.Join(logs, n)
		}
	}
	return ""
}

func scanAgyAccount(accountID, label, dir string) []externalCandidate {
	brain := filepath.Join(dir, "brain")
	ents, err := os.ReadDir(brain)
	if err != nil {
		return nil
	}
	type entry struct {
		id, path string
		mod      time.Time
	}
	var all []entry
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := agyTranscriptPath(filepath.Join(brain, e.Name()))
		if p == "" {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			all = append(all, entry{e.Name(), p, fi.ModTime()})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod.After(all[j].mod) })
	if len(all) > importMaxFiles {
		all = all[:importMaxFiles]
	}
	type loaded struct {
		entry
		lines []string
	}
	var ls []loaded
	subs := map[string]bool{}
	for _, e := range all {
		lines := readLinesShared(e.path, importHeadScan, importTailScan)
		if len(lines) == 0 {
			continue
		}
		for id := range agySubagentIDs(lines) {
			subs[strings.ToLower(id)] = true
		}
		ls = append(ls, loaded{e, lines})
	}
	var out []externalCandidate
	for _, l := range ls {
		if subs[strings.ToLower(l.id)] {
			continue
		}
		if parsed := parseAgyTranscript(l.id, l.lines, l.mod.UnixMilli()); parsed != nil {
			out = append(out, candidateOf("Antigravity", accountID, label, l.path, parsed, l.mod.UnixMilli()))
		}
	}
	return out
}

func loadExternalAgy(c externalCandidate) *externalImport {
	fi, err := os.Stat(c.FilePath)
	if err != nil {
		return nil
	}
	lines := readLinesShared(c.FilePath, importFullHead, importFullTail)
	if len(lines) == 0 {
		return nil
	}
	return parseAgyTranscript(c.SessionID, lines, fi.ModTime().UnixMilli())
}
