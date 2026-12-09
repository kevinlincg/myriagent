package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/acp"
)

// 延伸成新對話（web-protocol 的 forkConversation；C# AgentHub.Fork.cs、ConversationForkRules.cs）：複製這個對話的項目與附件，
// 開一個由新的代理接手的對話，之後兩邊各自進行。Claude 以原對話逐字稿當下的副本 --fork-session 分支（新的代理帶著完整的前文）。
// Grok 已建立的對話呼叫 _x.ai/session/fork（完整紀錄含工具結果）；失敗或還沒建立過就同其他代理，第一則訊息附前文節錄。
// 只有桌面這台的正式對話；原對話執行中也可以延伸（進行中的部分在新對話算已中斷）。
// 與 C# 的差異：Grok 分叉只在原對話的程序還開著時做（C# 會先續接）；媒體留存（MediaKeeper）還沒有，回覆媒體照舊指到原檔

const (
	forkSourceFolder = "fork-source" // Claude 的逐字稿副本放在新對話資料夾的這個子資料夾（新的 session 開始後刪掉）
	forkMaxRecap     = 30_000        // 前文節錄的上限（字）
	forkRecapIntro   = "（系統說明：這是從另一個對話延伸出來的新對話，你是接手的新代理，看不到原對話的工具結果；以下是先前對話的節錄，供你了解前情；請直接回應最後這則新訊息。）\n"
	forkToolNote     = "（延伸時這個工具還在原對話執行：在這個延伸的對話裡算已中斷，結果要看原對話）"
	forkStaleCard    = "延伸時這張卡還在原對話等回應：在這個延伸的對話裡不能回應（原對話照常可以）"
)

func init() {
	registerCommand("forkConversation", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.forkConversation(v, c, msg["paneId"])
		}
	})
}

// forkBlock：不能延伸的原因；可以回空字串
func forkBlock(c *Conv) string {
	switch {
	case c.Meta.IsDraft:
		return "還沒送出過訊息的對話沒有內容可以延伸"
	case c.forking:
		return "正在延伸這個對話"
	}
	return ""
}

var forkSuffixRe = regexp.MustCompile(`（延伸(?: (\d+))?）$`)

// forkTitle：原標題加「（延伸）」；已經是延伸出來的（「（延伸）」「（延伸 N）」結尾）改成下一個編號
func forkTitle(source string) string {
	title := strings.TrimSpace(source)
	if title == "" {
		title = "新對話"
	}
	loc := forkSuffixRe.FindStringSubmatchIndex(title)
	if loc == nil {
		return title + "（延伸）"
	}
	n := 1
	if loc[2] >= 0 {
		if p, err := strconv.Atoi(title[loc[2]:loc[3]]); err == nil {
			n = p
		}
	}
	return title[:loc[0]] + "（延伸 " + strconv.Itoa(n+1) + "）"
}

// forkNotice：新對話的提示（加在複製過來的項目之後）：從哪裡延伸、新的代理看得到多少前情、原對話當時是不是還在執行
func forkNotice(sourceTitle string, native, sourceRunning bool) string {
	title := strings.TrimSpace(sourceTitle)
	if title == "" {
		title = "原對話"
	}
	if r := []rune(title); len(r) > 40 {
		title = string(r[:40]) + "…"
	}
	s := "從「" + title + "」延伸出來的新對話：上面是複製過來的內容，接下來由新的代理接手，和原對話各自進行。"
	if native {
		s += "新的代理帶著原對話的完整紀錄（含工具結果）。"
	} else {
		s += "新的代理看不到先前的工具結果：送出第一則訊息時會附上前文節錄。"
	}
	if sourceRunning {
		s += "延伸時原對話還在執行，進行中的部分在這裡算已中斷。"
	}
	return s
}

// forkCopyItems：複製原對話的項目給新對話：每一項都是新的實例與新的 id；只在原對話有意義的欄位清掉；
// 延伸時還沒結束的項目收尾（空的回覆與思考拿掉、執行中的工具與回覆算已中斷、等回應的卡片失效——新對話的代理沒有提出它）；
// 附件的路徑從原對話的資料夾改到新對話的。CliUuid 保留：Claude 的分支保留每則訊息的 uuid，新對話照樣能回溯
func forkCopyItems(src []*Item, fromDir, toDir string) []*Item {
	var out []*Item
	for _, o := range src {
		if o == nil {
			continue
		}
		if o.Status == "Running" && (o.Kind == "Assistant" || o.Kind == "Thinking") && strings.TrimSpace(o.Text) == "" {
			continue
		}
		var it Item
		b, _ := json.Marshal(o)
		_ = json.Unmarshal(b, &it)
		it.RequestID = ""
		it.ToolUseID = ""
		settleForkItem(&it)
		for i := range it.Attachments {
			it.Attachments[i].Path = rebasePath(it.Attachments[i].Path, fromDir, toDir)
		}
		out = append(out, &it)
	}
	return out
}

// settleForkItem：延伸時還沒結束的項目收尾（待辦清單照舊：它記的是進度，不是程序的狀態）
func settleForkItem(it *Item) {
	if it.Kind == "Plan" {
		return
	}
	switch it.Status {
	case "Running":
		if it.Kind == "Tool" || it.Kind == "Assistant" {
			it.Status = "Cancelled"
		} else {
			it.Status = "Done"
		}
		if it.Kind == "Tool" {
			if it.Output == "" {
				it.Output = forkToolNote
			} else {
				it.Output = strings.TrimRight(it.Output, " \t\r\n") + "\n" + forkToolNote
			}
		}
	case "Waiting":
		it.Status = "Cancelled"
		if it.Kind == "Approval" || it.Kind == "Question" || it.Kind == "PlanApproval" {
			it.Output = forkStaleCard
		}
	}
}

// rebasePath：在 from 資料夾底下的路徑改到 to 底下；不在底下、空的照原樣
func rebasePath(path, from, to string) string {
	if path == "" || from == "" {
		return path
	}
	from = strings.TrimRight(from, `/\`)
	if len(path) > len(from) && strings.EqualFold(path[:len(from)], from) && (path[len(from)] == '/' || path[len(from)] == '\\') {
		return strings.TrimRight(to, `/\`) + path[len(from):]
	}
	return path
}

// forkRecap：延伸出來、CLI 對話還沒建立的新對話第一則訊息前面附的前文節錄（只收 /clear 之後的使用者與代理文字；沒有內容回空字串）
func forkRecap(items []*Item) string {
	var lines []string
	total := 0
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.Kind == "Notice" && it.NoticeKind == "clear" {
			break
		}
		line := ""
		switch {
		case it.Kind == "User" && strings.TrimSpace(it.Text) != "":
			line = "【使用者】" + strings.TrimSpace(it.Text)
		case it.Kind == "User" && len(it.Attachments) > 0:
			var names []string
			for _, a := range it.Attachments {
				names = append(names, a.Name)
			}
			line = "【使用者】（附件：" + strings.Join(names, "、") + "）"
		case it.Kind == "Assistant" && strings.TrimSpace(it.Text) != "":
			line = "【代理】" + strings.TrimSpace(it.Text)
		default:
			continue
		}
		if r := []rune(line); len(r) > 2000 {
			line = string(r[:2000]) + "…（略）"
		}
		if total+len([]rune(line)) > forkMaxRecap {
			break
		}
		lines = append(lines, line)
		total += len([]rune(line))
	}
	if len(lines) == 0 {
		return ""
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return forkRecapIntro + strings.Join(lines, "\n\n") + "\n（節錄結束）\n\n"
}

// withForkRecap：延伸出來、CLI 對話還沒建立的新對話：第一則訊息附前文節錄（startTurn 呼叫）
func (h *Hub) withForkRecap(c *Conv, text string) string {
	if c.Meta.ForkedFrom == "" || c.Meta.SessionStarted {
		return text
	}
	// 使用者這則已經加進 c.Items 了，節錄只收它之前的
	items := c.Items
	if n := len(items); n > 0 && items[n-1].Kind == "User" {
		items = items[:n-1]
	}
	if r := forkRecap(items); r != "" {
		return r + text
	}
	return text
}

func (h *Hub) forkConversation(v *View, src *Conv, paneID any) {
	if block := forkBlock(src); block != "" {
		h.toast(v, block)
		return
	}
	forkID := newID("c")
	fromAtt := filepath.Join(h.convDir(src.Meta.ID), "attachments")
	toAtt := filepath.Join(h.convDir(forkID), "attachments")
	items := forkCopyItems(src.Items, fromAtt, toAtt)
	sourceRunning := src.running
	meta := src.Meta
	workDir := src.workDir(h)
	transcript := ""
	if meta.Provider == "Claude" && meta.SessionStarted && h.account(meta.AccountID) != nil {
		transcript = h.transcriptFor(src)
	}
	var grok *acpProc
	if p, ok := src.proc.(*acpProc); ok && meta.Provider == "Grok" && meta.SessionStarted && p.opened && p.sessionID != "" && p.conn != nil && p.conn.Alive() {
		grok = p
	}
	grokSession := ""
	if grok != nil {
		grokSession = grok.sessionID
	}
	snapshotPath := ""
	if transcript != "" {
		snapshotPath = filepath.Join(h.convDir(forkID), forkSourceFolder, filepath.Base(transcript))
	}
	src.forking = true
	srcID := src.Meta.ID
	go func() {
		snapshot := ""
		if transcript != "" {
			snapshot = snapshotTranscript(transcript, snapshotPath)
		}
		copyDirQuiet(fromAtt, toAtt)
		grokFork := ""
		if grok != nil {
			grokFork = forkGrokSession(grok.conn, grokSession, workDir)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if live := h.convs[srcID]; live != nil {
			live.forking = false
		}
		h.finishFork(v, paneID, forkID, meta, workDir, items, sourceRunning, snapshot, grokFork)
	}()
}

// finishFork：背景複製完之後建立新對話（持有 h.mu）
func (h *Hub) finishFork(v *View, paneID any, forkID string, meta ConvMeta, workDir string, items []*Item, sourceRunning bool, snapshot, grokFork string) {
	native := snapshot != "" || grokFork != ""
	now := nowMs()
	fm := ConvMeta{
		ID: forkID, AccountID: meta.AccountID, Provider: meta.Provider, Title: forkTitle(meta.Title),
		Model: meta.Model, Effort: meta.Effort, Permission: meta.Permission,
		// 同一個工作資料夾（原對話用自己的工作區時也指到那裡）：延伸的是同一件事，代理先前寫的檔案、逐字稿裡的路徑都在那裡
		WorkingDirectory: workDir, CustomFolder: true,
		CreatedAt: now, UpdatedAt: now,
	}
	fm.Agent, fm.OutputStyle = meta.Agent, meta.OutputStyle
	fm.ForkedFrom, fm.ForkedFromTitle = meta.ID, meta.Title
	fm.SessionID = newUUID() // 還沒建立 CLI 對話：先備一個新的 session id（Codex／Grok 第一輪後會換成實際的）
	switch {
	case grokFork != "":
		fm.SessionID, fm.SessionStarted = grokFork, true
	case snapshot != "":
		// 原對話回溯過、還沒送出：Claude 分支點照樣帶過去
		fm.SessionID, fm.SessionStarted = newUUID(), true
		fm.ResumeAt, fm.ForkSourceTranscript = meta.ResumeAt, snapshot
	}
	c := &Conv{Meta: fm}
	c.init()
	for _, it := range items {
		c.Meta.Seq++
		it.Seq = c.Meta.Seq
		it.ID = "i" + strconv.FormatInt(c.Meta.Seq, 10)
		c.Items = append(c.Items, it)
	}
	c.notice(h, "fork", forkNotice(meta.Title, native, sourceRunning))
	c.dirtyItems = map[string]bool{}
	h.convs[forkID] = c
	c.save(h)
	h.pushConversations()
	h.pushAccounts()
	if _, open := h.views[v]; open && !v.closed {
		v.open[forkID] = true
		h.sendTo(v, h.conversationMsg(c, paneID))
		h.fireConvEvent(convOpened, v, c)
		h.sendTo(v, map[string]any{"type": "focusConversation", "conversationId": forkID})
		h.toastLevel(v, "已延伸成新的對話：在這裡交代新的代理接下來要做的事", "success")
	}
}

// forgetForkSource：延伸出來的 Claude 對話分支好了：清掉 meta 的來源，在背景刪掉這個對話資料夾裡的副本
func (h *Hub) forgetForkSource(c *Conv) {
	path := c.Meta.ForkSourceTranscript
	c.Meta.ForkSourceTranscript = ""
	c.needSave = true
	if path == "" {
		return
	}
	folder := filepath.Join(h.convDir(c.Meta.ID), forkSourceFolder)
	// 只刪這個對話自己的 fork-source（meta 被改成別處的路徑也不碰）
	if filepath.Clean(filepath.Dir(path)) != filepath.Clean(folder) {
		return
	}
	go func() {
		if err := os.RemoveAll(folder); err != nil {
			log.Printf("延伸對話 %s：刪除逐字稿副本失敗：%v", c.Meta.ID, err)
		}
	}()
}

// snapshotTranscript：原對話逐字稿的副本：照位元組複製（不擋 CLI 寫入；只搬位元組、不解析不改寫），截到最後一個換行
// （執行中時 CLI 可能正寫到一半）。沒有檔案、複製不了或沒有完整的一行回空字串（新對話改附前文節錄）
func snapshotTranscript(source, target string) string {
	in, err := os.Open(source)
	if err != nil {
		return ""
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return ""
	}
	b, err := io.ReadAll(in)
	if err != nil {
		log.Printf("延伸對話：複製 Claude 逐字稿 %s 失敗：%v，改附前文節錄", source, err)
		return ""
	}
	keep := bytes.LastIndexByte(b, '\n') + 1
	if keep <= 0 {
		return ""
	}
	if err := os.WriteFile(target, b[:keep], 0o600); err != nil {
		log.Printf("延伸對話：寫入逐字稿副本 %s 失敗：%v", target, err)
		return ""
	}
	return target
}

// copyDirQuiet：資料夾整份複製（已存在的不覆蓋）；個別檔案複製不了就略過
func copyDirQuiet(from, to string) {
	_ = filepath.Walk(from, func(p string, fi os.FileInfo, err error) error {
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if _, err := os.Stat(dst); err == nil {
			return nil
		}
		if os.MkdirAll(filepath.Dir(dst), 0o755) != nil {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil
		}
		_, _ = io.Copy(out, in)
		_ = out.Close()
		return nil
	})
}

// forkGrokSession：Grok 已建立的對話以 _x.ai/session/fork 整份複製成新的 session（不持有鎖）；失敗回空字串（改附前文節錄）
func forkGrokSession(conn *acp.Conn, sessionID, workDir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := conn.Request(ctx, "_x.ai/session/fork", map[string]any{
		"sessionId": sessionID, "sourceSessionId": sessionID, "sourceCwd": workDir, "newCwd": workDir, "newSessionId": newUUID(),
	})
	if err != nil {
		log.Printf("Grok 分叉失敗：%v", err)
		return ""
	}
	m, _ := res.(map[string]any)
	id := str(m, "newSessionId")
	if id == "" {
		log.Printf("Grok 分叉回應沒有 newSessionId")
	}
	return id
}
