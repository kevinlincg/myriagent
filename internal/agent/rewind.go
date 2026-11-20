package agent

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/claude"
)

// 回溯（C# AgentHub.Rewind.cs、ClaudeRewindRules；web-protocol 的 rewindPreview、rewind、rewound）：Claude 對話的使用者訊息可以回到「這則之前」——
// 對話：這則與之後的項目移除、文字與附件放回輸入框，下一次啟動以 --resume-session-at 前一輪最後的 assistant --fork-session 分支出新的 session
// （這則是第一則時開新的 session）；檔案：rewind_files 把代理以編輯工具改的檔案還原（Bash 改的不還原）。兩者可以分開選。
// 只在閒置、沒有背景工作時；項目要有 CliUUID（這個版本起送的 Claude 訊息）。

// rewindBlock：不能回溯的原因；可以回空字串
func (h *Hub) rewindBlock(c *Conv, it *Item) string {
	switch {
	case c.Meta.IsDraft || c.Meta.Provider != "Claude":
		return "只有這台電腦的 Claude 對話可以回溯"
	case it == nil || it.Kind != "User":
		return "找不到這則訊息"
	case it.CliUUID == "":
		return "這則訊息不能回溯（app 開始記錄之前送的、或不是在這個 app 送的）"
	case c.running:
		return "這一輪還在執行：先按停止再回溯"
	case c.x.rewinding:
		return "正在回溯"
	case c.x.bg.count() > 0:
		return "還有背景工作在跑：等它結束（或停止）再回溯"
	}
	return ""
}

func (h *Hub) transcriptOf(c *Conv) string {
	a := h.account(c.Meta.AccountID)
	if a == nil || !c.Meta.SessionStarted {
		return ""
	}
	return claude.FindTranscript(a.ConfigDir, c.Meta.SessionID, c.workDir(h))
}

// rewindFilesResult：rewind_files 的回應 {canRewind, filesChanged, insertions, deletions, error}
type rewindFilesResult struct {
	can      bool
	files    []string
	ins, del int64
	err      string
}

func describeRewindFilesError(e string) string {
	e = strings.TrimSpace(e)
	switch {
	case strings.Contains(strings.ToLower(e), "not enabled"):
		return "這個 Claude 程序沒有開檔案還原點（app 更新之前開的程序）：送一則訊息讓程序重開之後，新的訊息才有還原點"
	case strings.Contains(strings.ToLower(e), "no file checkpoint"):
		return "這則訊息沒有檔案還原點（app 開始記還原點之前送的訊息）"
	case e == "":
		return "檔案還原不了"
	}
	return e
}

func rewindFiles(sess *claude.Session, uuid string, dryRun bool) rewindFilesResult {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := sess.Control(ctx, map[string]any{"subtype": "rewind_files", "user_message_id": uuid, "dry_run": dryRun})
	if err != nil {
		return rewindFilesResult{err: describeRewindFilesError(err.Error())}
	}
	r := rewindFilesResult{ins: num(resp["insertions"]), del: num(resp["deletions"])}
	r.can, _ = resp["canRewind"].(bool)
	if list, ok := resp["filesChanged"].([]any); ok {
		for _, f := range list {
			if s, ok := f.(string); ok && s != "" && len(r.files) < 500 {
				r.files = append(r.files, s)
			}
		}
	}
	if !r.can {
		r.err = describeRewindFilesError(str(resp, "error"))
	}
	return r
}

func rewindPathLabel(p, cwd string) string {
	// macOS 的 /var 是 /private/var 的連結：CLI 回報的是實際路徑
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	if real, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		p = filepath.Join(real, filepath.Base(p))
	}
	rel, err := filepath.Rel(cwd, p)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return p
	}
	return rel
}

func init() {
	registerCommand("rewindPreview", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		itemID := str(msg, "itemId")
		reply := map[string]any{"type": "rewindPreview", "conversationId": c.Meta.ID, "requestId": msg["requestId"], "itemId": itemID}
		it := c.item(itemID)
		if b := h.rewindBlock(c, it); b != "" {
			reply["error"] = b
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
			reply["error"] = err.Error()
			h.sendTo(v, reply)
			return
		}
		c.x.rewinding = true
		sess, uuid, cwd, transcript, convID := c.sess, it.CliUUID, c.workDir(h), h.transcriptOf(c), c.Meta.ID
		go func() {
			point := claude.FindRewindPoint(claude.ReadTranscript(transcript), uuid)
			files := rewindFiles(sess, uuid, true)
			reply["conversation"] = point.Kind != "notFound"
			reply["conversationError"] = nil
			if point.Kind == "notFound" {
				reply["conversationError"] = "Claude 的對話紀錄裡找不到這則之前的分支點（例如剛好在自動壓縮之後）"
			}
			labels := []string{}
			for i, f := range files.files {
				if i == 100 {
					break
				}
				labels = append(labels, rewindPathLabel(f, cwd))
			}
			reply["files"], reply["fileCount"], reply["insertions"], reply["deletions"] = labels, len(files.files), files.ins, files.del
			reply["filesError"] = nil
			if !files.can {
				reply["filesError"] = files.err
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if c := h.convs[convID]; c != nil {
				c.x.rewinding = false
			}
			h.sendTo(v, reply)
		}()
	})
	registerCommand("rewind", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		files, _ := msg["files"].(bool)
		conversation, _ := msg["conversation"].(bool)
		if !files && !conversation {
			return
		}
		it := c.item(str(msg, "itemId"))
		if b := h.rewindBlock(c, it); b != "" {
			h.toast(v, b)
			return
		}
		var sess *claude.Session
		if files {
			if err := h.ensureSession(c); err != nil {
				h.toast(v, err.Error())
				return
			}
			sess = c.sess
		}
		c.x.rewinding = true
		uuid, transcript, convID, itemID := it.CliUUID, h.transcriptOf(c), c.Meta.ID, it.ID
		go func() {
			var point claude.RewindPoint
			var fr rewindFilesResult
			if files {
				fr = rewindFiles(sess, uuid, false)
			}
			if conversation && (!files || fr.can) {
				point = claude.FindRewindPoint(claude.ReadTranscript(transcript), uuid)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			defer h.kick()
			c := h.convs[convID]
			if c == nil {
				return
			}
			c.x.rewinding = false
			it := c.item(itemID)
			if files && !fr.can {
				suffix := ""
				if conversation {
					suffix = "（對話也沒有回溯）"
				}
				h.toast(v, "檔案沒有還原："+fr.err+suffix)
				return
			}
			preview := textFirstLine(it0Text(it))
			if r := []rune(preview); len(r) > 40 {
				preview = string(r[:40]) + "…"
			}
			if conversation {
				if point.Kind == "notFound" || c.running || it == nil {
					why := "對話已經變了，請再試一次"
					if point.Kind == "notFound" {
						why = "Claude 的對話紀錄裡找不到這則之前的分支點"
					}
					pre := ""
					if files {
						pre = "檔案已還原，但"
					}
					h.toast(v, pre+"對話沒有回溯："+why)
					return
				}
				h.applyConversationRewind(v, c, it, point)
			}
			text := "已把檔案還原到「" + preview + "」之前（以指令改的檔案不會還原；對話照舊）"
			if conversation {
				text = "已回溯到「" + preview + "」之前：之後的對話代理看不到了，那則訊息放回了輸入框"
				if files {
					text += "；檔案也還原了（以指令改的檔案不會還原）"
				}
			}
			c.notice(h, "", text)
			c.changed()
		}()
	})
}

func it0Text(it *Item) string {
	if it == nil {
		return ""
	}
	return it.Text
}

// applyConversationRewind：移除這則與之後的項目、記下分支點（第一則就開新的 session）、關掉程序，文字與附件放回輸入框
func (h *Hub) applyConversationRewind(v *View, c *Conv, it *Item, point claude.RewindPoint) {
	index := -1
	for i, x := range c.Items {
		if x == it {
			index = i
			break
		}
	}
	if index < 0 {
		return
	}
	for _, later := range append([]*Item{}, c.Items[index:]...) {
		h.removeItem(c, later.ID)
	}
	if point.Kind == "first" {
		c.Meta.SessionID, c.Meta.SessionStarted, c.Meta.ResumeAt = newUUID(), false, ""
	} else {
		c.Meta.ResumeAt = point.AssistantUUID
	}
	c.x.ctx = contextUsage{}
	// 開著的程序還記得之後的內容（閒置時 CLI 也可能自己開一輪）：關掉，下一則訊息從分支點開
	h.closeSession(c)
	for _, a := range it.Attachments {
		c.x.atts = append(c.x.atts, a)
	}
	c.Meta.UpdatedAt = nowMs()
	c.changed()
	c.dirtyComp = true
	h.sendTo(v, map[string]any{"type": "rewound", "conversationId": c.Meta.ID, "text": it.Text})
}
