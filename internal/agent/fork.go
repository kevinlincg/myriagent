package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// 延伸成新對話（C# AgentHub.Fork.cs、ConversationForkRules；web-protocol 的 forkConversation）：複製這個對話的項目與附件，
// 開一個由新的代理接手的對話，之後兩邊各自進行。Claude 以原對話逐字稿當下的副本（新對話資料夾的 fork-source）分支：
// 新對話第一次啟動 --resume <副本> --fork-session --session-id <新的 sid>，新的代理帶著完整的前文；找不到逐字稿時第一則訊息附前文節錄。

const (
	forkSourceFolder    = "fork-source"
	forkMaxRecapChars   = 30_000
	forkRecapIntro      = "（系統說明：這是從另一個對話延伸出來的新對話，你是接手的新代理，看不到原對話的工具結果；以下是先前對話的節錄，供你了解前情；請直接回應最後這則新訊息。）\n"
	forkInterruptedTool = "（延伸時這個工具還在原對話執行：在這個延伸的對話裡算已中斷，結果要看原對話）"
	forkStaleCard       = "延伸時這張卡還在原對話等回應：在這個延伸的對話裡不能回應（原對話照常可以）"
)

var forkSuffix = regexp.MustCompile(`（延伸(?: (\d+))?）$`)

// forkTitle：原標題加「（延伸）」；已經是延伸出來的改成下一個編號
func forkTitle(src string) string {
	t := strings.TrimSpace(src)
	if t == "" {
		t = "新對話"
	}
	m := forkSuffix.FindStringSubmatchIndex(t)
	if m == nil {
		return t + "（延伸）"
	}
	n := 1
	if m[2] >= 0 {
		n, _ = strconv.Atoi(t[m[2]:m[3]])
	}
	return t[:m[0]] + fmt.Sprintf("（延伸 %d）", n+1)
}

func forkNotice(sourceTitle string, native, running bool) string {
	t := strings.TrimSpace(sourceTitle)
	if t == "" {
		t = "原對話"
	}
	if r := []rune(t); len(r) > 40 {
		t = string(r[:40]) + "…"
	}
	s := "從「" + t + "」延伸出來的新對話：上面是複製過來的內容，接下來由新的代理接手，和原對話各自進行。"
	if native {
		s += "新的代理帶著原對話的完整紀錄（含工具結果）。"
	} else {
		s += "新的代理看不到先前的工具結果：送出第一則訊息時會附上前文節錄。"
	}
	if running {
		s += "延伸時原對話還在執行，進行中的部分在這裡算已中斷。"
	}
	return s
}

// forkHistoryRecap（AgentHubRules.BuildHistoryRecap）：最後一次 /clear 之後的使用者訊息與代理回覆，從新到舊收到上限
func forkHistoryRecap(items []*Item, maxChars int, intro string) string {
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
		}
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > 2000 {
			line = string(r[:2000]) + "…（略）"
		}
		n := len([]rune(line))
		if total+n > maxChars {
			break
		}
		lines = append(lines, line)
		total += n
	}
	if len(lines) == 0 {
		return ""
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return intro + strings.Join(lines, "\n\n") + "\n（節錄結束）\n\n"
}

func rebasePath(p, from, to string) string {
	if p == "" || from == "" {
		return p
	}
	from = strings.TrimRight(from, "/")
	if len(p) > len(from) && strings.HasPrefix(p, from) && p[len(from)] == '/' {
		return strings.TrimRight(to, "/") + p[len(from):]
	}
	return p
}

// copyForkItems：每一項都是新的實例與新的 id；還沒結束的收尾、等回應的卡片失效，附件路徑改到新對話的資料夾。CliUUID 保留（分支保留每則的 uuid，照樣能回溯）
func copyForkItems(src []*Item, fromAtt, toAtt string) []*Item {
	var out []*Item
	for _, o := range src {
		if o.Status == "Running" && (o.Kind == "Assistant" || o.Kind == "Thinking") && strings.TrimSpace(o.Text) == "" {
			continue
		}
		b, _ := json.Marshal(o)
		var it Item
		_ = json.Unmarshal(b, &it)
		it.RequestID = ""
		if it.Kind != "Plan" {
			switch it.Status {
			case "Running":
				if it.Kind == "Tool" || it.Kind == "Assistant" {
					it.Status = "Cancelled"
				} else {
					it.Status = "Done"
				}
				if it.Kind == "Tool" {
					if it.Output == "" {
						it.Output = forkInterruptedTool
					} else {
						it.Output = strings.TrimRight(it.Output, " \n") + "\n" + forkInterruptedTool
					}
				}
			case "Waiting":
				it.Status = "Cancelled"
				if it.Kind == "Approval" || it.Kind == "Question" || it.Kind == "PlanApproval" {
					it.Output = forkStaleCard
				}
			}
		}
		for i := range it.Attachments {
			a := &it.Attachments[i]
			a.Path = rebasePath(a.Path, fromAtt, toAtt)
			for k, p := range a.ModelImages {
				a.ModelImages[k] = rebasePath(p, fromAtt, toAtt)
			}
			finishAttachmentView(a)
		}
		out = append(out, &it)
	}
	return out
}

// copyForkTree 整份複製資料夾（個別檔案複製不了就略過）
func copyForkTree(from, to string) {
	_ = filepath.Walk(from, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		rel, _ := filepath.Rel(from, p)
		target := filepath.Join(to, rel)
		if fi.IsDir() {
			_ = os.MkdirAll(target, 0o755)
			return nil
		}
		_ = copyFile(p, target)
		return nil
	})
}

// snapshotTranscript：逐字稿照位元組複製，截到最後一個換行（執行中時 CLI 可能正寫到一半）；沒有完整的一行回空字串
func snapshotTranscript(src, dst string) string {
	in, err := os.Open(src)
	if err != nil {
		return ""
	}
	defer in.Close()
	b, err := io.ReadAll(in)
	if err != nil {
		return ""
	}
	i := bytes.LastIndexByte(b, '\n')
	if i < 0 {
		return ""
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return ""
	}
	if os.WriteFile(dst, b[:i+1], 0o600) != nil {
		return ""
	}
	return dst
}

func init() {
	registerCommand("forkConversation", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c == nil {
			return
		}
		if c.Meta.IsDraft {
			h.toast(v, "還沒送出過訊息的對話沒有內容可以延伸")
			return
		}
		if c.x.forking {
			h.toast(v, "正在延伸這個對話")
			return
		}
		paneID := msg["paneId"]
		forkID := newID("c")
		fromAtt, toAtt := h.attachmentDir(c.Meta.ID), h.attachmentDir(forkID)
		// 在這裡取快照：背景複製檔案期間原對話照常進行，之後的內容不會跑進來
		items := copyForkItems(c.Items, fromAtt, toAtt)
		running := c.running
		transcript := ""
		if c.Meta.Provider == "Claude" {
			transcript = h.transcriptOf(c)
			if transcript == "" && c.Meta.ForkSource != "" {
				transcript = c.Meta.ForkSource // 原對話自己是還沒分支的延伸對話
			}
		}
		meta := c.Meta
		wd := c.workDir(h)
		c.x.forking = true
		srcID := c.Meta.ID
		go func() {
			copyForkTree(fromAtt, toAtt)
			snapshot := ""
			if transcript != "" {
				snapshot = snapshotTranscript(transcript, filepath.Join(h.convDir(forkID), forkSourceFolder, filepath.Base(transcript)))
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			defer h.kick()
			if src := h.convs[srcID]; src != nil {
				src.x.forking = false
			}
			native := snapshot != ""
			now := nowMs()
			f := &Conv{Meta: ConvMeta{
				ID: forkID, AccountID: meta.AccountID, Provider: meta.Provider, Title: forkTitle(meta.Title),
				Model: meta.Model, Effort: meta.Effort, Permission: meta.Permission, Agent: meta.Agent, OutputStyle: meta.OutputStyle,
				// 同一個工作資料夾（原對話用自己的工作區時也指到那裡）：代理先前寫的檔案、逐字稿裡的路徑都在那裡
				WorkingDirectory: wd, CustomFolder: true, CreatedAt: now, UpdatedAt: now,
			}}
			f.init()
			if native {
				f.Meta.SessionID, f.Meta.SessionStarted, f.Meta.ForkSource, f.Meta.ResumeAt = newUUID(), true, snapshot, meta.ResumeAt
			} else {
				f.Meta.HistoryRecap = forkHistoryRecap(items, forkMaxRecapChars, forkRecapIntro)
			}
			for _, it := range items {
				f.Meta.Seq++
				it.ID, it.Seq = fmt.Sprintf("i%d", f.Meta.Seq), f.Meta.Seq
				f.Items = append(f.Items, it)
			}
			f.notice(h, "fork", forkNotice(meta.Title, native, running))
			h.convs[forkID] = f
			f.save(h)
			f.dirtyItems = map[string]bool{}
			if !v.closed {
				v.open[forkID] = true
				h.sendTo(v, h.conversationMsg(f, paneID))
				h.sendTo(v, map[string]any{"type": "focusConversation", "conversationId": forkID})
				h.sendTo(v, map[string]any{"type": "toast", "text": "已延伸成新的對話：在這裡交代新的代理接下來要做的事", "level": "success"})
			}
			h.pushConversations()
		}()
	})
}
