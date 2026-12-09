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
	case "thread/list":
		// 匯入清單：一筆正常、一筆子代理（有 parentThreadId，不列）、一筆 id 不是 UUID（不列）
		reply(map[string]any{"data": []any{
			map[string]any{"id": histPaginated, "historyMode": "paginated", "name": "歷史對話\n第二行", "cwd": "/w", "updatedAt": 1700000100},
			map[string]any{"id": histChild, "historyMode": "paginated", "parentThreadId": histPaginated, "updatedAt": 1700000200},
			map[string]any{"id": "not-a-uuid", "historyMode": "paginated", "updatedAt": 1700000300},
		}, "nextCursor": nil})
	case "thread/read":
		id, _ := params["threadId"].(string)
		switch id {
		case histPaginated:
			reply(map[string]any{"thread": map[string]any{"id": id, "historyMode": "paginated", "name": "歷史對話\n第二行", "createdAt": 1700000000, "updatedAt": 1700000100, "cwd": "/w"}})
		case histLegacy:
			th := map[string]any{"id": id, "preview": "舊格式", "createdAt": 1700000000}
			if params["includeTurns"] == true {
				th["turns"] = []any{histTurn("t1", 1700000001), histTurn("t2", 1700000002), histTurn("t3", 1700000003)}
			}
			reply(map[string]any{"thread": th})
		default:
			reply(map[string]any{"thread": map[string]any{"id": "other"}})
		}
	case "thread/turns/list":
		if params["cursor"] == nil {
			reply(map[string]any{"data": []any{histTurn("t2", 1700000002)}, "nextCursor": "c2"})
		} else {
			reply(map[string]any{"data": []any{histTurn("t1", 1700000001)}, "nextCursor": nil})
		}
	case "thread/items/list":
		if params["turnId"] != "t1" && params["turnId"] != nil {
			replyErr("沒有這個回合")
			break
		}
		var rows []any
		for _, it := range histTurn("t1", 0)["items"].([]any) {
			rows = append(rows, map[string]any{"item": it})
		}
		if params["turnId"] == nil { // 匯入：整份對話（兩個回合）
			for _, it := range histTurn("t2", 0)["items"].([]any)[:2] {
				rows = append(rows, map[string]any{"item": it})
			}
		}
		reply(map[string]any{"data": rows, "nextCursor": nil})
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

const (
	histPaginated = "11111111-1111-4111-8111-11111111aaaa"
	histLegacy    = "22222222-2222-4222-8222-22222222bbbb"
	histChild     = "33333333-3333-4333-8333-33333333cccc"
)

func histTurn(id string, started int) map[string]any {
	return map[string]any{"id": id, "startedAt": started, "status": "completed", "items": []any{
		map[string]any{"type": "userMessage", "content": []any{
			map[string]any{"type": "text", "text": "<environment_context>cwd</environment_context>"},
			map[string]any{"type": "text", "text": "問題 " + id + "\n多行"},
			map[string]any{"type": "localImage", "path": "/x.png"},
		}},
		map[string]any{"type": "agentMessage", "text": "回答 " + id},
		map[string]any{"type": "agentMessage", "text": "  "},
		map[string]any{"type": "commandExecution", "command": "/bin/zsh -lc 'ls'", "commandActions": []any{map[string]any{"command": "ls"}}, "aggregatedOutput": "a\n", "status": "completed"},
		map[string]any{"type": "collabAgentToolCall", "prompt": "去查", "receiverThreadIds": []any{histChild, "not-a-uuid"}},
		map[string]any{"type": "mysteryThing", "status": "failed"},
	}}
}

// codexThreadHub：已經送過一則訊息（不再是草稿）的 Codex 對話，開著
func codexThreadHub(t *testing.T) (*Hub, *testView, string) {
	h, tv, _ := newCodexTestHub(t)
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)
	return h, tv, id
}

func (tv *testView) threadPage(id, thread, turn, cursor string) map[string]any {
	tv.t.Helper()
	reqID := "p-" + itoa(len(tv.msgs))
	m := map[string]any{"cmd": "openCodexThread", "conversationId": id, "threadId": thread, "requestId": reqID}
	if turn != "" {
		m["turnId"] = turn
	}
	if cursor != "" {
		m["cursor"] = cursor
	}
	tv.send(m)
	return tv.wait("codexThreadPage", func(m map[string]any) bool { return m["type"] == "codexThreadPage" && m["requestId"] == reqID })
}

func TestOpenCodexThreadPaginated(t *testing.T) {
	_, tv, id := codexThreadHub(t)
	r := tv.threadPage(id, histPaginated, "", "")
	page, _ := r["page"].(map[string]any)
	if r["error"] != nil || page == nil || page["title"] != "歷史對話" || page["nextCursor"] != "c2" {
		t.Fatalf("回合清單：%v", r)
	}
	row := page["rows"].([]any)[0].(map[string]any)
	// 回合標題取使用者訊息的第一行（環境說明不算）
	if row["id"] != "t2" || row["title"] != "問題 t2" || row["status"] != "completed" || row["time"] != float64(1700000002) {
		t.Fatalf("回合：%v", row)
	}
	r = tv.threadPage(id, histPaginated, "", "c2")
	if p := r["page"].(map[string]any); p["nextCursor"] != nil || p["rows"].([]any)[0].(map[string]any)["id"] != "t1" {
		t.Fatalf("第二頁：%v", r)
	}
	// 一個回合的項目
	r = tv.threadPage(id, histPaginated, "t1", "")
	rows := r["page"].(map[string]any)["rows"].([]any)
	if len(rows) != 5 { // 空白的 agentMessage 略過
		t.Fatalf("項目數：%d %v", len(rows), rows)
	}
	u := rows[0].(map[string]any)
	if u["kind"] != "User" || u["text"] != "問題 t1\n多行\n〔圖片〕" {
		t.Fatalf("使用者：%v", u)
	}
	if a := rows[1].(map[string]any); a["kind"] != "Assistant" || a["text"] != "回答 t1" {
		t.Fatalf("代理：%v", a)
	}
	cmd := rows[2].(map[string]any)
	if cmd["kind"] != "Tool" || cmd["title"] != "ls" || cmd["detail"] != "/bin/zsh -lc 'ls'" || cmd["output"] != "a\n" || cmd["status"] != "Done" {
		t.Fatalf("指令：%v", cmd)
	}
	if sub := rows[3].(map[string]any); sub["title"] != "子代理工作" || sub["detail"] != "去查\ncodex://threads/"+histChild {
		t.Fatalf("子代理：%v", sub)
	}
	if m := rows[4].(map[string]any); m["title"] != "歷史項目（mysteryThing）" || m["status"] != "Failed" {
		t.Fatalf("不認得的：%v", m)
	}
}

func TestOpenCodexThreadLegacyPaging(t *testing.T) {
	_, tv, id := codexThreadHub(t)
	r := tv.threadPage(id, histLegacy, "", "")
	page := r["page"].(map[string]any)
	if page["title"] != "舊格式" || len(page["rows"].([]any)) != 3 || page["rows"].([]any)[0].(map[string]any)["id"] != "t3" {
		t.Fatalf("舊格式回合清單（新的在前）：%v", r)
	}
	// 位置游標不合法
	if r := tv.threadPage(id, histLegacy, "", "abc"); r["error"] != "歷史分頁位置無效" {
		t.Fatalf("%v", r)
	}
	r = tv.threadPage(id, histLegacy, "t2", "")
	if rows := r["page"].(map[string]any)["rows"].([]any); len(rows) != 5 {
		t.Fatalf("舊格式的回合項目：%v", r)
	}
}

func TestOpenCodexThreadRejections(t *testing.T) {
	_, tv, id := codexThreadHub(t)
	if r := tv.threadPage(id, "not-a-uuid", "", ""); r["error"] != "Codex 對話連結無效" {
		t.Fatalf("%v", r)
	}
	if r := tv.threadPage(id, histChild, "", ""); r["error"] != "找不到這個帳戶的對話" {
		t.Fatalf("%v", r)
	}
	if r := tv.threadPage(id, histPaginated, strings.Repeat("x", 201), ""); r["error"] != "Codex 分頁參數無效" {
		t.Fatalf("%v", r)
	}
	// 草稿與沒開著的對話不行
	draft := tv.newCodexDraftOn("pd")
	if r := tv.threadPage(draft, histPaginated, "", ""); r["error"] != "請在來源電腦的 Codex 對話開啟連結" {
		t.Fatalf("草稿：%v", r)
	}
	tv.send(map[string]any{"cmd": "close", "conversationId": id})
	if r := tv.threadPage(id, histPaginated, "", ""); r["error"] != "請在來源電腦的 Codex 對話開啟連結" {
		t.Fatalf("沒開著：%v", r)
	}
}

func TestOpenCodexThreadOpensImportedConversation(t *testing.T) {
	h, tv, id := codexThreadHub(t)
	// 另一個對話已經是這個 thread（匯入的）：直接開它
	other := tv.newCodexDraftOn("po")
	tv.send(map[string]any{"cmd": "send", "conversationId": other, "text": "你好"})
	tv.waitIdle(other)
	h.mu.Lock()
	h.convs[other].Meta.SessionID = strings.ToUpper(histPaginated)
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "close", "conversationId": other})
	r := tv.threadPage(id, histPaginated, "", "")
	if r["opened"] != true || r["page"] != nil {
		t.Fatalf("%v", r)
	}
	tv.wait("focus", func(m map[string]any) bool { return m["type"] == "focusConversation" && m["conversationId"] == other })
}

// newCodexDraftOn：另開一個 Codex 草稿（paneId 不能和之前的重複，不然 wait 會抓到舊的訊息）
func (tv *testView) newCodexDraftOn(pane string) string {
	tv.t.Helper()
	tv.send(map[string]any{"cmd": "newConversation", "accountId": codexAccountID(tv.h), "paneId": pane})
	m := tv.wait("草稿 "+pane, func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == pane })
	return m["conversationId"].(string)
}

// /review、/compact 不接受附件：送出時整輪失敗並說明，不送 review/start、thread/compact/start（C# 同）
func TestCodexSpecialTurnsRejectAttachments(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	fakeCtl.goal = nil
	id := tv.newCodexDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.waitIdle(id)
	for i, text := range []string{"/review", "/review commit abcdef1", "/compact"} {
		src := writeTestPNG(t, t.TempDir(), "圖.png")
		tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
		opsWait(t, "附件匯入完", func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			c := h.convs[id]
			return c.hasPendingAttachments() && c.att.importing == 0
		})
		tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": text})
		want := i + 1
		opsWait(t, "拒絕附件："+text, func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			n := 0
			for _, it := range h.convs[id].Items {
				if it.Kind == "Error" && strings.Contains(it.HTML, "審查與壓縮不接受附件，請先移除附件再執行") {
					n++
				}
			}
			return n == want && !h.convs[id].running
		})
	}
	if lastCall(t, log, "review/start") != nil || lastCall(t, log, "thread/compact/start") != nil {
		t.Fatal("帶附件的 /review、/compact 不能送到 CLI")
	}
	// 一般訊息帶附件照常送；不帶附件的 /review 照常
	src := writeTestPNG(t, t.TempDir(), "圖2.png")
	tv.send(map[string]any{"cmd": "addPathAttachment", "conversationId": id, "path": src})
	opsWait(t, "附件匯入完", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		c := h.convs[id]
		return c.hasPendingAttachments() && c.att.importing == 0
	})
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "看這張"})
	assistantTextEventually(t, h, id, "收到：看這張")
	tv.waitIdle(id)
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "/review"})
	tv.waitIdle(id)
	if lastCall(t, log, "review/start") == nil {
		t.Fatal("沒帶附件的 /review 照常")
	}
}

func TestCodexAttachmentRejectionRules(t *testing.T) {
	codex := &Conv{Meta: ConvMeta{Provider: "Codex"}}
	claude := &Conv{Meta: ConvMeta{Provider: "Claude"}}
	atts := []*attachment{{ID: "a"}}
	if codexAttachmentRejection(codex, "/review", atts) == nil || codexAttachmentRejection(codex, " /compact ", atts) == nil {
		t.Fatal("要拒絕")
	}
	if codexAttachmentRejection(codex, "/review", nil) != nil || codexAttachmentRejection(codex, "看這個", atts) != nil || codexAttachmentRejection(claude, "/review", atts) != nil {
		t.Fatal("不該拒絕")
	}
	if err := codexAttachmentRejection(codex, "/review commit zz", atts); err == nil || !strings.Contains(err.Error(), "commit 雜湊") {
		t.Fatalf("不合格的指令照原本的錯誤：%v", err)
	}
}
