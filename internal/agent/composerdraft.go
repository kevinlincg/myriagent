package agent

import (
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// 輸入框的草稿（web-protocol 的 composerDraft、composerDrafts；sync-protocol 14.17 的 draft1；C# AgentHub.ComposerDrafts.cs、ComposerDraftRules）：
// 在某台電腦或手機打到一半沒送出的字，其他電腦與桌面版也要看得到。網頁打字停下來一會兒送 composerDraft，中樞記下、轉給這台的其他視窗，
// 可以同步的對話再交給同步引擎；伺服器送來的轉給這台的每個視窗。誰蓋過誰由網頁決定（draftsyncrules.js）。
// 中樞記每個對話最後一份，另存於本機側存檔；重開 app 先還原本機，再照原有規則合併伺服器版本。
// 依賴：Go 版的同步引擎還沒做 draft1（對 Hub 送 composerDraft、收 composerDrafts）。這裡提供兩個接縫：
//   - composerDraftSink：這台的對話有新草稿時呼叫（同步引擎掛上去）；
//   - applyComposerDrafts：伺服器送來的草稿交進來（同步引擎呼叫）。

const (
	composerDraftMaxChars = 16_000 // 一則草稿的上限：超過的不同步，輸入框照樣保留
)

// composerDraftView：一個對話的草稿。rev 是伺服器給的（越大越新），這台打的是 0；from 是打字的那一邊（電腦名稱或「網頁版」），null＝這台的另一個視窗
type composerDraftView struct {
	convID string
	text   string
	rev    int64
	at     int64
	from   *string
}

// composerDraftSink：同步引擎掛上來；nil＝不同步。呼叫時持有 h.mu，不能等 I/O
var composerDraftSink func(h *Hub, convID, text string)

// composerDraftSyncable：能不能送上伺服器：疑似權杖的不送（打進輸入框的密碼或金鑰不離開這台；清掉一律可以）。
// 權杖偵測（DLP，C# CredentialLeakRules）還沒移植：同步引擎掛上去時一併給
var composerDraftSyncable = func(text string) bool { return true }

// composerDrafts：每個中樞記得的草稿（對話 id → 最後一份）；只在持有 h.mu 時存取內層的 map
var composerDrafts sync.Map // *Hub → map[string]*composerDraftView

func (h *Hub) draftsOf() map[string]*composerDraftView {
	m, _ := composerDrafts.LoadOrStore(h, map[string]*composerDraftView{})
	return m.(map[string]*composerDraftView)
}

func init() {
	registerCommand("composerDraft", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		text, ok := msg["text"].(string)
		if !ok {
			return
		}
		h.composerDraftCommand(v, str(msg, "conversationId"), text)
	})
	// init 之後把記得的草稿整份送給那個視窗（排在 init 訊息之後：要等 handle 放掉 h.mu）
	registerInitField("composerDraftsAfterInit", func(h *Hub, v *View) any {
		if len(h.draftsOf()) > 0 {
			go func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				if drafts := h.sortedDrafts(); len(drafts) > 0 && !v.closed {
					h.sendTo(v, composerDraftsMessage(drafts, true))
				}
				h.kick()
			}()
		}
		return nil
	})
	registerShutdownHook(func(h *Hub) { composerDrafts.Delete(h) })
}

func (h *Hub) sortedDrafts() []*composerDraftView {
	var list []*composerDraftView
	for _, d := range h.draftsOf() {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].rev < list[j].rev || list[i].rev == list[j].rev && list[i].convID < list[j].convID
	})
	return list
}

func composerDraftsMessage(drafts []*composerDraftView, full bool) map[string]any {
	list := []map[string]any{}
	for _, d := range drafts {
		var from any
		if d.from != nil {
			from = *d.from
		}
		list = append(list, map[string]any{"conversationId": d.convID, "text": d.text, "rev": d.rev, "at": d.at, "from": from})
	}
	return map[string]any{"type": "composerDrafts", "full": full, "drafts": list}
}

// postComposerDrafts 送給這台的每個視窗（except 除外）
func (h *Hub) postComposerDrafts(drafts []*composerDraftView, except *View) {
	for v := range h.views {
		if v != except && v.ready {
			h.sendTo(v, composerDraftsMessage(drafts, false))
		}
	}
}

// composerDraftCommand：網頁的 composerDraft：對話不在這台（或是還沒建立的草稿對話）、文字太長一律略過
func (h *Hub) composerDraftCommand(v *View, convID, text string) {
	if convID == "" || utf8.RuneCountInString(text) > composerDraftMaxChars {
		return
	}
	c := h.convs[convID]
	if c == nil || c.Meta.IsDraft {
		return
	}
	empty := strings.TrimSpace(text) == ""
	drafts := h.draftsOf()
	known := drafts[convID]
	if empty {
		if known == nil {
			return
		}
	} else if known != nil && known.text == text {
		return
	}
	d := &composerDraftView{convID: convID, rev: 0, at: nowMs()}
	if empty {
		delete(drafts, convID)
	} else {
		d.text = text
		drafts[convID] = d
	}
	if empty {
		h.rememberComposerDraft(c, nil)
	} else {
		h.rememberComposerDraft(c, d)
	}
	h.postComposerDrafts([]*composerDraftView{d}, v)
	if composerDraftSink != nil && !c.Meta.Ephemeral && (empty || composerDraftSyncable(text)) {
		composerDraftSink(h, convID, d.text)
	}
}

// applyComposerDrafts：伺服器送來的草稿（同步引擎呼叫；持有 h.mu）：比這台記得的舊的不要；這台還沒送成功的（pending）不蓋掉；
// 整份的（full）沒列出的、伺服器來的那幾則當成已經清掉。變了的轉給每個視窗
func (h *Hub) applyComposerDrafts(in []*composerDraftView, full bool, pending map[string]bool) {
	drafts := h.draftsOf()
	var changed []*composerDraftView
	seen := map[string]bool{}
	for _, d := range in {
		seen[d.convID] = true
		if pending[d.convID] {
			continue
		}
		known := drafts[d.convID]
		if known != nil && known.rev > d.rev {
			continue
		}
		if strings.TrimSpace(d.text) == "" {
			if known == nil {
				continue
			}
			delete(drafts, d.convID)
			changed = append(changed, &composerDraftView{convID: d.convID, rev: d.rev, at: d.at, from: d.from})
			continue
		}
		if known != nil && known.rev == d.rev && known.text == d.text {
			continue
		}
		drafts[d.convID] = d
		changed = append(changed, d)
	}
	if full {
		for id, k := range drafts {
			if k.rev > 0 && !seen[id] && !pending[id] {
				delete(drafts, id)
				changed = append(changed, &composerDraftView{convID: id, rev: k.rev, at: k.at, from: k.from})
			}
		}
	}
	if len(changed) > 0 {
		sort.Slice(changed, func(i, j int) bool { return changed[i].convID < changed[j].convID })
		for _, d := range changed {
			if strings.TrimSpace(d.text) == "" {
				h.rememberComposerDraft(h.convs[d.convID], nil)
			} else {
				h.rememberComposerDraft(h.convs[d.convID], d)
			}
		}
		h.postComposerDrafts(changed, nil)
	}
}
