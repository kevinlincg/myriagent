package agent

import (
	"errors"
	"sort"
	"strings"
)

// Codex 對話控制的純規則（C# 的 CodexControlRules）：輸入驗證與協定轉換，只接受介面提供的動作，不讓網頁指定任意 RPC。

// codexControlActions：codexControl 的 action
var codexControlActions = []string{"inspect", "goalSet", "goalPause", "goalResume", "goalClear", "skillSelect", "speed", "mode"}

func codexKnownAction(a string) bool {
	for _, x := range codexControlActions {
		if x == a {
			return true
		}
	}
	return false
}

// CodexSkill 是對話指定的一個技能（存在對話的 meta；下一輪以 skill 輸入帶給 Codex）
type CodexSkill struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// codexCollaborationMode：turn/start 與 thread/settings/update 的 collaborationMode
func codexCollaborationMode(mode, model, effort string) (map[string]any, error) {
	if mode != "plan" && mode != "default" {
		return nil, errors.New("不支援的規劃模式")
	}
	var eff any
	if effort != "" && effort != "default" {
		eff = effort
	}
	return map[string]any{"mode": mode, "settings": map[string]any{"model": model, "reasoning_effort": eff, "developer_instructions": nil}}, nil
}

// codexGoalParams：thread/goal/set 的參數。goalSet 要有 1～4000 字的目標、選填的 token 預算（正整數）
func codexGoalParams(thread, action string, in map[string]any) (map[string]any, error) {
	p := map[string]any{"threadId": thread, "origin": "user", "status": "active"}
	if action == "goalPause" {
		p["status"] = "paused"
	}
	if action == "goalSet" {
		objective := strings.TrimSpace(str(in, "objective"))
		if objective == "" || len([]rune(objective)) > 4000 {
			return nil, errors.New("目標請填 1～4,000 個字")
		}
		p["objective"] = objective
		if b, present := in["tokenBudget"]; present && b != nil {
			var f float64
			ok := true
			switch n := b.(type) {
			case float64:
				f = n
			case int:
				f = float64(n)
			case int64:
				f = float64(n)
			default:
				ok = false
			}
			if !ok || f <= 0 || f != float64(int64(f)) {
				return nil, errors.New("token 預算必須是正整數；留空表示不設定上限")
			}
			p["tokenBudget"] = int64(f)
		}
	}
	return p, nil
}

// codexSkillList：skills/list 的回應 → 技能清單（依路徑去重、依名稱排序）
func codexSkillList(resp map[string]any) []map[string]any {
	seen := map[string]bool{}
	var out []map[string]any
	for _, e := range anyList(resp["data"]) {
		em, _ := e.(map[string]any)
		for _, s := range anyList(em["skills"]) {
			sm, _ := s.(map[string]any)
			name, path := str(sm, "name"), str(sm, "path")
			if strings.TrimSpace(name) == "" || strings.TrimSpace(path) == "" || seen[path] {
				continue
			}
			seen[path] = true
			enabled, _ := sm["enabled"].(bool)
			out = append(out, map[string]any{"name": name, "path": path, "description": sm["description"], "scope": sm["scope"], "enabled": enabled})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out
}

// codexSpeedTiers：目前模型回報的速度模式（只使用 CLI 回報的 id；0.164.0 的 Fast 是 priority，不能照顯示名稱送 fast）
func codexSpeedTiers(models map[string]any, model string) []map[string]any {
	chosen := codexOptionValue(model)
	var row map[string]any
	for _, x := range anyList(models["data"]) {
		m, _ := x.(map[string]any)
		if chosen == "" {
			if d, _ := m["isDefault"].(bool); d {
				row = m
				break
			}
		} else if str(m, "model") == chosen || str(m, "id") == chosen {
			row = m
			break
		}
	}
	out := []map[string]any{}
	for _, t := range anyList(row["serviceTiers"]) {
		tm, _ := t.(map[string]any)
		if strings.TrimSpace(str(tm, "id")) != "" {
			out = append(out, map[string]any{"id": tm["id"], "name": tm["name"], "description": tm["description"]})
		}
	}
	return out
}

// codexAllowsTier：空白與 default 一律允許，其他要在 CLI 回報的清單裡
func codexAllowsTier(tiers []map[string]any, tier string) bool {
	if tier == "" || tier == "default" {
		return true
	}
	for _, t := range tiers {
		if t["id"] == tier {
			return true
		}
	}
	return false
}

// codexSpecialTurn：手動操作（/compact、/review…）經一般送出流程管理執行狀態，但送到 CLI 的是專用 RPC。不是這類回 ok=false
func codexSpecialTurn(text, thread string) (method string, params map[string]any, ok bool, err error) {
	value := strings.TrimSpace(text)
	if value == "/compact" {
		return "thread/compact/start", map[string]any{"threadId": thread}, true, nil
	}
	if value != "/review" && !strings.HasPrefix(value, "/review ") {
		return "", nil, false, nil
	}
	arg := ""
	if len(value) > 7 {
		arg = strings.TrimSpace(value[8:])
	}
	var target map[string]any
	switch {
	case arg == "":
		target = map[string]any{"type": "uncommittedChanges"}
	case strings.HasPrefix(arg, "commit "):
		sha := strings.TrimSpace(arg[7:])
		if len(sha) < 7 || len(sha) > 64 || strings.Trim(sha, "0123456789abcdefABCDEF") != "" {
			return "", nil, false, errors.New("請提供有效的 commit 雜湊（7～64 位十六進位字元）")
		}
		target = map[string]any{"type": "commit", "sha": sha}
	case strings.HasPrefix(arg, "base "):
		branch := strings.TrimSpace(arg[5:])
		bad := branch == "" || len(branch) > 250 || strings.HasPrefix(branch, "-")
		for _, r := range branch {
			bad = bad || r < 0x20 || r == 0x7f
		}
		if bad {
			return "", nil, false, errors.New("請提供有效的比較分支名稱")
		}
		target = map[string]any{"type": "baseBranch", "branch": branch}
	default:
		target = map[string]any{"type": "custom", "instructions": arg}
	}
	return "review/start", map[string]any{"threadId": thread, "delivery": "inline", "target": target}, true, nil
}

// codexGoalActive：thread/goal/updated 的 goal 還在進行（status active；paused、blocked、usageLimited、budgetLimited、complete 都不會再自己開下一輪）
func codexGoalActive(goal any) bool {
	g, _ := goal.(map[string]any)
	return str(g, "status") == "active"
}
