package agent

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// Go 目前只有主視窗：匯出一個版面；套用多視窗來源時只取主視窗。
// 先請網頁回報未送出的字，再用 init 重建工作區，避免依賴 Swift 的視窗重載。
type layoutBackup struct {
	At     int64 `json:"at"`
	Source any   `json:"source"`
	Layout any   `json:"layout"`
}
type layoutState struct {
	request  string
	waiting  map[*View]bool
	incoming map[string]any
	source   any
	notice   string
	timer    *time.Timer
	drafts   map[string]string
	hold     map[*View]time.Time
	kept     []string
}

var layoutStates sync.Map // *Hub → *layoutState；內容由 h.mu 保護
func layoutOf(h *Hub) *layoutState {
	st, _ := layoutStates.LoadOrStore(h, &layoutState{drafts: map[string]string{}, hold: map[*View]time.Time{}})
	return st.(*layoutState)
}
func cloneLayout(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}
func (h *Hub) layoutDraft(c *Conv) any {
	if text := layoutOf(h).drafts[c.Meta.ID]; text != "" {
		delete(layoutOf(h).drafts, c.Meta.ID)
		return text
	}
	return nil
}
func (h *Hub) layoutWireID(id string) string {
	c := h.convs[id]
	if c == nil || c.Meta.IsDraft || c.Meta.Ephemeral {
		return ""
	}
	s := syncerOf(h)
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return ""
	}
	return syncproto.ServerConversationID(s.cfg.DeviceID, id)
}
func init() {
	registerRemoteExec("deviceLayout", nil, func(r *syncRemote, cid string, cmd map[string]any, v *View) (string, string) {
		h := r.s.h
		h.mu.Lock()
		defer h.mu.Unlock()
		windows := syncproto.CleanLayoutWindows([]any{orLayout(h.settings.Layout)}, h.layoutWireID)
		h.sendTo(v, map[string]any{"type": "deviceLayoutState", "requestId": cmd["requestId"], "windows": windows, "error": nil})
		return "", ""
	})
	registerCommand("layoutApply", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if v.mode != "main" {
			return
		}
		ids := map[string]string{}
		for id := range h.convs {
			if wire := h.layoutWireID(id); wire != "" {
				ids[wire] = id
			}
		}
		windows := syncproto.CleanLayoutWindows(msg["windows"], func(id string) string { return ids[id] })
		if windows == nil {
			h.toastLevel(v, "收到的排版格式不對，沒有套用", "error")
			return
		}
		source := truncateRunes(strings.TrimSpace(str(msg, "source")), 100)
		if source == "" {
			source = "其他電腦"
		}
		h.beginLayout(v, windows[0], source, "已套用「"+source+"」的主視窗排版；看不到的分頁已略過")
	})
	registerCommand("layoutRestore", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if v.mode != "main" {
			return
		}
		backup := h.settings.LayoutBackup
		if backup == nil {
			h.toastLevel(v, "沒有可以回復的排版", "error")
			return
		}
		windows := syncproto.CleanLayoutWindows([]any{orLayout(backup.Layout)}, func(id string) string {
			if c := h.convs[id]; c != nil && !c.Meta.IsDraft && !c.Meta.Ephemeral {
				return id
			}
			return ""
		})
		if windows == nil {
			h.toastLevel(v, "備份的排版讀不懂，沒有回復", "error")
			return
		}
		h.beginLayout(v, windows[0], nil, "已回復上一個主視窗排版")
	})
	registerCommand("layoutReady", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		st := layoutOf(h)
		if token, ok := st.hold[v]; ok && str(msg, "requestId") == token.Format(time.RFC3339Nano) {
			delete(st.hold, v)
		}
	})
	registerCommand("draftSnapshot", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		st := layoutOf(h)
		if st.request == "" || str(msg, "requestId") != st.request || !st.waiting[v] {
			return
		}
		entries, ok := msg["drafts"].([]any)
		if !ok || len(entries) > 1000 {
			return
		}
		for id := range v.open {
			delete(st.drafts, id)
		}
		for _, raw := range entries {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id, text := str(entry, "conversationId"), str(entry, "text")
			if v.open[id] && h.convs[id] != nil && len(text) <= 1<<20 {
				st.drafts[id] = text
			}
		}
		delete(st.waiting, v)
		if len(st.waiting) == 0 {
			h.finishLayout()
		}
	})
	registerCommandInterceptor(func(h *Hub, v *View, msg map[string]any) bool {
		st := layoutOf(h)
		switch str(msg, "cmd") {
		case "layout":
			if st.request != "" || time.Now().Before(st.hold[v]) {
				return true
			}
		case "ready":
			delete(st.hold, v)
		case "send":
			delete(st.drafts, str(msg, "conversationId"))
		}
		return false
	})
	registerInitField("layoutBackup", func(h *Hub, v *View) any {
		if v.mode != "main" || h.settings.LayoutBackup == nil {
			return nil
		}
		b := h.settings.LayoutBackup
		return map[string]any{"at": b.At, "source": b.Source}
	})
	registerInitField("restoredDrafts", func(h *Hub, v *View) any {
		if v.mode != "main" {
			return []string{}
		}
		return h.layoutKeptDrafts()
	})
	registerAfterInit(func(h *Hub, v *View) {
		if v.mode != "main" {
			return
		}
		for _, id := range h.layoutKeptDrafts() {
			c := h.convs[id]
			h.sendConversationWithDraft(v, c, nil, layoutOf(h).drafts[id])
		}
	})
	registerShutdownHook(func(h *Hub) {
		if st, ok := layoutStates.LoadAndDelete(h); ok {
			if timer := st.(*layoutState).timer; timer != nil {
				timer.Stop()
			}
		}
	})
}
func orLayout(v any) any {
	if v == nil {
		return map[string]any{}
	}
	return v
}
func (h *Hub) beginLayout(v *View, incoming map[string]any, source any, notice string) {
	st := layoutOf(h)
	if st.request != "" {
		h.toastLevel(v, "正在套用排版，請稍候", "error")
		return
	}
	st.request = newID("layout-")
	st.incoming = incoming
	st.source = source
	st.notice = notice
	st.waiting = map[*View]bool{}
	for view := range h.views {
		if view.ready && view.mode == "main" && !view.closed {
			st.waiting[view] = true
			h.sendTo(view, map[string]any{"type": "draftSnapshotRequest", "requestId": st.request})
		}
	}
	request := st.request
	st.timer = time.AfterFunc(3*time.Second, func() { h.expireLayout(request) })
	if len(st.waiting) == 0 {
		h.finishLayout()
	}
}
func (h *Hub) finishLayout() {
	st := layoutOf(h)
	if st.request == "" {
		return
	}
	st.timer.Stop()
	h.settings.LayoutBackup = &layoutBackup{At: time.Now().UnixMilli(), Source: st.source, Layout: cloneLayout(h.settings.Layout)}
	h.settings.Layout = syncproto.MergeLayout(st.incoming, h.settings.Layout)
	h.saveSettings()
	st.kept = nil
	for id, c := range h.convs {
		if c.Meta.IsDraft && (strings.TrimSpace(st.drafts[id]) != "" || c.att != nil && len(c.att.pending) > 0) {
			st.kept = append(st.kept, id)
		}
	}
	sort.Strings(st.kept)
	st.request = ""
	for v := range h.views {
		if v.ready && v.mode == "main" && !v.closed {
			v.open = map[string]bool{}
			v.visible = map[string]bool{}
			st.hold[v] = time.Now().Add(30 * time.Second)
			m := h.initMsg(v, "")
			m["layoutSyncRequest"] = st.hold[v].Format(time.RFC3339Nano)
			h.sendTo(v, m)

			for _, f := range afterInitHooks {
				f(h, v)
			}
			h.toastLevel(v, st.notice, "success")
		}
	}
}

// 已排進執行佇列的舊計時器不能結束下一次套用。
func (h *Hub) expireLayout(request string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if value, ok := layoutStates.Load(h); ok && value.(*layoutState).request == request {
		h.finishLayout()
		h.kick()
	}
}

func (h *Hub) layoutKeptDrafts() []string {
	ids := []string{}
	for _, id := range layoutOf(h).kept {
		if c := h.convs[id]; c != nil && c.Meta.IsDraft {
			ids = append(ids, id)
		}
	}
	return ids
}
