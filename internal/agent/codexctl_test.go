package agent

import (
	"strings"
	"testing"
)

// 假 Codex 的控制與 MCP 方法（只在假 CLI 的子程序裡用到；狀態是那個程序自己的）
var fakeCtl struct {
	goal         map[string]any
	servers      map[string]string // MCP 伺服器名稱 → 狀態
	loginCounter int
}

func fakeCodexControl(method string, params map[string]any, reply func(map[string]any), replyErr func(string), turn func()) bool {
	switch method {
	case "collaborationMode/list":
		reply(map[string]any{"data": []any{map[string]any{"mode": "default"}, map[string]any{"mode": "plan"}}})
	case "skills/list":
		reply(map[string]any{"data": []any{map[string]any{"cwd": "/w", "errors": []any{map[string]any{"message": "壞掉的技能"}}, "skills": []any{
			map[string]any{"name": "beta", "path": "/s/beta", "description": "乙", "scope": "user", "enabled": true},
			map[string]any{"name": "alpha", "path": "/s/alpha", "description": "甲", "scope": "user", "enabled": true},
			map[string]any{"name": "off", "path": "/s/off", "description": "停用", "scope": "user", "enabled": false},
			map[string]any{"name": "alpha", "path": "/s/alpha", "enabled": true},
		}}}})
	case "thread/goal/get":
		reply(map[string]any{"goal": fakeCtl.goal})
	case "thread/goal/set":
		g := map[string]any{}
		for k, v := range fakeCtl.goal {
			g[k] = v
		}
		for _, k := range []string{"objective", "status", "tokenBudget"} {
			if v, ok := params[k]; ok {
				g[k] = v
			}
		}
		fakeCtl.goal = g
		reply(map[string]any{"goal": g})
	case "thread/goal/clear":
		fakeCtl.goal = nil
		reply(map[string]any{})
	case "thread/settings/update":
		reply(map[string]any{})
	case "review/start", "thread/compact/start":
		reply(map[string]any{"turn": map[string]any{"id": "special", "status": "inProgress", "items": []any{}}})
		turn()
	case "mcpServerStatus/list":
		if params["cursor"] == nil {
			reply(map[string]any{"data": []any{
				map[string]any{"name": "github", "runtimeStatus": map[string]any{"status": "connected"}, "authStatus": "oAuth", "httpOrigin": "https://gh", "tools": map[string]any{"a": 1}},
			}, "nextCursor": "p2"})
		} else {
			state := fakeCtl.servers["notion"]
			if state == "" {
				state = "authenticationRequired"
			}
			reply(map[string]any{"data": []any{map[string]any{"name": "notion", "runtimeStatus": map[string]any{"status": state}, "pluginId": "pl"}}, "nextCursor": nil})
		}
	case "mcpServer/oauth/login":
		if fakeCtl.servers == nil {
			fakeCtl.servers = map[string]string{}
		}
		fakeCtl.servers["notion"] = "connected"
		reply(map[string]any{"authorizationUrl": "https://example.com/codex-auth"})
	case "config/mcpServer/reload":
		reply(map[string]any{})
	default:
		return false
	}
	return true
}

func lastCall(t *testing.T, path, method string) map[string]any {
	t.Helper()
	var got map[string]any
	for _, m := range codexLog(t, path) {
		if m["method"] == method {
			got, _ = m["params"].(map[string]any)
		}
	}
	return got
}

// control：送 codexControl 並等回覆
func (tv *testView) control(id, action string, extra map[string]any) map[string]any {
	tv.t.Helper()
	reqID := "r-" + action + "-" + itoa(len(tv.msgs))
	m := map[string]any{"cmd": "codexControl", "conversationId": id, "requestId": reqID, "action": action}
	for k, v := range extra {
		m[k] = v
	}
	tv.send(m)
	return tv.wait("codexControl "+action, func(m map[string]any) bool { return m["type"] == "codexControl" && m["requestId"] == reqID })
}

func codexHeaderOf(tv *testView, id string) map[string]any {
	hd := tv.lastHeader(id)
	cx, _ := hd["codex"].(map[string]any)
	return cx
}

func TestCodexControlRejectsNonCodex(t *testing.T) {
	_, tv := newTestHub(t)
	id := tv.newDraft() // Claude 的草稿
	r := tv.control(id, "inspect", nil)
	if r["error"] != "請在這台電腦的 Codex 對話操作" {
		t.Fatalf("%v", r)
	}
}

func TestCodexControlBeforeFirstMessage(t *testing.T) {
	_, tv, _ := newCodexTestHub(t)
	id := tv.newCodexDraft()
	for _, a := range []string{"goalSet", "goalPause", "goalClear"} {
		if r := tv.control(id, a, map[string]any{"objective": "x"}); r["error"] != "請先送出第一則訊息，再設定持續目標" {
			t.Fatalf("%s：%v", a, r)
		}
	}
	if r := tv.control(id, "nope", nil); r["error"] != "不支援的 Codex 操作" {
		t.Fatalf("%v", r)
	}
	// 標頭帶 codex 物件與 sessionStarted
	hd := tv.lastHeader(id)
	cx, _ := hd["codex"].(map[string]any)
	if cx == nil || hd["sessionStarted"] != false || cx["goal"] != nil || cx["mode"] != nil || cx["hasPlan"] != false {
		t.Fatalf("header：%v", hd)
	}
}

func TestCodexControlInspectSkillsSpeedMode(t *testing.T) {
	_, tv, log := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)

	r := tv.control(id, "inspect", nil)
	res, _ := r["result"].(map[string]any)
	if r["error"] != nil || res == nil {
		t.Fatalf("inspect：%v", r)
	}
	skills := res["skills"].([]any)
	if len(skills) != 3 || skills[0].(map[string]any)["name"] != "alpha" || skills[2].(map[string]any)["name"] != "off" {
		t.Fatalf("技能依名稱排序、同路徑去重：%v", skills)
	}
	if errs := res["skillErrors"].([]any); len(errs) != 1 || errs[0] != "壞掉的技能" {
		t.Fatalf("skillErrors：%v", errs)
	}
	if len(res["modes"].([]any)) != 2 || res["goal"] != nil || res["goalError"] != nil {
		t.Fatalf("modes/goal：%v", res)
	}

	// 指定技能：停用的不行、超過 12 個不行
	if r := tv.control(id, "skillSelect", map[string]any{"paths": []any{"/s/off"}}); r["error"] != "選取的技能已停用或不在目前工作資料夾的清單中，請重新整理" {
		t.Fatalf("%v", r)
	}
	if r := tv.control(id, "skillSelect", map[string]any{"paths": []any{"/s/nope"}}); r["error"] == nil {
		t.Fatalf("不存在的技能要失敗：%v", r)
	}
	r = tv.control(id, "skillSelect", map[string]any{"paths": []any{"/s/alpha"}})
	if r["error"] != nil {
		t.Fatalf("%v", r)
	}
	// 速度：不在清單的不行（假 CLI 沒有 serviceTiers），default 可以並送到 thread
	if r := tv.control(id, "speed", map[string]any{"serviceTier": "priority"}); r["error"] != "目前模型沒有回報這個速度模式，請重新整理" {
		t.Fatalf("%v", r)
	}
	if r := tv.control(id, "speed", map[string]any{"serviceTier": "default"}); r["error"] != nil {
		t.Fatalf("%v", r)
	}
	if got := lastCall(t, log, "thread/settings/update"); got == nil || got["serviceTier"] != "default" {
		t.Fatalf("thread/settings/update：%v", got)
	}
	// 規劃模式
	if r := tv.control(id, "mode", map[string]any{"mode": "weird"}); r["error"] != "不支援的規劃模式" {
		t.Fatalf("%v", r)
	}
	if r := tv.control(id, "mode", map[string]any{"mode": "plan"}); r["error"] != nil {
		t.Fatalf("%v", r)
	}
	cx := codexHeaderOf(tv, id)
	if cx["mode"] != "plan" || cx["serviceTier"] != "default" || cx["busy"] != false {
		t.Fatalf("header.codex：%v", cx)
	}
	if sel := cx["selectedSkills"].([]any); len(sel) != 1 || sel[0].(map[string]any)["path"] != "/s/alpha" {
		t.Fatalf("selectedSkills：%v", sel)
	}

	// 下一輪的 turn/start 帶規劃模式、速度與技能
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "再來一輪"})
	tv.waitIdle(id)
	ts := lastCall(t, log, "turn/start")
	cm, _ := ts["collaborationMode"].(map[string]any)
	if cm["mode"] != "plan" || cm["settings"].(map[string]any)["model"] != "gpt-a" || ts["serviceTier"] != "default" {
		t.Fatalf("turn/start：%v", ts)
	}
	in := ts["input"].([]any)
	if sk := in[len(in)-1].(map[string]any); sk["type"] != "skill" || sk["name"] != "alpha" || sk["path"] != "/s/alpha" {
		t.Fatalf("技能輸入：%v", in)
	}
}

func TestCodexControlGoalLifecycle(t *testing.T) {
	_, tv, log := newCodexTestHub(t)
	fakeCtl.goal = nil
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)

	if r := tv.control(id, "goalSet", map[string]any{"objective": "   "}); r["error"] != "目標請填 1～4,000 個字" {
		t.Fatalf("%v", r)
	}
	if r := tv.control(id, "goalSet", map[string]any{"objective": "做完", "tokenBudget": -3}); r["error"] != "token 預算必須是正整數；留空表示不設定上限" {
		t.Fatalf("%v", r)
	}
	r := tv.control(id, "goalSet", map[string]any{"objective": "完成匯出", "tokenBudget": 5000})
	if r["error"] != nil {
		t.Fatalf("goalSet：%v", r)
	}
	goal := r["result"].(map[string]any)["goal"].(map[string]any)
	if goal["objective"] != "完成匯出" || goal["status"] != "active" || goal["tokenBudget"] != float64(5000) {
		t.Fatalf("goal：%v", goal)
	}
	// 套用順序：先 thread/settings/update 再 thread/goal/set（設定全部套用後才開始自動執行）
	var order []string
	for _, m := range codexLog(t, log) {
		if me, _ := m["method"].(string); me == "thread/settings/update" || me == "thread/goal/set" {
			order = append(order, me)
		}
	}
	if len(order) != 2 || order[0] != "thread/settings/update" || order[1] != "thread/goal/set" {
		t.Fatalf("順序：%v", order)
	}
	if cx := codexHeaderOf(tv, id); cx["goal"] == nil || cx["goal"].(map[string]any)["objective"] != "完成匯出" {
		t.Fatalf("header.codex.goal：%v", cx)
	}
	// 有進行中的目標：不能切先規劃
	if r := tv.control(id, "mode", map[string]any{"mode": "plan"}); r["error"] != "請先暫停持續目標，再切換成先規劃" {
		t.Fatalf("%v", r)
	}
	// /compact 也不行
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/compact"})
	tv.wait("壓縮被擋", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["kind"] == "Error" && strings.Contains(it["html"].(string), "請先暫停持續目標，再執行審查或手動壓縮")
	})
	// 暫停、繼續、清除
	if r := tv.control(id, "goalPause", nil); r["error"] != nil || r["result"].(map[string]any)["goal"].(map[string]any)["status"] != "paused" {
		t.Fatalf("%v", r)
	}
	if r := tv.control(id, "goalResume", nil); r["error"] != nil || r["result"].(map[string]any)["goal"].(map[string]any)["status"] != "active" {
		t.Fatalf("%v", r)
	}
	if r := tv.control(id, "goalClear", nil); r["error"] != nil {
		t.Fatalf("%v", r)
	}
	if cx := codexHeaderOf(tv, id); cx["goal"] != nil {
		t.Fatalf("清除後 goal 要是 null：%v", cx)
	}
}

func TestCodexSpecialTurns(t *testing.T) {
	_, tv, log := newCodexTestHub(t)
	fakeCtl.goal = nil
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/review commit abcdef1"})
	tv.waitIdle(id)
	rv := lastCall(t, log, "review/start")
	tg, _ := rv["target"].(map[string]any)
	if tg["type"] != "commit" || tg["sha"] != "abcdef1" || rv["delivery"] != "inline" {
		t.Fatalf("review/start：%v", rv)
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/compact"})
	tv.waitIdle(id)
	if lastCall(t, log, "thread/compact/start") == nil {
		t.Fatal("沒有送 thread/compact/start")
	}
	// 特殊指令送出前先把設定套用到 thread
	if lastCall(t, log, "thread/settings/update") == nil {
		t.Fatal("特殊指令前要先套用設定")
	}
	// 沒有送 turn/start 給 /compact：turn/start 的次數只有第一輪的那一次
	n := 0
	for _, m := range codexLog(t, log) {
		if m["method"] == "turn/start" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("turn/start 次數：%d", n)
	}
	// 壞的 commit
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/review commit zzz"})
	tv.wait("壞的 commit", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["kind"] == "Error" && strings.Contains(it["html"].(string), "請提供有效的 commit 雜湊")
	})
}

func TestCodexSpecialTurnRules(t *testing.T) {
	cases := []struct {
		text, method, errPart string
		target                string
	}{
		{"/compact", "thread/compact/start", "", ""},
		{"/review", "review/start", "", "uncommittedChanges"},
		{"/review base main", "review/start", "", "baseBranch"},
		{"/review base -x", "", "有效的比較分支名稱", ""},
		{"/review commit 12345", "", "有效的 commit 雜湊", ""},
		{"/review 請看安全性", "review/start", "", "custom"},
		{"/reviewer", "", "", ""},
		{"你好", "", "", ""},
	}
	for _, c := range cases {
		m, p, ok, err := codexSpecialTurn(c.text, "th")
		if c.errPart != "" {
			if err == nil || !strings.Contains(err.Error(), c.errPart) {
				t.Errorf("%q：錯誤 %v", c.text, err)
			}
			continue
		}
		if err != nil || m != c.method || ok != (c.method != "") {
			t.Errorf("%q → %q %v %v", c.text, m, ok, err)
			continue
		}
		if c.target != "" && p["target"].(map[string]any)["type"] != c.target {
			t.Errorf("%q target：%v", c.text, p["target"])
		}
	}
}

func TestCodexGoalParamsAndTiers(t *testing.T) {
	p, err := codexGoalParams("t", "goalResume", map[string]any{"objective": "不該被帶"})
	if err != nil || p["status"] != "active" || p["objective"] != nil || p["origin"] != "user" {
		t.Fatalf("resume：%v %v", p, err)
	}
	if p, _ := codexGoalParams("t", "goalPause", nil); p["status"] != "paused" {
		t.Fatalf("pause：%v", p)
	}
	if _, err := codexGoalParams("t", "goalSet", map[string]any{"objective": strings.Repeat("字", 4001)}); err == nil {
		t.Fatal("超過 4000 字要失敗")
	}
	if _, err := codexGoalParams("t", "goalSet", map[string]any{"objective": "a", "tokenBudget": 1.5}); err == nil {
		t.Fatal("小數預算要失敗")
	}
	models := map[string]any{"data": []any{
		map[string]any{"model": "a", "isDefault": true, "serviceTiers": []any{map[string]any{"id": "priority", "name": "Fast"}, map[string]any{"id": " "}}},
		map[string]any{"model": "b", "serviceTiers": []any{}},
	}}
	if tiers := codexSpeedTiers(models, ""); len(tiers) != 1 || tiers[0]["id"] != "priority" {
		t.Fatalf("預設模型：%v", tiers)
	}
	if tiers := codexSpeedTiers(models, "b"); len(tiers) != 0 {
		t.Fatalf("指定模型：%v", tiers)
	}
	tiers := codexSpeedTiers(models, "")
	if !codexAllowsTier(tiers, "priority") || !codexAllowsTier(tiers, "default") || !codexAllowsTier(tiers, "") || codexAllowsTier(tiers, "fast") {
		t.Fatal("codexAllowsTier")
	}
}

// Codex 帳戶的 MCP：檢查用的程序走 mcpServerStatus/list（分頁）、授權走 mcpServer/oauth/login
func TestMcpCodexAccount(t *testing.T) {
	h, tv, _ := newCodexTestHub(t)
	fakeCtl.servers = nil
	var opened []string
	old := openMcpAuthURL
	openMcpAuthURL = func(u string) { opened = append(opened, u) }
	t.Cleanup(func() { openMcpAuthURL = old })
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	acc := codexAccountID(h)
	tv.send(map[string]any{"cmd": "mcpCheck"})
	a := tv.waitMcp(acc, func(a map[string]any) bool { return a["servers"] != nil && a["checking"] == false }, "Codex MCP")
	servers := a["servers"].([]any)
	if len(servers) != 2 {
		t.Fatalf("分頁要合併：%v", servers)
	}
	if gh := servers[0].(map[string]any); gh["status"] != "connected" || gh["authStatus"] != "oAuth" || gh["transport"] != "http" || gh["tools"] != float64(1) {
		t.Fatalf("github：%v", gh)
	}
	if n := servers[1].(map[string]any); n["status"] != "needs-auth" || n["source"] != "plugin" {
		t.Fatalf("notion：%v", n)
	}
	tv.send(map[string]any{"cmd": "mcpAction", "accountId": acc, "server": "notion", "action": "authenticate"})
	tv.wait("已授權", func(m map[string]any) bool {
		return m["type"] == "toast" && m["text"] == "MCP 伺服器「notion」已授權"
	})
	if len(opened) != 1 || opened[0] != "https://example.com/codex-auth" {
		t.Fatalf("授權網址：%v", opened)
	}
}
