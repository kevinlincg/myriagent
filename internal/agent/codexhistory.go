package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/codex"
)

// Codex 對話歷史的唯讀預覽（C# 的 AgentHub.OpenCodexThreadAsync、CodexThreadHistory.PreviewAsync；web-protocol 的 openCodexThread、codexThreadPage）：
// 對話裡的 codex://threads/<uuid> 連結（子代理、審查）在來源帳戶的短命 app-server 查歷史，逐頁顯示純文字；
// 只列資料、讀取回合與項目，不啟動或接續對話。已經匯入成對話的連結直接開那個分頁。
// 以歷史建立對話（匯入）在 importconv_codex.go，共用這裡的 codexHistory。

var codexUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const codexHistoryTimeout = 20 * time.Second

func init() { registerCommand("openCodexThread", cmdOpenCodexThread) }

func cmdOpenCodexThread(h *Hub, v *View, c *Conv, msg map[string]any) {
	reply := map[string]any{"type": "codexThreadPage", "requestId": msg["requestId"]}
	fail := func(text string) {
		reply["error"] = text
		h.sendTo(v, reply)
	}
	if c == nil || c.Meta.IsDraft || !v.open[c.Meta.ID] || c.Meta.Provider != "Codex" {
		fail("請在來源電腦的 Codex 對話開啟連結")
		return
	}
	owner := c.Meta.AccountID
	a := h.account(owner)
	if a == nil || a.Provider != "Codex" {
		fail("來源帳戶已變更，無法開啟歷史")
		return
	}
	thread := str(msg, "threadId")
	if !codexUUIDRe.MatchString(thread) {
		fail("Codex 對話連結無效")
		return
	}
	thread = strings.ToLower(thread)
	turn, cursor := str(msg, "turnId"), str(msg, "cursor")
	if len(turn) > 200 || len(cursor) > 8192 {
		fail("Codex 分頁參數無效")
		return
	}
	// 已經匯入成對話的：直接開那個分頁
	if turn == "" && cursor == "" {
		for _, other := range h.convs {
			if !other.Meta.IsDraft && other.Meta.Provider == "Codex" && other.Meta.AccountID == owner && strings.EqualFold(other.Meta.SessionID, thread) {
				v.open[other.Meta.ID] = true
				h.sendTo(v, h.conversationMsg(other, nil))
				h.fireConvEvent(convOpened, v, other)
				h.sendTo(v, map[string]any{"type": "focusConversation", "conversationId": other.Meta.ID})
				reply["opened"] = true
				h.sendTo(v, reply)
				return
			}
		}
	}
	cli := h.clis["Codex"]
	if cli == nil || cli.path == "" {
		fail("請先安裝 Codex CLI")
		return
	}
	exe, configDir, convID := cli.path, a.ConfigDir, c.Meta.ID
	go func() {
		page, err := codexThreadPreview(exe, configDir, h.root, thread, turn, cursor)
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if err == nil && (h.convs[convID] != c || !v.open[convID] || c.Meta.AccountID != owner || h.account(owner) != a) {
			err = errors.New("來源對話或帳戶已變更")
		}
		if err != nil {
			reply["error"] = err.Error()
		} else {
			reply["page"] = page
		}
		h.sendTo(v, reply)
	}()
}

// codexHistory：開著的短命 app-server，只讀歷史（預覽與匯入共用）
type codexHistory struct {
	cl *codex.Client
}

func openCodexHistory(exe, configDir, root string) (*codexHistory, error) {
	dir := ensureDir(root + "/cache/codex-history")
	cl, err := codex.Start(codex.Options{Executable: exe, Args: codex.ProbeArgs(), WorkDir: dir, CodexHome: configDir}, codex.Handlers{Request: func(*codex.Request) {}})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := cl.Initialize(ctx, Version); err != nil {
		cl.Close(3 * time.Second)
		return nil, err
	}
	return &codexHistory{cl: cl}, nil
}

func (ch *codexHistory) close() { ch.cl.Close(3 * time.Second) }

func (ch *codexHistory) read(method string, params map[string]any) (map[string]any, error) {
	res, err := ch.cl.CallTimeout(method, params, codexHistoryTimeout)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, errors.New("Codex 沒有回傳歷史資料")
	}
	return res, nil
}

func (ch *codexHistory) meta(threadID string, turns bool) (map[string]any, error) {
	res, err := ch.read("thread/read", map[string]any{"threadId": threadID, "includeTurns": turns})
	if err != nil {
		return nil, err
	}
	if th, _ := res["thread"].(map[string]any); th != nil && strings.EqualFold(str(th, "id"), threadID) {
		return th, nil
	}
	return nil, errors.New("找不到這個帳戶的對話")
}

// page：讀一頁（C# CodexThreadHistory.HistoryPage）。turns＝回合清單（query 已帶 itemsView），否則是某回合的項目；
// 新格式（paginated）只讀要求的那一頁，舊格式由 CLI 還原整份歷史後在本機切頁（游標是位置）
func (ch *codexHistory) page(thread, query map[string]any, turns bool) (data []any, next any, err error) {
	threadID := str(query, "threadId")
	if str(thread, "historyMode") == "paginated" {
		method := "thread/items/list"
		if turns {
			method = "thread/turns/list"
		}
		page, err := ch.read(method, query)
		if err != nil {
			return nil, nil, err
		}
		arr, ok := page["data"].([]any)
		if !ok {
			return nil, nil, errors.New("Codex 歷史清單格式無法辨識")
		}
		return arr, page["nextCursor"], nil
	}
	if t, _ := thread["turns"].([]any); len(t) == 0 {
		full, err := ch.meta(threadID, true)
		if err != nil {
			return nil, nil, err
		}
		thread["turns"] = full["turns"]
	}
	var records []any
	all := anyList(thread["turns"])
	turnID := str(query, "turnId")
	if turns {
		for i := len(all) - 1; i >= 0; i-- {
			records = append(records, all[i])
		}
	} else {
		for _, t := range all {
			tm, _ := t.(map[string]any)
			if turnID != "" && str(tm, "id") != turnID {
				continue
			}
			for _, it := range anyList(tm["items"]) {
				records = append(records, map[string]any{"item": it})
			}
		}
	}
	offset := 0
	if cursor := str(query, "cursor"); cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 0 {
			return nil, nil, errors.New("歷史分頁位置無效")
		}
		offset = n
	}
	limit, _ := query["limit"].(int)
	if offset > len(records) {
		offset = len(records)
	}
	end := offset + limit
	if end > len(records) {
		end = len(records)
	}
	if len(records) > offset+limit {
		next = strconv.Itoa(offset + limit)
	}
	return records[offset:end], next, nil
}

// codexThreadPreview：開短命的 app-server 查一頁歷史：沒帶 turnId 是回合清單（新的在前），帶了是那一回合的項目（舊的在前）
func codexThreadPreview(exe, configDir, root, threadID, turnID, cursor string) (map[string]any, error) {
	ch, err := openCodexHistory(exe, configDir, root)
	if err != nil {
		return nil, err
	}
	defer ch.close()
	thread, err := ch.meta(threadID, false)
	if err != nil {
		return nil, err
	}
	turns := turnID == ""
	query := map[string]any{"threadId": threadID, "cursor": nil, "limit": 20, "sortDirection": "asc"}
	if cursor != "" {
		query["cursor"] = cursor
	}
	if turns {
		query["sortDirection"] = "desc"
		query["itemsView"] = "summary"
	} else {
		query["turnId"] = turnID
	}
	data, next, err := ch.page(thread, query, turns)
	if err != nil {
		return nil, err
	}
	created := int64(0)
	if f, ok := thread["createdAt"].(float64); ok {
		created = int64(f)
	}
	rows := []map[string]any{}
	for _, e := range data {
		entry, _ := e.(map[string]any)
		if turns {
			title := any(nil)
			for _, it := range anyList(entry["items"]) {
				im, _ := it.(map[string]any)
				if str(im, "type") == "userMessage" {
					title = codexImportTitle(codexUserText(im))
					break
				}
			}
			rows = append(rows, map[string]any{"id": entry["id"], "time": entry["startedAt"], "status": entry["status"], "title": title})
			continue
		}
		row, _ := entry["item"].(map[string]any)
		if r := codexHistoryRow(row, created); r != nil {
			rows = append(rows, r)
		}
	}
	return map[string]any{"title": codexHistoryTitle(thread), "rows": rows, "nextCursor": next}, nil
}

// codexImportTitle：標題只留第一個非空行、最多 60 字（C# ExternalConversationRules.MakeImportTitle）
func codexImportTitle(raw string) string {
	first := ""
	for _, l := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(l); t != "" {
			first = t
			break
		}
	}
	if first == "" {
		return "匯入的對話"
	}
	if r := []rune(first); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return first
}

func codexHistoryTitle(thread map[string]any) string {
	return codexImportTitle(firstNonBlank(str(thread, "name"), str(thread, "agentNickname"), str(thread, "preview")))
}

// codexCleanUserBlock：使用者訊息裡 Codex 自己放的環境說明不算使用者說的話
func codexCleanUserBlock(text string) string {
	t := strings.TrimSpace(text)
	if t == "" {
		return ""
	}
	lower := strings.ToLower(t)
	for _, p := range []string{"<environment_context>", "<permissions instructions>", "<instructions>", "<collaboration_mode>", "<app-context>", "<subagent_notification>", "# agents.md instructions"} {
		if strings.HasPrefix(lower, p) {
			return ""
		}
	}
	return t
}

func codexUserText(row map[string]any) string {
	var parts []string
	for _, b := range anyList(row["content"]) {
		bm, _ := b.(map[string]any)
		s := ""
		switch str(bm, "type") {
		case "text":
			s = codexCleanUserBlock(str(bm, "text"))
		case "skill", "mention":
			s = str(bm, "name")
		case "image", "localImage":
			s = "〔圖片〕"
		case "audio", "localAudio":
			s = "〔音訊〕"
		}
		if strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

func compactJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// codexHistoryRow：一個歷史項目 → 預覽的一列 {kind, title, text, detail, output, status}；沒有內容的文字項目回 nil（C# CodexThreadHistory.ToItem）
func codexHistoryRow(row map[string]any, _ int64) map[string]any {
	out := func(kind, title, text, detail, output, status string) map[string]any {
		return map[string]any{"kind": kind, "title": nilIfEmpty(title), "text": text, "detail": nilIfEmpty(detail), "output": nilIfEmpty(output), "status": status}
	}
	typ := str(row, "type")
	switch typ {
	case "userMessage":
		if t := codexUserText(row); strings.TrimSpace(t) != "" {
			return out("User", "", t, "", "", "Done")
		}
		return nil
	case "agentMessage", "plan":
		if t := str(row, "text"); strings.TrimSpace(t) != "" {
			return out("Assistant", "", t, "", "", "Done")
		}
		return nil
	case "reasoning":
		lines := []string{}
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
			return out("Thinking", "", t, "", "", "Done")
		}
		return nil
	}
	title := firstNonBlank(str(row, "tool"), str(row, "name"), typ)
	detail, output := "", ""
	switch typ {
	case "commandExecution":
		title, detail, output = codexDescribeCommand(row), str(row, "command"), str(row, "aggregatedOutput")
	case "fileChange":
		t, _, _, _ := codexFileChanges(row)
		title = t
		var diffs []string
		for _, c := range anyList(row["changes"]) {
			cm, _ := c.(map[string]any)
			diffs = append(diffs, str(cm, "diff"))
		}
		detail = strings.Join(diffs, "\n")
	case "mcpToolCall", "dynamicToolCall":
		if row["arguments"] != nil {
			detail = compactJSON(row["arguments"])
		}
		switch {
		case row["error"] != nil && isObject(row["error"]):
			output = compactJSON(row["error"])
		case row["result"] != nil:
			output = compactJSON(row["result"])
		case row["contentItems"] != nil:
			output = compactJSON(row["contentItems"])
		}
	case "subAgentActivity":
		title = firstNonBlank(str(row, "agentPath"), "子代理")
		if id := str(row, "agentThreadId"); codexUUIDRe.MatchString(id) {
			detail = "codex://threads/" + id
		}
	case "collabAgentToolCall":
		title = "子代理工作"
		var parts []string
		if p := str(row, "prompt"); p != "" {
			parts = append(parts, p)
		}
		for _, id := range anyList(row["receiverThreadIds"]) {
			if s, _ := id.(string); codexUUIDRe.MatchString(s) {
				parts = append(parts, "codex://threads/"+s)
			}
		}
		detail = strings.Join(parts, "\n")
	case "webSearch":
		title, detail = "網頁搜尋", str(row, "query")
	case "imageView":
		title, detail = "查看圖片", str(row, "path")
	case "imageGeneration":
		title = "產生圖片"
	case "contextCompaction":
		title = "壓縮對話"
	case "enteredReviewMode", "exitedReviewMode":
		title, detail = "程式碼審查", str(row, "review")
	case "functionCallOutput":
		title = firstNonBlank(str(row, "name"), "工具輸出")
		if s, ok := row["output"].(string); ok {
			output = s
		}
	default:
		title = fmt.Sprintf("歷史項目（%s）", typ)
	}
	status := "Done"
	switch str(row, "status") {
	case "failed":
		status = "Failed"
	case "declined":
		status = "Declined"
	case "inProgress":
		status = "Running"
	case "cancelled":
		status = "Cancelled"
	}
	return out("Tool", title, "", truncateTail(detail, 20000), truncateTail(output, 20000), status)
}

func isObject(v any) bool { _, ok := v.(map[string]any); return ok }
