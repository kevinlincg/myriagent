package agent

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestConversationSyncPolicyHeader(t *testing.T) {
	h, _ := newTestHub(t)
	c := addStored(t, h, tcA, "同步政策")
	h.mu.Lock()
	defer h.mu.Unlock()
	check := func(want string, choices []string, deleted bool) {
		t.Helper()
		data, err := json.Marshal(h.header(c))
		if err != nil {
			t.Fatal(err)
		}
		var hd map[string]json.RawMessage
		if err := json.Unmarshal(data, &hd); err != nil {
			t.Fatal(err)
		}
		raw, exists := hd["conversationSync"]
		if want == "" {
			if exists {
				t.Fatalf("不應顯示同步政策：%s", raw)
			}
			return
		}
		var got struct {
			Policy  string   `json:"policy"`
			Choices []string `json:"choices"`
			Deleted bool     `json:"serverDeleted"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Policy != want || !reflect.DeepEqual(got.Choices, choices) || got.Deleted != deleted {
			t.Fatalf("同步政策：%s", raw)
		}
	}
	check("", nil, false)
	s := &syncer{h: h, root: h.root, cfg: &syncConfig{DeviceID: "dev"}}
	syncers.Store(h, s)
	t.Cleanup(func() { syncers.Delete(h) })
	all := []string{policyFull, policyMetadata, policyLocalOnly}
	for _, provider := range []string{"Claude", "Codex", "Antigravity", "Grok"} {
		c.Meta.Provider = provider
		check(policyFull, all, false)
	}
	p := policyOf(h)
	p.mu.Lock()
	p.loadLocked()
	p.policy[c.Meta.ID] = policyPaused
	p.mu.Unlock()
	check(policyPaused, all, false)
	p.markServerDeleted(c.Meta.ID)
	check(policyLocalOnly, []string{policyLocalOnly}, true)
	c.Meta.IsDraft = true
	check("", nil, false)
	c.Meta.IsDraft = false
	s.cfg = nil
	check("", nil, false)
}

func TestSyncStatusRefreshesPolicyHeader(t *testing.T) {
	h, _ := newTestHub(t)
	c := addStored(t, h, tcA, "配對狀態變更")
	s := &syncer{h: h, root: h.root}
	s.pub.init()
	h.mu.Lock()
	c.dirtyHeader = false
	c.needSave = false
	h.mu.Unlock()
	s.pushStatus()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !c.dirtyHeader {
		t.Fatal("配對狀態變更後沒重送同步政策標頭")
	}
	if c.needSave {
		t.Fatal("配對狀態不應修改對話內容")
	}
}
