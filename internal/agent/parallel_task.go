package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kevinlincg/myriagent/internal/render"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 支線是獨立 CLI 對話，不對來源呼叫 stop／steer／resume；來源只收到介面通知。
type parallelTaskState struct {
	ParentID         string `json:"parentId"`
	Task             string `json:"task"`
	SourceDirectory  string `json:"sourceDirectory"`
	Worktree         string `json:"worktree,omitempty"`
	Status           string `json:"status"`
	SourcePermission string `json:"sourcePermission"`
	SyncPolicy       string `json:"syncPolicy"`
	NotifiedUser     string `json:"notifiedUser,omitempty"`
	SnapshotSeq      int64  `json:"snapshotSeq"`
	Prepared         bool   `json:"prepared"`
}

type ParallelTaskView struct {
	ConversationID string `json:"conversationId"`
	Status         string `json:"status"`
}

func init() {
	registerInitField("parallelTasks", func(h *Hub, v *View) any { return true })
	registerPublishFilter(func(h *Hub, c *Conv) (bool, bool) {
		st, err := h.readParallelTask(c)
		if err != nil {
			return false, false
		}
		if st == nil {
			return true, false
		}
		return st.SyncPolicy != policyLocalOnly, st.SyncPolicy == policyMetadata || st.SyncPolicy == policyPaused
	})
	registerCommandInterceptor(func(h *Hub, v *View, msg map[string]any) bool {
		if str(msg, "cmd") != "send" && str(msg, "cmd") != "parallelTask" {
			return false
		}
		c := h.convs[str(msg, "conversationId")]
		if c == nil {
			return false
		}
		st, err := h.readParallelTask(c)
		if err != nil {
			if str(msg, "cmd") == "parallelTask" {
				h.rejectParallelTask(v, c.Meta.ID, str(msg, "text"), "支線狀態無法確認，尚未送出："+err.Error())
			} else {
				h.rejectSend(v, c, str(msg, "text"), "支線狀態無法確認，尚未送出："+err.Error())
			}
			return true
		}
		if st != nil && !st.Prepared && !contextHandoffActive(c) && strings.TrimSpace(str(msg, "text")) != "/clear" {
			reason := "支線未能準備完整紀錄，請回原對話重新交給新代理；目前文字仍保留"
			if str(msg, "cmd") == "parallelTask" {
				h.rejectParallelTask(v, c.Meta.ID, str(msg, "text"), reason)
			} else {
				h.rejectSend(v, c, str(msg, "text"), reason)
			}
			return true
		}
		return false
	})
	registerStartHook(recoverParallelTasks)
	registerCommand("parallelTask", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			h.rejectParallelTask(v, str(msg, "conversationId"), str(msg, "text"), "來源對話已不存在，支線尚未建立")
			return
		}
		h.startParallelTask(v, c, str(msg, "text"))
	})
	registerInstructions(func(h *Hub, c *Conv) string {
		st, err := h.readParallelTask(c)
		if err != nil || st == nil {
			return ""
		}
		s := fmt.Sprintf("\n\n你是獨立支線代理，來源任務仍由原代理負責。只處理這個支線任務，不接管、停止或引導原任務。前文是建立支線當下的已保存快照，沒有原代理的隱藏狀態或之後的新進展。歷史工具被標為取消或中斷，只表示支線沒有繼承工具程序，不代表來源工具已停止；請留意工具旁的快照說明。來源資料夾：%q；你的工作資料夾：%q。", st.SourceDirectory, c.workDir(h))
		if st.Worktree != "" {
			s += "你使用獨立 Git worktree，基於建立當時的 HEAD；來源尚未提交的修改不會自動複製。歷史訊息裡的舊專案路徑請對應到你的 worktree；不要在來源 checkout 改檔、切分支、重設或合併。不要自動把變更合回主線。"
		} else {
			s += "本支線沒有建立 Git worktree；先以讀取、查詢和分析為主。若要改程式，先在獨立 worktree 準備專案，不要直接修改來源資料夾。"
		}
		return s
	})
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) {
		st, err := h.readParallelTask(c)
		if err != nil || st == nil || st.Status == "preparing" || contextHandoffActive(c) {
			return
		}
		user := ""
		for i := len(c.Items) - 1; i >= 0; i-- {
			if c.Items[i].Kind == "User" {
				user = c.Items[i].ID
				break
			}
		}
		if user == "" || st.NotifiedUser == user && st.Status == outcome {
			return
		}
		st.NotifiedUser, st.Status = user, outcome
		if err = h.saveParallelTask(c, st); err != nil {
			return
		}
		h.parallelTaskNotice(st.ParentID, c.Meta.ID, outcome)
	})
	registerWireItemHook(func(s *syncer, c *Conv, m map[string]any) {
		p, ok := m["parallelTask"].(map[string]any)
		if !ok || s == nil {
			return
		}
		s.mu.Lock()
		id := ""
		if s.cfg != nil {
			id = s.cfg.DeviceID
		}
		s.mu.Unlock()
		if child, ok := p["conversationId"].(string); ok && id != "" {
			p["conversationId"] = syncproto.ServerConversationID(id, child)
		}
	})
}

func (h *Hub) parallelTaskPath(c *Conv) string {
	return filepath.Join(h.convDir(c.Meta.ID), "parallel-task.json")
}

func (h *Hub) rejectParallelTask(v *View, id, text, reason string) {
	h.sendTo(v, map[string]any{"type": "sendRejected", "conversationId": id, "text": text, "reason": reason, "parallelTask": true})
	h.toastLevel(v, reason, "error")
}

func (h *Hub) saveParallelTask(c *Conv, st *parallelTaskState) error {
	p := h.parallelTaskPath(c)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".parallel-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func (h *Hub) readParallelTask(c *Conv) (*parallelTaskState, error) {
	p := h.parallelTaskPath(c)
	fi, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 128<<10 {
		return nil, fmt.Errorf("支線狀態不合格")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var st parallelTaskState
	if err = json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	if st.ParentID == "" || st.SourceDirectory == "" {
		return nil, fmt.Errorf("支線狀態不完整")
	}
	if st.SyncPolicy != policyFull && st.SyncPolicy != policyMetadata && st.SyncPolicy != policyLocalOnly && st.SyncPolicy != policyPaused {
		return nil, fmt.Errorf("支線同步政策不完整")
	}
	return &st, nil
}

func (h *Hub) parallelTaskNotice(parentID, childID, status string) {
	parent := h.convs[parentID]
	if parent == nil {
		return
	}
	text := "已交給新代理，原對話的執行狀態不受影響。"
	switch status {
	case turnCompleted:
		text = "支線任務已完成，結果在支線分頁。"
	case turnFailed:
		text = "支線任務未完成，請開啟支線查看原因；原本的工作不受影響。"
	case turnInterrupted:
		text = "支線任務已停止，原本的工作不受影響。"
	}
	parent.notice(h, "parallelTask", text)
	it := parent.Items[len(parent.Items)-1]
	it.Text = text
	it.ParallelTask = &ParallelTaskView{ConversationID: childID, Status: status}
}

func (h *Hub) startParallelTask(v *View, src *Conv, text string) {
	text = strings.TrimRight(text, " \t\r\n")
	fail := func(reason string) { h.rejectParallelTask(v, src.Meta.ID, text, reason) }
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > syncproto.MaxRemoteText {
		fail("請輸入支線任務，最多 16000 字")
		return
	}
	if h.closing || src.Meta.IsDraft || src.Meta.Ephemeral || contextHandoffActive(src) || contextSwitchWaiting(src) {
		fail("目前正在交接或尚未建立正式對話，請稍後再開支線")
		return
	}
	if src.sendBlockedByImport() || src.hasAttachmentsFor(v) {
		fail("支線任務目前請先用純文字送出；附件仍保留在輸入區")
		return
	}
	send, metaOnly := syncPublishPolicy(h, src)
	if v.mode == "remote" && (!send || metaOnly) {
		fail("來源對話目前不允許同步內容，無法從網頁建立支線；任務尚未送出")
		return
	}
	a := h.account(src.Meta.AccountID)
	if a == nil {
		fail("目前帳戶已移除，無法啟動新代理")
		return
	}
	id := newID("c")
	now := nowMs()
	c := &Conv{Meta: ConvMeta{ID: id, AccountID: src.Meta.AccountID, Provider: src.Meta.Provider, Title: "支線：" + titleFrom(text), Model: src.Meta.Model, Effort: src.Meta.Effort, Permission: "Ask", CreatedAt: now, UpdatedAt: now, SessionID: newUUID()}}
	c.Meta.Agent, c.Meta.OutputStyle = src.Meta.Agent, src.Meta.OutputStyle
	c.init()
	from, to := filepath.Join(h.convDir(src.Meta.ID), "attachments"), filepath.Join(h.convDir(id), "attachments")
	start, _ := handoffClearBoundary(src.Items)
	for _, it := range forkCopyItems(src.Items[start:], from, to) {
		it.CliUuid = "" // 新原生 session 沒有來源 UUID，不能對歷史快照執行原生回溯。
		c.Meta.Seq++
		it.ID = fmt.Sprintf("i%d", c.Meta.Seq)
		it.Seq = c.Meta.Seq
		c.Items = append(c.Items, it)
	}
	if src.goal != "" {
		it := c.addItem("Notice")
		it.NoticeKind = "handoffGoal"
		it.Text = src.goal
		it.HTML = render.Text("來源任務的歷史目標：" + src.goal)
	}
	policy := policyFull
	if !send {
		policy = policyLocalOnly
	} else if metaOnly {
		policy = policyMetadata
	}
	st := &parallelTaskState{ParentID: src.Meta.ID, Task: text, SourceDirectory: src.workDir(h), Status: "preparing", SourcePermission: src.Meta.Permission, SyncPolicy: policy, SnapshotSeq: c.Meta.Seq}
	if err := h.saveParallelTask(c, st); err != nil {
		fail("無法保存支線任務，尚未啟動：" + err.Error())
		return
	}
	c.running, c.status = true, "正在準備獨立支線…"
	contextHandoffBusy.Store(c, true)
	h.convs[id] = c
	c.save(h)
	h.parallelTaskNotice(src.Meta.ID, id, "preparing")
	h.pushConversations()
	h.pushAccounts()
	h.sendTo(v, map[string]any{"type": "parallelTaskCreated", "conversationId": src.Meta.ID, "childConversationId": id, "text": text})
	items := append([]*Item(nil), c.Items...)
	go h.prepareParallelTask(c, st, from, to, items)
}

func (h *Hub) prepareParallelTask(c *Conv, st *parallelTaskState, from, to string, items []*Item) {
	wd, worktree, err := h.parallelWorkDirectory(c.Meta.ID, st.SourceDirectory)
	if err == nil {
		err = copyParallelAttachments(from, to, items)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	defer contextHandoffBusy.Delete(c)
	if h.closing || h.convs[c.Meta.ID] != c {
		return
	}
	if c.stopping || !c.running {
		err = fmt.Errorf("支線準備已取消")
	}
	c.running, c.stopping, c.status = false, false, ""
	contextHandoffBusy.Delete(c)
	if err == nil {
		c.Meta.WorkingDirectory, c.Meta.CustomFolder = wd, true
		st.Worktree, st.Status = worktree, "ready"
		if worktree != "" {
			c.Meta.Permission = st.SourcePermission
		}
		err = h.saveParallelTask(c, st)
	}
	if err == nil {
		_, err = h.buildConversationHandoff(c)
	}
	if err == nil {
		a := h.account(c.Meta.AccountID)
		if a == nil {
			err = fmt.Errorf("來源帳戶已移除")
		} else {
			err = saveContextHandoffPending(h, c, a, false)
		}
	}
	if err != nil {
		h.failParallelPreparation(c, st, err)
		return
	}
	c.notice(h, "parallelTask", "這是獨立支線，使用建立當下的完整已保存紀錄；原對話的執行狀態不受影響。")
	st.Status = "running"
	st.Prepared = true
	if err = h.saveParallelTask(c, st); err != nil {
		h.failParallelPreparation(c, st, err)
		return
	}
	h.startTurnShown(c, st.Task, st.Task, nil)
}

func (h *Hub) failParallelPreparation(c *Conv, st *parallelTaskState, err error) {
	st.Status = turnFailed
	_ = h.saveParallelTask(c, st)
	it := c.addItem("User")
	it.Text = st.Task
	it.HTML = renderUserText(st.Task)
	c.errorItem("支線無法啟動，請回原對話重新交給新代理：" + err.Error())
	h.parallelTaskNotice(st.ParentID, c.Meta.ID, turnFailed)
	c.changed()
	c.save(h)
}

// 不搬動來源 checkout。Git 專案以 HEAD 建立獨立分支；非 Git 使用支線自己的工作區。
func (h *Hub) parallelWorkDirectory(id, source string) (string, string, error) {
	canonical, err := filepath.EvalSymlinks(source)
	if err != nil {
		return "", "", err
	}
	source = canonical
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	git, err := exec.LookPath("git")
	if err != nil {
		wd := filepath.Join(h.convDir(id), "workspace")
		return wd, "", os.MkdirAll(wd, 0700)
	}
	rootCmd := exec.CommandContext(ctx, git, "-C", source, "rev-parse", "--show-toplevel")
	b, err := rootCmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		// 只接受明確的非 Git；權限、路徑或損壞不能默默當成普通資料夾。
		probe := exec.CommandContext(ctx, git, "-C", source, "rev-parse", "--is-inside-work-tree")
		out, e := probe.CombinedOutput()
		if e == nil || !strings.Contains(string(out), "not a git repository") {
			return "", "", fmt.Errorf("無法確認來源工作目錄")
		}
		wd := filepath.Join(h.convDir(id), "workspace")
		return wd, "", os.MkdirAll(wd, 0700)
	}
	root := strings.TrimSpace(string(b))
	storageRoot, err := filepath.EvalSymlinks(h.root)
	if err != nil {
		return "", "", err
	}
	target := filepath.Join(storageRoot, "worktrees", "parallel", id)
	if rel, e := filepath.Rel(root, target); (e != nil && strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(target))) || (e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return "", "", fmt.Errorf("支線工作區與來源專案重疊，不能在來源專案內建立工作區")
	}
	if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, git, "-C", root, "worktree", "add", "-b", "myriagent/"+id, target, "HEAD")
	if out, e := cmd.CombinedOutput(); e != nil {
		return "", "", fmt.Errorf("建立獨立 worktree 失敗：%s", strings.TrimSpace(string(out)))
	}
	rel, err := filepath.Rel(root, source)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("來源資料夾不在專案內")
	}
	wd := filepath.Join(target, rel)
	if err = os.MkdirAll(wd, 0700); err != nil {
		return "", "", err
	}
	return wd, target, nil
}

// 只複製快照中已送出訊息參照的附件；不能把輸入區未送出的檔案順便帶進支線。
func copyParallelAttachments(from, to string, items []*Item) error {
	references := map[string]bool{}
	for _, item := range items {
		for _, a := range item.Attachments {
			rel, err := filepath.Rel(to, a.Path)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				references[rel] = true
			}
		}
	}
	if len(references) == 0 {
		return nil
	}
	fi, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("來源附件資料夾不合格")
	}
	root, err := filepath.EvalSymlinks(from)
	if err != nil {
		return err
	}
	for rel := range references {
		path := filepath.Join(from, rel)
		dst := filepath.Join(to, rel)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("附件不是一般檔案")
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		inside, err := filepath.Rel(root, resolved)
		if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
			return fmt.Errorf("附件路徑離開來源資料夾")
		}
		if err = os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			_ = in.Close()
			return err
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
		closeErr := out.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func recoverParallelTasks(h *Hub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.convs {
		st, err := h.readParallelTask(c)
		if err != nil || st == nil || (st.Status != "preparing" && st.Status != "ready" && st.Status != "running") {
			continue
		}
		if st.Status == "running" {
			st.Status = turnInterrupted
		} else {
			st.Status = turnFailed
		}
		_ = h.saveParallelTask(c, st)
		found := false
		for _, it := range c.Items {
			if it.Kind == "User" && it.Seq > st.SnapshotSeq {
				found = true
				break
			}
		}
		if !found {
			it := c.addItem("User")
			it.Text = st.Task
			it.HTML = renderUserText(st.Task)
		}
		c.errorItem("App 重啟後支線狀態無法確認，未自動重送；請先查看支線紀錄，再決定如何接續。")
		h.parallelTaskNotice(st.ParentID, c.Meta.ID, st.Status)
		c.save(h)
	}
}
