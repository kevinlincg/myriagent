package agent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParallelTaskDoesNotInterruptSourceAndCopiesFullHistory(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢處理主線"})
	tv.wait("主線執行中", hasItem("Assistant", "慢慢來"))
	h.mu.Lock()
	src := h.convs[id]
	process := src.proc
	sid := src.Meta.SessionID
	src.queue = []QueuedMessage{{ID: "q-keep", Text: "主線下一則"}}
	originalTurn := codexOf(src).turnID
	it := src.addItem("Tool")
	it.Status = "Completed"
	it.Output = strings.Repeat("完整紀錄不可截斷。", 4000) + "歷史末尾標記"
	output := it.Output
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "parallelTask", "conversationId": id, "text": "請整理目前狀況"})
	ack := tv.wait("建立支線", func(m map[string]any) bool { return m["type"] == "parallelTaskCreated" || m["type"] == "sendRejected" })
	if ack["type"] != "parallelTaskCreated" {
		t.Fatalf("支線遭拒：%v", ack)
	}
	childID := ack["childConversationId"].(string)
	waitCond(t, h, "支線獨立完成", func() bool {
		c := h.convs[childID]
		if c == nil || c.running || contextHandoffActive(c) {
			return false
		}
		st, e := h.readParallelTask(c)
		return e == nil && st != nil && st.Status == turnCompleted
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	child := h.convs[childID]
	if !src.running || src.stopping || src.proc != process || src.Meta.SessionID != sid || codexOf(src).turnID != originalTurn {
		t.Fatal("支線不應更動原程序或輪次")
	}
	if len(src.queue) != 1 || src.queue[0].Text != "主線下一則" {
		t.Fatal("不能消耗來源佇列")
	}
	if child.proc == process || child.Meta.SessionID == sid || child.workDir(h) == src.workDir(h) {
		t.Fatal("支線必須有獨立程序、session和資料夾")
	}
	archive, err := h.loadConversationHandoff(child)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(archive.JSONPath)
	if err != nil || !strings.Contains(string(b), output) {
		t.Fatal("必須帶完整工具結果", err)
	}
	found := false
	for _, it := range src.Items {
		if it.ParallelTask != nil && it.ParallelTask.ConversationID == childID && it.ParallelTask.Status == turnCompleted {
			found = true
		}
	}
	if !found {
		t.Fatal("來源只應收到支線完成介面通知")
	}
	for _, method := range []string{"turn/interrupt", "turn/steer"} {
		if len(codexCalls(t, log, method)) != 0 {
			t.Fatalf("不應呼叫%s", method)
		}
	}
	starts := codexCalls(t, log, "turn/start")
	if len(starts) != 2 {
		t.Fatalf("主線與支線各一輪：%v", starts)
	}
	raw, _ := json.Marshal(starts[1])
	if !strings.Contains(string(raw), archive.JSONPath) || !strings.Contains(string(raw), "請整理目前狀況") {
		t.Fatal("支線實際輸入缺少完整索引或任務")
	}
}

func TestParallelWorktreeDoesNotTouchDirtySource(t *testing.T) {
	h, _ := newTestHub(t)
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("git %v: %s %v", args, b, e)
		}
		return strings.TrimSpace(string(b))
	}
	git("init")
	git("config", "user.email", "test@example.invalid")
	git("config", "user.name", "測試")
	file := filepath.Join(repo, "code.txt")
	_ = os.WriteFile(file, []byte("committed"), 0600)
	git("add", "code.txt")
	git("commit", "-m", "初始")
	_ = os.WriteFile(file, []byte("主線尚未提交"), 0600)
	before := git("status", "--porcelain")
	wd, worktree, err := h.parallelWorkDirectory("c1234567890abcdef", repo)
	if err != nil {
		t.Fatal(err)
	}
	if wd == repo || worktree == "" {
		t.Fatal("必須使用獨立worktree")
	}
	b, _ := os.ReadFile(filepath.Join(wd, "code.txt"))
	if string(b) != "committed" {
		t.Fatal("支線以HEAD建立，不偷搬來源未提交修改")
	}
	if git("status", "--porcelain") != before {
		t.Fatal("來源狀態被更動")
	}
	_ = os.WriteFile(filepath.Join(wd, "code.txt"), []byte("支線的修改"), 0600)
	b, _ = os.ReadFile(file)
	if string(b) != "主線尚未提交" {
		t.Fatal("支線覆蓋了來源")
	}
	git("worktree", "remove", "--force", worktree)
}

func TestParallelTaskRejectsAttachmentsWithoutConsumingInput(t *testing.T) {
	h, tv, _ := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢處理"})
	tv.wait("執行中", hasItem("Assistant", "慢慢來"))
	h.mu.Lock()
	src := h.convs[id]
	src.attState().pending = []*attachment{{ID: "keep", FileName: "keep.png", Kind: attKindImage}}
	n := len(h.convs)
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "parallelTask", "conversationId": id, "text": "支線需求"})
	tv.wait("保留輸入", func(m map[string]any) bool { return m["type"] == "sendRejected" && m["text"] == "支線需求" })
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.convs) != n || len(src.att.pending) != 1 || !src.running {
		t.Fatal("拒絕不能取走附件或停止主線")
	}
}

func TestParallelAttachmentSnapshotExcludesUnsentAndRejectsBrokenReferences(t *testing.T) {
	from, to := filepath.Join(t.TempDir(), "from"), filepath.Join(t.TempDir(), "to")
	_ = os.MkdirAll(from, 0700)
	_ = os.WriteFile(filepath.Join(from, "sent.png"), []byte("已送出圖片"), 0600)
	_ = os.WriteFile(filepath.Join(from, "draft.png"), []byte("不可擅自讀取的草稿"), 0600)
	items := []*Item{{Kind: "User", Attachments: []Attachment{{Path: filepath.Join(to, "sent.png")}}}}
	if err := copyParallelAttachments(from, to, items); err != nil {
		t.Fatal(err)
	}
	if b, e := os.ReadFile(filepath.Join(to, "sent.png")); e != nil || string(b) != "已送出圖片" {
		t.Fatal("已送出附件未複製", e)
	}
	if _, e := os.Stat(filepath.Join(to, "draft.png")); !os.IsNotExist(e) {
		t.Fatal("未送出附件不可交給支線")
	}
	items[0].Attachments[0].Path = filepath.Join(to, "missing.png")
	if err := copyParallelAttachments(from, to, items); err == nil {
		t.Fatal("已送出的缺少附件不能假裝完整交接")
	}
	outside := filepath.Join(t.TempDir(), "outside.png")
	_ = os.WriteFile(outside, []byte("外部資料"), 0600)
	_ = os.Symlink(outside, filepath.Join(from, "linked.png"))
	items[0].Attachments[0].Path = filepath.Join(to, "linked.png")
	if err := copyParallelAttachments(from, to, items); err == nil {
		t.Fatal("不可沿符號連結複製外部資料")
	}
}

func TestParallelStatePrivacyAndCorruptionFailClosed(t *testing.T) {
	h, tv := newTestHub(t)
	c := &Conv{Meta: ConvMeta{ID: "c1234567890abcdef", Provider: "Claude"}}
	c.init()
	h.mu.Lock()
	h.convs[c.Meta.ID] = c
	for _, policy := range []string{policyFull, policyMetadata, policyLocalOnly} {
		st := &parallelTaskState{ParentID: "c1111111111111111", Task: "保留請求", SourceDirectory: t.TempDir(), Status: "running", SyncPolicy: policy}
		if err := h.saveParallelTask(c, st); err != nil {
			t.Fatal(err)
		}
		send, meta := syncPublishPolicy(h, c)
		if send != (policy != policyLocalOnly) || meta != (policy == policyMetadata) {
			t.Fatalf("來源的同步限制必須保留：%s %v %v", policy, send, meta)
		}
	}
	_ = os.WriteFile(h.parallelTaskPath(c), []byte("損壞"), 0600)
	send, _ := syncPublishPolicy(h, c)
	h.mu.Unlock()
	if send {
		t.Fatal("損壞狀態不可退回全部同步")
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "不能裸送"})
	tv.wait("損壞狀態保留輸入", func(m map[string]any) bool { return m["type"] == "sendRejected" && m["text"] == "不能裸送" })
}

func TestParallelTaskAllProvidersKeepSourceIndependent(t *testing.T) {
	for _, provider := range []string{"Claude", "Codex", "Antigravity", "Grok"} {
		t.Run(provider, func(t *testing.T) {
			var h *Hub
			var tv *testView
			var id string
			switch provider {
			case "Claude":
				h, tv, _ = newOpsHub(t)
				id = startToolTurn(t, h, tv)
			case "Codex":
				h, tv, _ = newCodexTestHub(t)
				id = tv.newCodexDraft()
				tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢處理"})
				tv.wait("來源回覆中", hasItem("Assistant", "慢慢來"))
			default:
				fake := "grok"
				if provider == "Antigravity" {
					fake = "agy"
				}
				var account string
				h, tv, account, _ = newACPTestHub(t, fake, provider)
				id = tv.draftFor(account, "parallel")
				tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢處理"})
				tv.wait("來源回覆中", hasItem("Assistant", "慢慢來"))
			}
			h.mu.Lock()
			src := h.convs[id]
			proc, sess := src.proc, src.sess
			sid := src.Meta.SessionID
			h.mu.Unlock()
			tv.send(map[string]any{"cmd": "parallelTask", "conversationId": id, "text": "只做獨立整理"})
			ack := tv.wait("子代理已建立", func(m map[string]any) bool { return m["type"] == "parallelTaskCreated" || m["type"] == "sendRejected" })
			if ack["type"] != "parallelTaskCreated" {
				t.Fatal(ack)
			}
			childID := ack["childConversationId"].(string)
			waitCond(t, h, "子代理獨立開始", func() bool {
				child := h.convs[childID]
				return child != nil && child.Meta.SessionStarted && !contextHandoffActive(child)
			})
			h.mu.Lock()
			running := h.convs[childID].running
			h.mu.Unlock()
			if running {
				tv.send(map[string]any{"cmd": "stop", "conversationId": childID})
				waitCond(t, h, "只停止子代理", func() bool { return !h.convs[childID].running })
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if !src.running || !h.alive(src) || src.proc != proc || src.sess != sess || src.Meta.SessionID != sid {
				t.Fatal("子代理執行或停止影響了主線")
			}
		})
	}
}

func TestParallelTaskClearBoundaryDoesNotCopyOldHistoryOrUUID(t *testing.T) {
	h, tv, _ := newCodexTestHub(t)
	account := codexAccountID(h)
	src := &Conv{Meta: ConvMeta{ID: "c1111111111111111", Provider: "Codex", AccountID: account, Permission: "Ask", Model: "default", Seq: 3}}
	src.init()
	src.Items = []*Item{{ID: "i1", Seq: 1, Kind: "User", Text: "清除前不可恢復", CliUuid: "old-uuid", Attachments: []Attachment{{Path: filepath.Join(h.convDir(src.Meta.ID), "attachments", "missing-old.png")}}}, {ID: "i2", Seq: 2, Kind: "Notice", NoticeKind: "clear"}, {ID: "i3", Seq: 3, Kind: "User", Text: "現在的任務", CliUuid: "new-source-uuid"}}
	_ = os.MkdirAll(src.workDir(h), 0700)
	h.mu.Lock()
	h.convs[src.Meta.ID] = src
	h.setConversationPolicy(tv.v, src, src.Meta.ID, policyLocalOnly)
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "parallelTask", "conversationId": src.Meta.ID, "text": "繼續目前工作"})
	ack := tv.wait("清除後支線", func(m map[string]any) bool { return m["type"] == "parallelTaskCreated" })
	id := ack["childConversationId"].(string)
	waitCond(t, h, "清除後支線完成", func() bool {
		c := h.convs[id]
		return c != nil && c.Meta.SessionStarted && !c.running && !contextHandoffActive(c)
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	for _, it := range c.Items {
		if strings.Contains(it.Text, "清除前不可恢復") || it.CliUuid == "new-source-uuid" || it.CliUuid == "old-uuid" {
			t.Fatal("不能恢復舊內容或來源原生UUID")
		}
	}
	send, _ := syncPublishPolicy(h, c)
	if send {
		t.Fatal("支線不得繞過來源localOnly政策")
	}
}

func TestParallelTaskPreparingRestartRetainsUnexecutedRequest(t *testing.T) {
	h := &Hub{root: t.TempDir(), convs: map[string]*Conv{}, views: map[*View]struct{}{}}
	parent := &Conv{Meta: ConvMeta{ID: "c1111111111111111", Provider: "Claude"}}
	parent.init()
	h.convs[parent.Meta.ID] = parent
	parent.save(h)
	child := &Conv{Meta: ConvMeta{ID: "c2222222222222222", Provider: "Claude", Permission: "Ask"}}
	child.init()
	h.convs[child.Meta.ID] = child
	child.save(h)
	st := &parallelTaskState{ParentID: parent.Meta.ID, Task: "重啟也不能丟掉的任務", SourceDirectory: t.TempDir(), Status: "preparing", SyncPolicy: policyFull}
	if err := h.saveParallelTask(child, st); err != nil {
		t.Fatal(err)
	}
	reloaded := &Hub{root: h.root, convs: map[string]*Conv{}, views: map[*View]struct{}{}}
	reloaded.loadConversations()
	recoverParallelTasks(reloaded)
	c := reloaded.convs[child.Meta.ID]
	state, err := reloaded.readParallelTask(c)
	if err != nil || state.Status != turnFailed {
		t.Fatal("準備中斷必須明確標示", err)
	}
	found := false
	for _, it := range c.Items {
		if it.Kind == "User" && it.Text == st.Task {
			found = true
		}
	}
	if !found || c.proc != nil || c.sess != nil {
		t.Fatal("保留未執行任務，不能重啟後偷偷再開CLI")
	}
}

func TestParallelPreparationFailureNeverStartsBareContextOnRetry(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	account := codexAccountID(h)
	src := &Conv{Meta: ConvMeta{ID: "c1111111111111111", Provider: "Codex", AccountID: account, Permission: "Ask", CustomFolder: true, WorkingDirectory: filepath.Join(t.TempDir(), "missing")}}
	src.init()
	src.addItem("User").Text = "不能遺失的來源知識"
	h.mu.Lock()
	h.convs[src.Meta.ID] = src
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "parallelTask", "conversationId": src.Meta.ID, "text": "保留這個支線需求"})
	ack := tv.wait("已保存支線", func(m map[string]any) bool { return m["type"] == "parallelTaskCreated" })
	id := ack["childConversationId"].(string)
	waitCond(t, h, "支線明確失敗", func() bool {
		c := h.convs[id]
		if c == nil || c.running || contextHandoffActive(c) {
			return false
		}
		st, e := h.readParallelTask(c)
		return e == nil && st.Status == turnFailed && !st.Prepared
	})
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "重試也不能變裸上下文"})
	tv.wait("保留重試輸入", func(m map[string]any) bool {
		return m["type"] == "sendRejected" && m["text"] == "重試也不能變裸上下文"
	})
	if len(codexCalls(t, log, "thread/start")) != 0 || len(codexCalls(t, log, "turn/start")) != 0 {
		t.Fatal("準備未完成不能啟動新CLI")
	}
}
