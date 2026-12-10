package agent

import (
	"encoding/json"
	"testing"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func layoutOne(tabs ...string) []any {
	a := []any{}
	for _, id := range tabs {
		a = append(a, id)
	}
	return []any{map[string]any{"panes": []any{map[string]any{"id": "p2", "tabs": a, "active": tabs[0]}}, "focusedPane": "p2", "view": "chat"}}
}
func TestLayoutApplySnapshotRestoreAndStalePage(t *testing.T) {
	h, tv := newTestHub(t)
	c := addStored(t, h, tcA, "原有對話")
	d := tv.newDraft()
	tv.send(map[string]any{"cmd": "open", "conversationId": c.Meta.ID})
	s := &syncer{h: h, root: h.root, cfg: &syncConfig{DeviceID: syncproto.NewDeviceID()}}
	syncers.Store(h, s)
	t.Cleanup(func() { syncers.Delete(h) })
	h.mu.Lock()
	h.settings.Layout = map[string]any{"panes": []any{map[string]any{"id": "old", "tabs": []string{c.Meta.ID}}}, "historyDevice": "local"}
	wire := h.layoutWireID(c.Meta.ID)
	h.mu.Unlock()
	mark := tv.mark()
	tv.send(map[string]any{"cmd": "layoutApply", "source": "另一台", "windows": layoutOne(wire)})
	request := tv.waitAfter(mark, "要求草稿", func(m map[string]any) bool { return m["type"] == "draftSnapshotRequest" })
	// 舊頁面的 layout 不能把正在套用的版面蓋掉。
	tv.send(map[string]any{"cmd": "layout", "layout": map[string]any{"view": "dashboard"}})
	tv.send(map[string]any{"cmd": "draftSnapshot", "requestId": request["requestId"], "drafts": []any{map[string]any{"conversationId": c.Meta.ID, "text": "正式對話未送出的字"}, map[string]any{"conversationId": d, "text": "草稿未送出的字"}}})
	init := tv.waitAfter(mark, "新排版", func(m map[string]any) bool { return m["type"] == "init" && m["layoutSyncRequest"] != nil })
	layout := init["layout"].(map[string]any)
	if layout["focusedPane"] != "p2" || layout["historyDevice"] != "local" {
		t.Fatal(layout)
	}
	drafts := init["restoredDrafts"].([]any)
	if len(drafts) != 1 || drafts[0] != d {
		t.Fatal("草稿沒有保住", drafts)
	}
	restoredDraft := tv.waitAfter(mark, "草稿內容", func(m map[string]any) bool {
		return m["type"] == "conversation" && m["conversationId"] == d && m["draft"] == "草稿未送出的字"
	})
	if restoredDraft["composer"] == nil {
		t.Fatal("草稿缺輸入區")
	}

	h.mu.Lock()
	if h.conversationMsg(c, nil)["draft"] != "正式對話未送出的字" {
		t.Fatal("正式對話的字沒保住")
	}
	if h.conversationMsg(c, nil)["draft"] != nil {
		t.Fatal("已送給輸入框的字不應再次復活")
	}

	backup := syncproto.MergeLayout(syncproto.CleanLayoutWindows([]any{h.settings.LayoutBackup.Layout}, func(id string) string { return id })[0], h.settings.LayoutBackup.Layout)
	h.mu.Unlock()
	// 套用後、網頁確認重建之前，遲到的舊版面仍不可寫入。
	tv.send(map[string]any{"cmd": "layout", "layout": map[string]any{"view": "dashboard"}})
	h.mu.Lock()
	if h.settings.Layout.(map[string]any)["focusedPane"] != "p2" {
		t.Fatal("舊版面蓋掉新設定")
	}
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "layoutReady", "requestId": init["layoutSyncRequest"]})
	mark = tv.mark()
	tv.send(map[string]any{"cmd": "layoutRestore"})
	req := tv.waitAfter(mark, "回復前草稿", func(m map[string]any) bool { return m["type"] == "draftSnapshotRequest" })
	tv.send(map[string]any{"cmd": "draftSnapshot", "requestId": req["requestId"], "drafts": []any{map[string]any{"conversationId": d, "text": "草稿未送出的字"}}})
	restored := tv.waitAfter(mark, "回復", func(m map[string]any) bool { return m["type"] == "init" && m["layoutSyncRequest"] != nil })
	if restored["layout"].(map[string]any)["historyDevice"] != "local" {
		t.Fatal(restored)
	}
	oldJSON, _ := json.Marshal(backup)
	newJSON, _ := json.Marshal(restored["layout"])
	if string(oldJSON) != string(newJSON) {
		t.Fatalf("回復結果 %s，要 %s", newJSON, oldJSON)
	}
	h.mu.Lock()
	if h.settings.LayoutBackup.Source != nil {
		t.Fatal("回復的備份來源應是 null")
	}
	h.mu.Unlock()
}

// 一般 ready（重連）也要補回保留草稿的內容，已送出的草稿不再列入。
func TestLayoutKeptDraftReconnect(t *testing.T) {
	h, tv := newTestHub(t)
	d := tv.newDraft()
	h.mu.Lock()
	layoutOf(h).kept = []string{d}
	layoutOf(h).drafts[d] = "保住的文字"
	h.mu.Unlock()
	mark := tv.mark()
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.waitAfter(mark, "重連草稿內容", func(m map[string]any) bool {
		return m["type"] == "conversation" && m["conversationId"] == d && m["draft"] == "保住的文字"
	})
	h.mu.Lock()
	h.convs[d].Meta.IsDraft = false
	ids := h.layoutKeptDrafts()
	h.mu.Unlock()
	if len(ids) != 0 {
		t.Fatal("已送出的草稿不應繼續當還原草稿", ids)
	}
}

func TestLayoutRemoteEndToEnd(t *testing.T) {
	r := peerSetup(t)
	r.l.SetPeerControl(true)
	r.hB.mu.Lock()
	r.hB.settings.Layout = layoutOne(r.convB, "不存在")[0]
	r.hB.mu.Unlock()
	result, _ := r.peer(map[string]any{"cmd": "deviceLayout", "deviceId": r.devB, "requestId": "lay-1"})
	if result["code"] != "policy" {
		t.Fatal("Off 應拒絕", result)
	}
	r.setPolicy(r.tvB, "Control")
	mark := r.tvA.mark()
	result, _ = r.peer(map[string]any{"cmd": "deviceLayout", "deviceId": r.devB, "requestId": "lay-2"})
	if result["state"] != "done" {
		t.Fatal(result)
	}
	state := r.tvA.waitAfter(mark, "遠端排版", func(m map[string]any) bool { return m["type"] == "deviceLayoutState" && m["requestId"] == "lay-2" })
	windows := state["windows"].([]any)
	tabs := windows[0].(map[string]any)["panes"].([]any)[0].(map[string]any)["tabs"].([]any)
	if len(tabs) != 1 || tabs[0] != r.serverB {
		t.Fatal("匯出應只留正式對話的線上 id", tabs)
	}
}
func TestLayoutSnapshotTimeout(t *testing.T) {
	h, tv := newTestHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	mark := tv.mark()
	tv.send(map[string]any{"cmd": "layoutApply", "windows": layoutOne("unavailable")})
	tv.waitAfter(mark, "要求草稿", func(m map[string]any) bool { return m["type"] == "draftSnapshotRequest" })
	tv.waitAfter(mark, "逾時後套用", func(m map[string]any) bool { return m["type"] == "init" && m["layoutSyncRequest"] != nil })
	h.mu.Lock()
	defer h.mu.Unlock()
	if layoutOf(h).request != "" {
		t.Fatal("逾時後仍卡住")
	}
}

func TestLayoutOldTimeoutCannotFinishNewApply(t *testing.T) {
	h, tv := newTestHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	h.mu.Lock()
	h.beginLayout(tv.v, map[string]any{"panes": []any{}}, "A", "A")
	first := layoutOf(h).request
	h.finishLayout()
	h.beginLayout(tv.v, map[string]any{"panes": []any{}}, "B", "B")
	second := layoutOf(h).request
	h.mu.Unlock()
	h.expireLayout(first)
	h.mu.Lock()
	defer h.mu.Unlock()
	if first == second || layoutOf(h).request != second {
		t.Fatal("舊計時器結束了新的套用")
	}
	h.finishLayout()
}
