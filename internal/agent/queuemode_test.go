package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func TestSendModeQueueThenExplicitClaudeSteer(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := startToolTurn(t, h, tv)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "下一輪再做", "sendMode": "queue"})
	opsWait(t, "明確排隊", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.convs[id].queue) == 1 })
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "這輪先改方向", "sendMode": "steer"})
	opsWait(t, "有佇列時仍可明確引導", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		c := h.convs[id]
		return c.steered != nil && c.steered.text == "這輪先改方向" && len(c.queue) == 1 && c.queue[0].Text == "下一輪再做"
	})
}

func TestSendModeHeaderAdvertisesChoiceIndependentlyOfSteer(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, provider := range []string{"Claude", "Codex", "Antigravity", "Grok"} {
		c := &Conv{Meta: ConvMeta{ID: "c1111111111111111", Provider: provider}}
		data, err := json.Marshal(h.header(c))
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatal(err)
		}
		if wire["explicitSendModes"] != true {
			t.Fatalf("%s 未告知網頁或遠端可選送出方式：%s", provider, data)
		}
		wantSteer := provider == "Claude" || provider == "Codex"
		if wire["steer"] != wantSteer {
			t.Fatalf("%s 的選擇能力不能冒充代理引導能力：%s", provider, data)
		}
	}
}

func TestSendModeSteerRejectsWithoutTakingAttachments(t *testing.T) {
	h, tv, _ := newOpsHub(t)
	id := startToolTurn(t, h, tv)
	a := &attachment{ID: "file-one", FileName: "one.txt", Kind: attKindDocument}
	h.mu.Lock()
	h.convs[id].attState().pending = []*attachment{a}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "附件引導", "sendMode": "steer"})
	tv.wait("附件引導被拒", func(m map[string]any) bool { return m["type"] == "sendRejected" && m["text"] == "附件引導" })
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	if len(c.att.pending) != 1 || c.att.pending[0] != a || len(c.queue) != 0 || c.steered != nil {
		t.Fatal("拒絕引導不能取走附件或偷偷排隊")
	}
}

func TestSendModeSteerRejectsIdleAndUnsupported(t *testing.T) {
	h, tv := newTestHub(t)
	c := &Conv{Meta: ConvMeta{ID: "c1111111111111111", Provider: "Other"}}
	h.mu.Lock()
	h.convs[c.Meta.ID] = c
	h.mu.Unlock()
	for _, running := range []bool{false, true} {
		h.mu.Lock()
		c.running = running
		h.mu.Unlock()
		tv.send(map[string]any{"cmd": "send", "conversationId": c.Meta.ID, "text": "不要另開一輪", "sendMode": "steer"})
		tv.wait("拒絕不適用引導", func(m map[string]any) bool { return m["type"] == "sendRejected" })
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(c.queue) != 0 || len(c.Items) != 0 {
		t.Fatal("拒絕引導不能另開一輪或排隊")
	}
	c.running = false
}

func TestEditQueuedPreservesIdentityAttachmentsAndRejectsStale(t *testing.T) {
	h, tv := newTestHub(t)
	a := &attachment{ID: "one", Kind: attKindDocument}
	c := &Conv{Meta: ConvMeta{ID: "c1111111111111111"}, queue: []QueuedMessage{{ID: "first", Text: "原文", atts: []*attachment{a}, display: "舊語音展示"}, {ID: "second", Text: "第二則"}}}
	h.mu.Lock()
	h.convs[c.Meta.ID] = c
	h.mu.Unlock()
	edit := func(id, text string) map[string]any {
		requestID := newID("edit")
		tv.send(map[string]any{"cmd": "editQueued", "conversationId": c.Meta.ID, "id": id, "text": text, "requestId": requestID})
		return tv.wait("編輯回覆", func(m map[string]any) bool { return m["type"] == "editQueuedResult" && m["requestId"] == requestID })
	}
	if r := edit("first", "修改後"); r["ok"] != true {
		t.Fatal(r)
	}
	h.mu.Lock()
	q := c.queue[0]
	wire := queueWire(c.queue)
	h.mu.Unlock()
	if q.ID != "first" || q.Text != "修改後" || q.display != "" || len(q.atts) != 1 || q.atts[0] != a || wire[0].EditText == nil || *wire[0].EditText != "修改後" || wire[0].AttachmentCount != 1 {
		t.Fatalf("修改破壞內容或附件：%+v", q)
	}
	if r := edit("first", ""); r["ok"] != true {
		t.Fatal("只有附件仍可保存", r)
	}
	if r := edit("second", ""); r["ok"] != false {
		t.Fatal("無附件空內容不能保存", r)
	}
	if r := edit("gone", "未存草稿"); r["ok"] != false || !strings.Contains(str(r, "error"), "已不在佇列") {
		t.Fatal(r)
	}
	if r := edit("second", strings.Repeat("字", syncproto.MaxRemoteText+1)); r["ok"] != false {
		t.Fatal("過長編輯應拒絕")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(c.queue) != 2 || c.queue[1].Text != "第二則" {
		t.Fatal("拒絕編輯不應改動佇列")
	}
}

func TestCodexExplicitSteerUsesExpectedTurn(t *testing.T) {
	h, tv, path := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "慢慢執行"})
	opsWait(t, "Codex 輪次已開始", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		p := codexOf(h.convs[id])
		return p != nil && p.turnID != ""
	})
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "之後做", "sendMode": "queue"})
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "改看這個方向", "sendMode": "steer"})
	opsWait(t, "Codex 已接受引導", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		c := h.convs[id]
		for _, it := range c.Items {
			if it.Kind == "User" && it.Text == "改看這個方向" {
				return len(c.queue) == 1
			}
		}
		return false
	})
	found := false
	for _, m := range codexLog(t, path) {
		if m["method"] == "turn/steer" {
			p := m["params"].(map[string]any)
			found = str(p, "expectedTurnId") == "turn-1" && str(p, "threadId") != ""
		}
	}
	if !found {
		t.Fatal("未使用原輪次 turn/steer")
	}
	h.mu.Lock()
	p := codexOf(h.convs[id])
	active := p.turnID
	p.turnID = "已結束的輪次"
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "過期引導", "sendMode": "steer"})
	tv.wait("Codex 拒絕過期引導", func(m map[string]any) bool { return m["type"] == "sendRejected" && m["text"] == "過期引導" })
	h.mu.Lock()
	c := h.convs[id]
	if len(c.queue) != 1 {
		t.Error("拒絕引導不能偷偷排隊")
	}
	for _, it := range c.Items {
		if it.Kind == "User" && it.Text == "過期引導" {
			t.Error("拒絕引導不能當成接受")
		}
	}
	p.turnID = active
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	tv.waitIdle(id)
}

func TestEditQueuedRemotePolicyUsesAgentInputTier(t *testing.T) {
	f := newRemoteFixture(t)
	f.h.mu.Lock()
	f.h.convs[f.id].Meta.Permission = "FullAccess"
	f.h.convs[f.id].queue = []QueuedMessage{{ID: "queued", Text: "原文"}}
	f.h.mu.Unlock()
	cmd := map[string]any{"cmd": "editQueued", "conversationId": f.conv, "id": "queued", "text": "新指令", "requestId": "edit-request"}
	d := f.envelope(f.hub, syncproto.NewULID(time.Now()), cmd, nil)
	if res, _ := f.s.rem.execute(f.conn, d); res.Code != syncproto.CodePolicy {
		t.Fatalf("FullAccess 編輯不得降為 tier1：%+v", res)
	}
	f.h.mu.Lock()
	unchanged := f.h.convs[f.id].queue[0].Text == "原文"
	f.h.mu.Unlock()
	if !unchanged {
		t.Fatal("政策拒絕仍變更排隊內容")
	}
	f.s.mu.Lock()
	f.s.cfg.Local.AllowRemoteFullAccess = true
	f.s.mu.Unlock()
	d = f.envelope(f.hub, syncproto.NewULID(time.Now()), cmd, nil)
	res, out := f.s.rem.execute(f.conn, d)
	if res.State != "done" || res.Tier == nil || *res.Tier != 2 {
		t.Fatalf("允許後應以tier2執行：%+v", res)
	}
	found := false
	for _, raw := range out {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["type"] == "editQueuedResult" && m["ok"] == true && m["requestId"] == "edit-request" {
			found = true
		}
	}
	if !found {
		t.Fatalf("遠端缺編輯ACK：%s", out)
	}
}
