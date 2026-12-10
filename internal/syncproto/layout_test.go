package syncproto

import (
	"fmt"
	"testing"
)

func TestLayoutCleanAndMerge(t *testing.T) {
	input := []any{map[string]any{"panes": []any{
		map[string]any{"id": "p1", "tabs": []any{"a", "a", "missing", "b"}, "active": "missing", "tabsWidth": 225.5, "tabsSide": "left", "secret": "hidden"},
		map[string]any{"id": "p1", "tabs": []any{"b"}},
		map[string]any{"id": "bad!", "tabs": []any{"b"}},
	}, "focusedPane": "p1", "view": "chat", "monitor": "open", "sidebarCollapsed": true, "historyDevice": "private"}}
	out := CleanLayoutWindows(input, func(id string) string {
		if id == "a" || id == "b" {
			return "mapped-" + id
		}
		return ""
	})
	if len(out) != 1 {
		t.Fatal(out)
	}
	panes := out[0]["panes"].([]any)
	p := panes[0].(map[string]any)
	if len(panes) != 1 || len(p["tabs"].([]string)) != 2 || p["active"] != nil || p["tabsWidth"] != 226.0 || p["secret"] != nil || out[0]["historyDevice"] != nil {
		t.Fatalf("清理失敗：%+v", out)
	}
	merged := MergeLayout(out[0], map[string]any{"historyDevice": "local", "monitor": "closed", "unknown": true})
	if merged["historyDevice"] != "local" || merged["monitor"] != "open" || merged["unknown"] != true {
		t.Fatal(merged)
	}
	delete(out[0], "monitor")
	if _, ok := MergeLayout(out[0], merged)["monitor"]; ok {
		t.Fatal("來源沒有 monitor 時應恢復預設")
	}
	if CleanLayoutWindows([]any{1}, func(s string) string { return s }) != nil || CleanLayoutWindows(nil, func(s string) string { return s }) != nil {
		t.Fatal("形狀錯誤仍收")
	}
}
func TestLayoutLimitsAndProjection(t *testing.T) {
	windows := []any{}
	for w := 0; w < 10; w++ {
		panes := []any{}
		for p := 0; p < 14; p++ {
			tabs := []any{}
			for n := 0; n < 310; n++ {
				tabs = append(tabs, fmt.Sprintf("w%dp%dn%d", w, p, n))
			}
			panes = append(panes, map[string]any{"id": fmt.Sprintf("p%d", p), "tabs": tabs})
		}
		windows = append(windows, map[string]any{"panes": panes})
	}
	clean := CleanLayoutWindows(windows, func(s string) string { return s })
	total := 0
	if len(clean) != 8 {
		t.Fatal("視窗上限", len(clean))
	}
	for _, w := range clean {
		panes := w["panes"].([]any)
		if len(panes) > 12 {
			t.Fatal("窗格上限")
		}
		for _, p := range panes {
			n := len(p.(map[string]any)["tabs"].([]string))
			if n > 300 {
				t.Fatal("單窗格分頁上限")
			}
			total += n
		}
	}
	if total != 1000 {
		t.Fatal("全部分頁上限", total)
	}
	id := ServerConversationID(NewDeviceID(), "abc")
	got, ok := ProjectLayoutState(map[string]any{"requestId": "lay-3", "windows": []any{map[string]any{"panes": []any{map[string]any{"id": "p1", "tabs": []any{id, "secret"}, "active": id}}}}, "secret": "hidden"})
	if !ok || got["secret"] != nil {
		t.Fatal(got)
	}
	tabs := got["windows"].([]map[string]any)[0]["panes"].([]any)[0].(map[string]any)["tabs"].([]string)
	if len(tabs) != 1 || tabs[0] != id {
		t.Fatal(tabs)
	}
	for _, bad := range []map[string]any{{}, {"requestId": 4, "error": "x"}, {"windows": []any{4}}, {"error": false}} {
		if _, ok := ProjectLayoutState(bad); ok {
			t.Fatal("不合格結果被接受", bad)
		}
	}
	if EvaluateTier(map[string]any{"cmd": "deviceLayout"}, TierFacts{}, false).Level != 1 {
		t.Fatal("版面只讀指令應是層級 1")
	}
}
