package agent

import (
	"fmt"
	"testing"
)

func TestQuickChatPruneProtectsPendingInputAndQuotaWait(t *testing.T) {
	h, tv := newTestHub(t)
	h.mu.Lock()
	for i := 0; i < 15; i++ {
		c := &Conv{Meta: ConvMeta{ID: fmt.Sprintf("protected-%02d", i), UpdatedAt: int64(i)}}
		c.Meta.Ephemeral = true
		c.init()
		h.convs[c.Meta.ID] = c
	}
	h.rememberComposerDraft(h.convs["protected-00"], &composerDraftView{text: "還沒送出的字"})
	h.convs["protected-01"].attState().pending = []*attachment{{ID: "pending"}}
	h.convs["protected-02"].Meta.QuotaWait = &QuotaWait{AccountID: "a", Until: nowMs() + 10000}
	h.convs["protected-03"].queue = []QueuedMessage{{ID: "queued", Text: "下一個工作"}}
	h.convs["protected-04"].attState().importing = 1
	h.pruneQuickChats()
	count := len(h.quickChatHistory())
	h.sendQuickChatHistory(tv.v)
	h.mu.Unlock()
	if count != 15 {
		t.Fatal("不能清掉尚未處理的文字、附件、佇列與額度等待")
	}
	m := tv.wait("保護的舊對話也列出", func(m map[string]any) bool { return m["type"] == "quickChatHistory" })
	rows := m["items"].([]any)
	if len(rows) != 15 {
		t.Fatal("舊對話受到保護也必須找得到", len(rows))
	}
	flags := map[string]string{"protected-00": "draft", "protected-01": "draft", "protected-02": "quotaWait", "protected-03": "queued", "protected-04": "draft"}
	for _, raw := range rows {
		row := raw.(map[string]any)
		if flag := flags[row["id"].(string)]; flag != "" && (row["protected"] != true || row[flag] != true) {
			t.Fatal("保護原因不完整", row)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := 0; i < 5; i++ {
		c := h.convs[fmt.Sprintf("protected-%02d", i)]
		c.composerDraft = nil
		c.att = nil
		c.queue = nil
		c.Meta.QuotaWait = nil
	}
	h.pruneQuickChats()
	if len(h.quickChatHistory()) != 10 {
		t.Fatal("待處理內容清掉後仍應正常修剪")
	}
}

func TestQuickChatPendingDraftSurvivesRestartPruning(t *testing.T) {
	h, tv := newTestHub(t)
	h.mu.Lock()
	for i := 0; i < 11; i++ {
		c := &Conv{Meta: ConvMeta{ID: fmt.Sprintf("restart-%02d", i), UpdatedAt: int64(i)}}
		c.Meta.Ephemeral = true
		c.init()
		h.convs[c.Meta.ID] = c
		c.save(h)
	}
	oldest := h.convs["restart-00"]
	h.composerDraftCommand(tv.v, oldest.Meta.ID, "重開後也不能清掉")
	oldest.save(h)
	h.mu.Unlock()
	next := reviewReloadDrafts(t, h)
	if next.convs[oldest.Meta.ID] == nil || len(next.quickChatHistory()) != 11 {
		t.Fatal("啟動修剪不能先刪掉有草稿的舊對話")
	}
}
