package agent

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 對話的同步政策（docs/web-protocol.md 的 syncSetConversationPolicy；C# 的 ConversationPolicyCommandRules）：
// full（全部同步，沒設過就是這個）、metadata（只送標題與狀態、不送項目）、localOnly（什麼都不送，連標題都不送）。
// 存在 <資料根>/sync/policies.json（對話 id → 政策），經 registerPublishFilter 在上傳端執行。
// paused 只由權杖 DLP 設定，不能以指令設（有人存了也照 metadata 處理）。
// 已上傳過的對話改成 localOnly 等於從伺服器刪除：先在對話資料夾寫 sync-server-deleted.json 旁檔，之後只能 localOnly。
// 有這個旁檔的對話有效政策一律是 localOnly（回收區還原的對話也是）。

const (
	policyFull      = "full"
	policyMetadata  = "metadata"
	policyLocalOnly = "localOnly"
	policyPaused    = "paused"

	policyServerDeletedText = "這個對話已從伺服器刪除，不能再同步；要同步請開新對話"
)

type policyStore struct {
	mu      sync.Mutex
	root    string
	loaded  bool
	policy  map[string]string
	deleted map[string]bool // 旁檔存在與否的快取（旁檔只由本檔案寫，快取不會過期）
}

var policyStores sync.Map // *Hub → *policyStore

func policyOf(h *Hub) *policyStore {
	if v, ok := policyStores.Load(h); ok {
		return v.(*policyStore)
	}
	v, _ := policyStores.LoadOrStore(h, &policyStore{root: h.root, policy: map[string]string{}, deleted: map[string]bool{}})
	return v.(*policyStore)
}

func (p *policyStore) file() string { return filepath.Join(syncDir(p.root), "policies.json") }

func (p *policyStore) loadLocked() {
	if p.loaded {
		return
	}
	p.loaded = true
	var m map[string]string
	if b, err := os.ReadFile(p.file()); err == nil && json.Unmarshal(b, &m) == nil {
		for k, v := range m {
			p.policy[k] = v
		}
	}
}

func (p *policyStore) saveLocked() {
	if len(p.policy) == 0 {
		_ = os.Remove(p.file())
		return
	}
	writeJSON(p.file(), p.policy)
}

func (p *policyStore) sidecar(id string) string {
	return filepath.Join(p.root, "conversations", id, serverDeletedFile)
}

// serverDeletedLocked：這個對話有伺服器已刪除旁檔（資料夾讀不到也算有：fail-closed，寧可不送）
func (p *policyStore) serverDeletedLocked(id string) bool {
	if d, ok := p.deleted[id]; ok {
		return d
	}
	_, err := os.Stat(p.sidecar(id))
	d := err == nil || !os.IsNotExist(err)
	p.deleted[id] = d
	return d
}

func (p *policyStore) markServerDeleted(id string) {
	p.mu.Lock()
	p.deleted[id] = true
	p.mu.Unlock()
}

// effective 這個對話目前的有效政策（含旁檔）
func (p *policyStore) effective(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadLocked()
	if p.serverDeletedLocked(id) {
		return policyLocalOnly
	}
	if v := p.policy[id]; v != "" {
		return v
	}
	return policyFull
}

func (p *policyStore) forget(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadLocked()
	if _, ok := p.policy[id]; ok {
		delete(p.policy, id)
		p.saveLocked()
	}
	delete(p.deleted, id)
}

// policyCheck：指令收不收（同 ConversationPolicyCommandRules.Check 的順序：草稿 → 值 → 伺服器刪除）。回 ok 與原因
func policyCheck(requested string, isDraft, serverDeleted bool) (ok bool, reason string) {
	switch {
	case isDraft:
		return false, "草稿不設同步政策"
	case requested == policyPaused:
		return false, "paused 只由權杖 DLP 設定，不能以指令設定"
	case requested != policyFull && requested != policyMetadata && requested != policyLocalOnly:
		return false, "不認得的同步政策"
	case serverDeleted && requested != policyLocalOnly:
		return false, policyServerDeletedText
	}
	return true, ""
}

func init() {
	registerPublishFilter(func(h *Hub, c *Conv) (send, metaOnly bool) {
		switch policyOf(h).effective(c.Meta.ID) {
		case policyLocalOnly:
			return false, false
		case policyMetadata, policyPaused:
			return true, true
		}
		return true, false
	})
	registerCommand("syncSetConversationPolicy", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		id, ok1 := msg["conversationId"].(string)
		want, ok2 := msg["policy"].(string)
		if !ok1 || !ok2 || c == nil || c.Meta.IsDraft {
			return // 不是字串、草稿、找不到的對話：略過（沒有回覆）
		}
		h.setConversationPolicy(v, c, id, want)
	})
}

// setConversationPolicy（持有 h.mu）：套用政策並讓上傳端重送；已上傳過的對話改成 localOnly 等於從伺服器刪除
func (h *Hub) setConversationPolicy(v *View, c *Conv, id, want string) {
	p := policyOf(h)
	p.mu.Lock()
	p.loadLocked()
	deleted := p.serverDeletedLocked(id)
	ok, reason := policyCheck(want, c.Meta.IsDraft, deleted)
	if !ok {
		p.mu.Unlock()
		if deleted && (want == policyFull || want == policyMetadata) {
			h.toastLevel(v, reason, "error")
		} else {
			log.Printf("syncSetConversationPolicy：%s", reason)
		}
		return
	}
	before := policyFull
	if cur := p.policy[id]; cur != "" {
		before = cur
	}
	if want == policyLocalOnly && before != policyLocalOnly && h.syncPublished(id) {
		// 已經上傳過：先寫旁檔（之後不能再改回同步），再讓清單把它拿掉
		if ensureServerDeleted(h.convDir(id), time.Now().UnixMilli()) {
			p.deleted[id] = true
		}
	}
	if want == policyFull {
		delete(p.policy, id)
	} else {
		p.policy[id] = want
	}
	p.saveLocked()
	p.mu.Unlock()
	// 放寬（metadata → full）時項目從沒送過：全部標成待送，標頭也重送
	if before == policyMetadata && want == policyFull {
		for _, it := range c.Items {
			c.touch(it)
		}
	}
	c.changed()
	if s := syncerOf(h); s != nil {
		s.pub.markState()
	}
}

// syncPublished：這個對話已經上傳過（上傳端的清單裡有）
func (h *Hub) syncPublished(id string) bool {
	s := syncerOf(h)
	if s == nil {
		return false
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	return s.pub.published[id]
}

// conversationSyncView 讓已配對的本機正式對話顯示同步政策選單（持有 h.mu）。
// 四種代理都能同步，選項只在伺服器已刪除時限為 localOnly。
func (h *Hub) conversationSyncView(c *Conv) any {
	if c.Meta.IsDraft {
		return nil
	}
	s := syncerOf(h)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	paired := s.cfg != nil
	s.mu.Unlock()
	if !paired {
		return nil
	}
	p := policyOf(h)
	p.mu.Lock()
	deleted := p.serverDeletedLocked(c.Meta.ID)
	p.mu.Unlock()
	choices := []string{policyFull, policyMetadata, policyLocalOnly}
	if deleted {
		choices = []string{policyLocalOnly}
	}
	return map[string]any{"policy": p.effective(c.Meta.ID), "choices": choices, "serverDeleted": deleted}
}

// refreshSyncPolicyHeaders 只更新畫面，不把配對狀態當成對話內容變更發布。
func (h *Hub) refreshSyncPolicyHeaders() {
	for _, c := range h.convs {
		if !c.Meta.IsDraft {
			c.dirtyHeader = true
		}
	}
}
