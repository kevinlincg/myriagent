package syncproto

import (
	"encoding/json"
	"math"
	"strings"
)

// 版面同步只留網頁已知的鍵，不傳草稿、工作路徑或側欄的電腦篩選。
const FeatureLayout = "lay1"

var LayoutKeys = []string{"panes", "focusedPane", "sidebarCollapsed", "view", "monitor"}

// CleanLayoutWindows 依 C# DeviceLayoutRules 限制視窗、窗格與分頁，再由呼叫端對應分頁 id。
func CleanLayoutWindows(value any, mapID func(string) string) []map[string]any {
	b, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var windows []any
	if json.Unmarshal(b, &windows) != nil || len(windows) == 0 {
		return nil
	}
	budget := 1000
	out := []map[string]any{}
	for i, w := range windows {
		if i == 8 {
			break
		}
		source, ok := w.(map[string]any)
		if !ok {
			return nil
		}
		panes := []any{}
		paneIDs, seen := map[string]bool{}, map[string]bool{}
		rawPanes, _ := source["panes"].([]any)
		for _, raw := range rawPanes {
			if len(panes) == 12 {
				break
			}
			p, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id, _ := p["id"].(string)
			if !layoutPaneID(id) || paneIDs[id] {
				continue
			}
			paneIDs[id] = true
			tabs := []string{}
			rawTabs, _ := p["tabs"].([]any)
			for _, rawTab := range rawTabs {
				if len(tabs) == 300 || budget <= 0 {
					break
				}
				tab, _ := rawTab.(string)
				if tab == "" {
					continue
				}
				mapped := mapID(tab)
				if mapped == "" || seen[mapped] {
					continue
				}
				seen[mapped] = true
				tabs = append(tabs, mapped)
				budget--
			}
			var active any
			a, _ := p["active"].(string)
			a = mapID(a)
			for _, tab := range tabs {
				if tab == a {
					active = a
					break
				}
			}
			pane := map[string]any{"id": id, "tabs": tabs, "active": active}
			if p["tabsSide"] == "left" {
				pane["tabsSide"] = "left"
			}
			if width, ok := p["tabsWidth"].(float64); ok && width > 0 && width <= 4000 && !math.IsNaN(width) && !math.IsInf(width, 0) {
				pane["tabsWidth"] = math.RoundToEven(width)
			}
			panes = append(panes, pane)
		}
		clean := map[string]any{"panes": panes}
		if f, ok := source["focusedPane"].(string); ok && paneIDs[f] {
			clean["focusedPane"] = f
		}
		if b, ok := source["sidebarCollapsed"].(bool); ok {
			clean["sidebarCollapsed"] = b
		}
		if v, ok := source["view"].(string); ok && (v == "chat" || v == "dashboard" || v == "schedules") {
			clean["view"] = v
		}
		if v, ok := source["monitor"].(string); ok && (v == "open" || v == "closed") {
			clean["monitor"] = v
		}
		out = append(out, clean)
	}
	return out
}
func layoutPaneID(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_", r) {
			return false
		}
	}
	return true
}

// MergeLayout 保留這台的側欄篩選等非同步設定。
func MergeLayout(incoming map[string]any, current any) map[string]any {
	out := map[string]any{}
	if b, err := json.Marshal(current); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	for _, key := range LayoutKeys {
		delete(out, key)
		if v, ok := incoming[key]; ok {
			out[key] = v
		}
	}
	return out
}

func ProjectLayoutState(m map[string]any) (map[string]any, bool) {
	rid, ok := m["requestId"].(string)
	if m["requestId"] != nil && (!ok || len(rid) == 0 || len([]rune(rid)) > 64) {
		return nil, false
	}
	var errorText any
	if e := m["error"]; e != nil {
		s, ok := e.(string)
		if !ok || len([]rune(s)) > 300 {
			return nil, false
		}
		errorText = s
	}
	var windows any
	if m["windows"] != nil {
		clean := CleanLayoutWindows(m["windows"], func(id string) string {
			if IsConversationID(id) {
				return id
			}
			return ""
		})
		if clean == nil {
			return nil, false
		}
		windows = clean
	}
	if windows == nil && errorText == nil {
		return nil, false
	}
	var request any
	if rid != "" {
		request = rid
	}
	return map[string]any{"type": "deviceLayoutState", "requestId": request, "windows": windows, "error": errorText}, true
}
