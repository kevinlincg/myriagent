package agent

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
)

// 回溯（web-protocol 的 rewindPreview、rewind、rewound；C# AgentHub.Rewind.cs）：Claude 對話的使用者訊息可以回到「這則之前」——
// 對話：這則與之後的項目移除、文字放回輸入框，下一次啟動以 --resume-session-at 前一輪最後的 assistant --fork-session 分支出新的 session
// （這則是第一則時開新的 session）；檔案：rewind_files 把代理以編輯工具改的檔案還原（Bash 改的不還原）。兩者可以分開選。
// 只在閒置、沒有背景工作時；項目要有 CliUuid（這個版本起送的 Claude 訊息）

// rewindBackgroundBusy：這個對話還有背景工作在跑（背景工作那條工作線登記；沒登記＝不擋）
var rewindBackgroundBusy func(h *Hub, c *Conv) bool

func init() {
	registerCommand("rewindPreview", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.rewindPreview(v, c, str(msg, "itemId"), str(msg, "requestId"))
		}
	})
	registerCommand("rewind", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		files, _ := msg["files"].(bool)
		conv, _ := msg["conversation"].(bool)
		if c != nil && (files || conv) {
			h.rewind(v, c, str(msg, "itemId"), files, conv)
		}
	})
}

// rewindBlock：不能回溯的原因；可以回空字串
func (h *Hub) rewindBlock(c *Conv, it *Item) string {
	switch {
	case c.Meta.IsDraft || c.Meta.Provider != "Claude":
		return "只有這台電腦的 Claude 對話可以回溯"
	case it == nil || it.Kind != "User":
		return "找不到這則訊息"
	case it.CliUuid == "":
		return "這則訊息不能回溯（app 開始記錄之前送的、或不是在這個 app 送的）"
	case c.running:
		return "這一輪還在執行：先按停止再回溯"
	case c.rewinding:
		return "正在回溯"
	case rewindBackgroundBusy != nil && rewindBackgroundBusy(h, c):
		return "還有背景工作在跑：等它結束（或停止）再回溯"
	}
	return ""
}

// rewindFiles 以 rewind_files 問 CLI（不持有鎖）。dryRun 只回會改哪些檔案
type rewindFilesResult struct {
	canRewind  bool
	files      []string
	insertions int
	deletions  int
	err        string
}

func rewindFilesRequest(sess interface {
	Control(ctx context.Context, request map[string]any) (map[string]any, error)
}, uuid string, dryRun bool) rewindFilesResult {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := sess.Control(ctx, map[string]any{"subtype": "rewind_files", "user_message_id": uuid, "dry_run": dryRun})
	if err != nil {
		msg := err.Error()
		if ctx.Err() != nil {
			msg = "Claude 沒有回應（逾時或程序已結束）"
		}
		return rewindFilesResult{err: describeRewindFilesError(msg)}
	}
	r := rewindFilesResult{}
	r.canRewind, _ = resp["canRewind"].(bool)
	if fs, ok := resp["filesChanged"].([]any); ok {
		for _, f := range fs {
			if s, ok := f.(string); ok && s != "" && len(r.files) < 500 {
				r.files = append(r.files, s)
			}
		}
	}
	r.insertions, r.deletions = int(num(resp["insertions"])), int(num(resp["deletions"]))
	if !r.canRewind {
		e := strings.TrimSpace(str(resp, "error"))
		if e == "" {
			e = "這則訊息沒有檔案還原點"
		}
		r.err = describeRewindFilesError(e)
	}
	return r
}

// rewindPathLabel：工作資料夾裡的檔案顯示相對路徑，其他照原樣
func rewindPathLabel(path, cwd string) string {
	for _, wd := range workDirVariants(cwd) { // CLI 回報的是真實路徑（符號連結已解開）
		if rel, err := filepath.Rel(wd, path); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
			return rel
		}
	}
	return path
}

// rewindPreview：回溯前的預覽：對話回不回得去、檔案會改哪些（dry run）。結果只回給問的視窗
func (h *Hub) rewindPreview(v *View, c *Conv, itemID, requestID string) {
	reply := map[string]any{"type": "rewindPreview", "conversationId": c.Meta.ID, "requestId": requestID, "itemId": itemID}
	it := c.item(itemID)
	if block := h.rewindBlock(c, it); block != "" {
		reply["error"] = block
		h.sendTo(v, reply)
		return
	}
	index := 0
	for i, x := range c.Items {
		if x == it {
			index = i
		}
	}
	later := 0
	for _, x := range c.Items[index:] {
		if x.Kind == "User" {
			later++
		}
	}
	reply["laterItems"], reply["laterMessages"] = len(c.Items)-index, later
	if err := h.ensureSession(c); err != nil {
		// 程序開不起來：對話還是可以回溯（讀逐字稿），檔案還原不了
		reply["filesError"] = err.Error()
		reply["files"], reply["fileCount"], reply["insertions"], reply["deletions"] = []string{}, 0, 0, 0
		h.finishPreviewConversation(c, it, reply)
		h.sendTo(v, reply)
		return
	}
	c.rewinding = true
	sess, uuid, cwd, convID := c.sess, it.CliUuid, c.workDir(h), c.Meta.ID
	transcript := h.transcriptFor(c)
	go func() {
		point := findRewindPoint(readTranscriptLines(transcript), uuid)
		files := rewindFilesRequest(sess, uuid, true)
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if live := h.convs[convID]; live == c {
			c.rewinding = false
		}
		reply["conversation"] = point.kind != rewindNotFound
		if point.kind == rewindNotFound {
			reply["conversationError"] = "Claude 的對話紀錄裡找不到這則之前的分支點（例如剛好在自動壓縮之後）"
		} else {
			reply["conversationError"] = nil
		}
		labels := []string{}
		for i, f := range files.files {
			if i >= 100 {
				break
			}
			labels = append(labels, rewindPathLabel(f, cwd))
		}
		reply["files"], reply["fileCount"] = labels, len(files.files)
		reply["insertions"], reply["deletions"] = files.insertions, files.deletions
		if files.canRewind {
			reply["filesError"] = nil
		} else {
			reply["filesError"] = files.err
		}
		h.sendTo(v, reply)
	}()
}

// finishPreviewConversation：程序開不起來時只靠逐字稿回報對話回不回得去（持有 h.mu）
func (h *Hub) finishPreviewConversation(c *Conv, it *Item, reply map[string]any) {
	point := findRewindPoint(readTranscriptLines(h.transcriptFor(c)), it.CliUuid)
	reply["conversation"] = point.kind != rewindNotFound
	if point.kind == rewindNotFound {
		reply["conversationError"] = "Claude 的對話紀錄裡找不到這則之前的分支點（例如剛好在自動壓縮之後）"
	} else {
		reply["conversationError"] = nil
	}
}

// rewind：files＝還原檔案、conversation＝回溯對話；先做檔案（失敗就不動對話）
func (h *Hub) rewind(v *View, c *Conv, itemID string, files, conversation bool) {
	it := c.item(itemID)
	if block := h.rewindBlock(c, it); block != "" {
		h.toast(v, block)
		return
	}
	uuid := it.CliUuid
	var sess interface {
		Control(ctx context.Context, request map[string]any) (map[string]any, error)
	}
	if files {
		if err := h.ensureSession(c); err != nil {
			h.toastLevel(v, "檔案沒有還原："+err.Error()+conversationNote(conversation), "error")
			return
		}
		sess = c.sess
	}
	c.rewinding = true
	transcript := h.transcriptFor(c)
	convID := c.Meta.ID
	go func() {
		var res rewindFilesResult
		if files {
			res = rewindFilesRequest(sess, uuid, false)
		}
		var point rewindPoint
		if conversation && (!files || res.canRewind) {
			point = findRewindPoint(readTranscriptLines(transcript), uuid)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		if h.convs[convID] != c {
			return
		}
		c.rewinding = false
		if files && !res.canRewind {
			h.toastLevel(v, "檔案沒有還原："+orDefault(res.err, "不明的原因")+conversationNote(conversation), "error")
			return
		}
		preview := truncateRunes(textFirstLine(it.Text), 40)
		if len([]rune(textFirstLine(it.Text))) > 40 {
			preview += "…"
		}
		if conversation {
			// 等待期間開始了別的一輪、這則被移除：對話不動（檔案已經還原了就照實說）
			if point.kind == rewindNotFound || c.running || c.item(itemID) != it {
				reason := "對話已經變了，請再試一次"
				if point.kind == rewindNotFound {
					reason = "Claude 的對話紀錄裡找不到這則之前的分支點"
				}
				prefix := ""
				if files {
					prefix = "檔案已還原，但"
				}
				h.toastLevel(v, prefix+"對話沒有回溯："+reason, "error")
				c.needSave = true
				return
			}
			h.applyConversationRewind(v, c, it, point)
		}
		if conversation {
			extra := ""
			if files {
				extra = "；檔案也還原了（以指令改的檔案不會還原）"
			}
			c.notice(h, "", fmt.Sprintf("已回溯到「%s」之前：之後的對話代理看不到了，那則訊息放回了輸入框%s", preview, extra))
		} else {
			c.notice(h, "", fmt.Sprintf("已把檔案還原到「%s」之前（以指令改的檔案不會還原；對話照舊）", preview))
		}
		c.changed()
		log.Printf("對話 %s 回溯到 %s（檔案 %v、對話 %v）", convID, itemID, files, conversation)
	}()
}

func conversationNote(conversation bool) string {
	if conversation {
		return "（對話也沒有回溯）"
	}
	return ""
}

// applyConversationRewind：移除這則與之後的項目、記下分支點（第一則就開新的 session）、關掉程序，文字與附件放回輸入框
func (h *Hub) applyConversationRewind(v *View, c *Conv, it *Item, p rewindPoint) {
	index := 0
	for i, x := range c.Items {
		if x == it {
			index = i
		}
	}
	for _, later := range append([]*Item{}, c.Items[index:]...) {
		h.removeItem(c, later)
	}
	if p.kind == rewindFirst {
		c.Meta.SessionID = newUUID()
		c.Meta.SessionStarted = false
		c.Meta.ResumeAt = ""
	} else {
		c.Meta.ResumeAt = p.assistantUuid
	}
	c.Meta.ForkSourceTranscript = "" // 還沒分支的延伸對話回溯：分支點在副本裡，之後以 ResumeAt 從副本分支（保留副本）
	c.goal = ""
	// 開著的程序還記得之後的內容（閒置時 CLI 也可能自己開一輪）：關掉，下一則訊息從分支點開
	h.closeSession(c)
	c.restoreAttachments(it)
	c.Meta.UpdatedAt = nowMs()
	c.dirtyHeader, c.dirtyList, c.dirtyComp, c.needSave = true, true, true, true
	h.sendTo(v, map[string]any{"type": "rewound", "conversationId": c.Meta.ID, "text": it.Text})
}
