package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reviewReloadDrafts(t *testing.T, h *Hub) *Hub {
	t.Helper()
	next := &Hub{root: h.root, convs: map[string]*Conv{}}
	next.loadConversations()
	t.Cleanup(func() { composerDrafts.Delete(next) })
	return next
}

func TestComposerDraftSurvivesShutdownForLocalConversations(t *testing.T) {
	for _, ephemeral := range []bool{false, true} {
		t.Run(map[bool]string{false: "一般對話", true: "臨時對話"}[ephemeral], func(t *testing.T) {
			h, tv := newTestHub(t)
			id := tv.newDraft()
			h.mu.Lock()
			c := h.convs[id]
			c.Meta.IsDraft = false
			c.Meta.Ephemeral = ephemeral
			c.save(h)
			h.composerDraftCommand(tv.v, id, "還沒寫完\n第二行📝")
			if c.needSave {
				t.Fatal("打字不應觸發整份對話重寫")
			}
			h.mu.Unlock()
			h.shutdown() // shutdown 先清同步快取，也必須保留本機最後一份字。
			next := reviewReloadDrafts(t, h)
			if d := next.draftsOf()[id]; d == nil || d.text != "還沒寫完\n第二行📝" {
				t.Fatal("重開後遺失草稿", d)
			}
			path := filepath.Join(h.convDir(id), composerDraftFile)
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("本機草稿必須使用私有檔案權限")
			}
			list := composerDraftsMessage(next.sortedDrafts(), true)["drafts"].([]map[string]any)
			if len(list) != 1 || list[0]["text"] != "還沒寫完\n第二行📝" {
				t.Fatal("重連視窗拿不到還原的草稿", list)
			}
		})
	}
}

func TestComposerDraftClearAndRemoteUpdateStayDurable(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	c.Meta.IsDraft = false
	c.save(h)
	h.composerDraftCommand(tv.v, id, "準備送出的字")
	c.saveComposerDraft(h)
	h.composerDraftCommand(tv.v, id, "")
	c.saveComposerDraft(h)
	if _, err := os.Stat(filepath.Join(h.convDir(id), composerDraftFile)); !os.IsNotExist(err) {
		t.Fatal("清掉的字不能在重開後復活")
	}
	from := "另一台"
	h.applyComposerDrafts([]*composerDraftView{{convID: id, text: "別處的新草稿", rev: 9, at: 10, from: &from}}, false, nil)
	c.saveComposerDraft(h)
	next := reviewReloadDrafts(t, h)
	if d := next.draftsOf()[id]; d == nil || d.rev != 9 || d.from == nil || *d.from != from {
		t.Fatal("沒有保留同步版本與來源", d)
	}
	h.applyComposerDrafts(nil, true, nil)
	c.saveComposerDraft(h)
	if len(reviewReloadDrafts(t, h).draftsOf()) != 0 {
		t.Fatal("伺服器清除的草稿不能復活")
	}
}

func TestComposerDraftPersistenceSkipsInvalidAndUncreated(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	h.composerDraftCommand(tv.v, id, "未建立的對話")
	c.save(h)
	if _, err := os.Stat(filepath.Join(h.convDir(id), composerDraftFile)); !os.IsNotExist(err) {
		t.Fatal("未建立的草稿仍沿用關閉即丟棄規則")
	}
	c.Meta.IsDraft = false
	c.save(h)
	for _, raw := range []string{"{", `{"text":"  "}`, `{"text":"x","rev":-1}`, `{"text":"` + strings.Repeat("字", composerDraftMaxChars+1) + `"}`, strings.Repeat("x", composerDraftMaxBytes+1)} {
		if err := os.WriteFile(filepath.Join(h.convDir(id), composerDraftFile), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if len(reviewReloadDrafts(t, h).draftsOf()) != 0 {
			t.Fatal("不能載入損毀或超限草稿")
		}
	}
}

func TestComposerDraftDeleteRemovesRememberedText(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.convs[id]
	c.Meta.IsDraft = false
	h.composerDraftCommand(tv.v, id, "不再需要的字")
	c.save(h)
	h.deleteConversation(c)
	if h.draftsOf()[id] != nil {
		t.Fatal("刪掉對話後不能把舊字再傳給新視窗")
	}
}

func TestComposerDraftAutosaveDoesNotRewriteConversation(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	c := h.convs[id]
	c.Meta.IsDraft = false
	c.save(h)
	c.dirtyHeader, c.dirtyComp, c.dirtyList = false, false, false
	c.dirtyItems = map[string]bool{}
	itemsPath := filepath.Join(h.convDir(id), "items.json")
	before, err := os.Stat(itemsPath)
	if err != nil {
		h.mu.Unlock()
		t.Fatal(err)
	}
	h.composerDraftCommand(tv.v, id, "只更新這段輸入框文字")
	h.mu.Unlock()
	waitFor(t, "自動保存輸入框文字", func() bool {
		data, err := os.ReadFile(filepath.Join(h.convDir(id), composerDraftFile))
		return err == nil && strings.Contains(string(data), "只更新這段輸入框文字")
	})
	after, err := os.Stat(itemsPath)
	if err != nil || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("單純打字不應重寫整份對話紀錄")
	}
}
