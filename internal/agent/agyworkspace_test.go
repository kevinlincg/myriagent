package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func putFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 工作區：skills、workflows、自訂代理、外掛清單；全域設定資料夾（~/.gemini/config）的代理；隱藏與子代理專用的不列
func agyFixture(t *testing.T) (work, agyCfg string) {
	t.Helper()
	root := t.TempDir()
	work = filepath.Join(root, "proj", "sub")
	os.MkdirAll(filepath.Join(root, "proj", ".git"), 0o755) // 往上追溯到 git 根目錄為止
	os.MkdirAll(work, 0o755)
	proj := filepath.Join(root, "proj")
	putFile(t, filepath.Join(proj, ".agents", "skills", "deploy", "SKILL.md"), "---\nname: deploy\ndescription: 部署到   staging\nargument-hint: <env>\n---\n內容")
	putFile(t, filepath.Join(proj, ".agents", "skills", "secret", "SKILL.md"), "---\ndisable-slash-command: true\n---\n")
	putFile(t, filepath.Join(work, ".agents", "workflows", "release.md"), "---\ndescription: 發版流程\n---\n")
	putFile(t, filepath.Join(proj, ".agents", "agents", "reviewer.md"), "---\nname: reviewer\nlabel: 審查員\ndescription: 程式碼審查代理\n---\n")
	putFile(t, filepath.Join(proj, ".agents", "agents", "helper.md"), "---\nmode: subagent\n---\n")
	putFile(t, filepath.Join(proj, ".agents", "agents", "README.md"), "x")
	putFile(t, filepath.Join(proj, ".agents", "agents", "folder", "agent.md"), "---\ndescription: 資料夾式\n---\n")
	// 外掛清單：安全的相對路徑收，絕對路徑與 .. 越界不收
	putFile(t, filepath.Join(proj, ".agents", "plugins.json"), `{"plugins":["plug","../outside","/etc"]}`)
	putFile(t, filepath.Join(proj, "plug", "agents", "fromplug.md"), "---\ndescription: 外掛代理\n---\n")
	putFile(t, filepath.Join(root, "outside", "agents", "evil.md"), "x")
	agyCfg = filepath.Join(root, "home", ".gemini", "antigravity-cli")
	os.MkdirAll(agyCfg, 0o755)
	putFile(t, filepath.Join(root, "home", ".gemini", "config", "agents", "global.md"), "---\ndescription: 全域代理\n---\n")
	return work, agyCfg
}

func TestScanAgyWorkspace(t *testing.T) {
	work, cfg := agyFixture(t)
	got := scanAgyWorkspace(work, cfg)
	var cmds []string
	for _, c := range got.Commands {
		cmds = append(cmds, c.Name)
	}
	if strings.Join(cmds, ",") != "release,deploy" {
		t.Fatalf("指令：%v", got.Commands)
	}
	if d := got.Commands[1]; d.Description != "部署到 staging" || d.ArgumentHint != "<env>" {
		t.Fatalf("說明整理：%+v", d)
	}
	var agents []string
	for _, a := range got.Agents {
		agents = append(agents, a.Name+"="+a.Label)
	}
	if strings.Join(agents, ",") != "reviewer=審查員,folder=folder,fromplug=fromplug,global=global" {
		t.Fatalf("代理：%v", agents)
	}
	if got.Agents[0].Description != "程式碼審查代理" || got.Agents[3].Description != "全域代理" {
		t.Fatalf("%+v", got.Agents)
	}
	// 沒有工作資料夾與設定資料夾：空的
	if e := scanAgyWorkspace("", ""); len(e.Commands) != 0 || len(e.Agents) != 0 {
		t.Fatalf("%+v", e)
	}
	// 符號連結的 .agents 不收
	link := t.TempDir()
	target := t.TempDir()
	putFile(t, filepath.Join(target, "agents", "x.md"), "x")
	os.Symlink(target, filepath.Join(link, ".agents"))
	if e := scanAgyWorkspace(link, ""); len(e.Agents) != 0 {
		t.Fatalf("符號連結要擋：%+v", e)
	}
	if _, ok := agySafeSubpath("/w", "../x"); ok {
		t.Fatal("越界")
	}
	if !agyValidAgentName("a.b-c_1") || agyValidAgentName("default") || agyValidAgentName("a b") || agyValidAgentName("--agent") {
		t.Fatal("代理名稱")
	}
}

func TestAgyMergeCommands(t *testing.T) {
	base := []Command{{Name: "plan", Description: "內建"}, {Name: "x"}, {Name: "PLAN"}}
	ws := []Command{{Name: "Plan", Description: "專案的"}, {Name: "x", Description: "補說明"}, {Name: "new", Description: "n"}}
	got := agyMergeCommands(base, ws)
	if len(got) != 3 || got[0].Description != "內建" || got[1].Description != "補說明" || got[2].Name != "new" {
		t.Fatalf("%+v", got)
	}
}

func TestAgyLaunchArgs(t *testing.T) {
	c := &Conv{}
	c.Meta.Agent = "reviewer"
	if got := strings.Join(agyLaunchArgs(c, nil), " "); got != "acp --stdio --agent reviewer" {
		t.Fatal(got)
	}
	c.Meta.SessionStarted = true // 續接：不帶
	if got := strings.Join(agyLaunchArgs(c, nil), " "); got != "acp --stdio" {
		t.Fatal(got)
	}
	c.Meta.SessionStarted = false
	if got := strings.Join(agyLaunchArgs(c, &Account{SafeMode: true}), " "); got != "acp --stdio" {
		t.Fatalf("精簡模式不帶：%s", got)
	}
	c.Meta.Agent = "bad name"
	if got := strings.Join(agyLaunchArgs(c, nil), " "); got != "acp --stdio" {
		t.Fatal(got)
	}
}

// 標頭帶自訂代理與合併後的指令（背景掃描後重送），setAgent 只在首輪前收、檢查名稱與精簡模式
func TestAgyHeaderAndSetAgent(t *testing.T) {
	h, tv := newTestHub(t)
	a := accountOf(h, "Antigravity")
	if a == nil {
		t.Skip("沒有 Antigravity 帳戶")
	}
	work, _ := agyFixture(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	tv.send(map[string]any{"cmd": "newConversation", "accountId": a.ID, "paneId": "pg"})
	m := tv.wait("草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "pg" })
	id := m["conversationId"].(string)
	// 這台的設定資料夾換成暫存的（agyFixture 的全域代理在那裡）
	h.mu.Lock()
	c := h.convs[id]
	c.Meta.WorkingDirectory, c.Meta.CustomFolder = work, true
	h.mu.Unlock()
	header := func() Header {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.header(c)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && header().Agents == nil {
		time.Sleep(20 * time.Millisecond)
	}
	hd := header()
	items, _ := hd.Agents.([]map[string]any)
	if len(items) < 2 || items[0]["value"] != "default" || items[1]["value"] != "reviewer" {
		t.Fatalf("agents：%v", hd.Agents)
	}
	has := func(name string) bool { return hasCommand(header().Commands, name) }
	if !has("deploy") || !has("release") || !has("plan") || !has("clear") {
		t.Fatalf("指令：%v", header().Commands)
	}
	// setAgent
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "reviewer"})
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && header().Agent != "reviewer" {
		time.Sleep(20 * time.Millisecond)
	}
	if header().Agent != "reviewer" {
		t.Fatalf("Agent：%v", header().Agent)
	}
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "bad name!"})
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "default"})
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && header().Agent != "default" {
		time.Sleep(20 * time.Millisecond)
	}
	if header().Agent != "default" {
		t.Fatalf("不合法的名稱不改、default 回預設：%v", header().Agent)
	}
	// 已建立 session：不改、說明
	h.mu.Lock()
	c.Meta.SessionStarted = true
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "setAgent", "conversationId": id, "agent": "reviewer"})
	tv.wait("首輪前才能選", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "只能在送出第一則訊息前選擇")
	})
	h.mu.Lock()
	agent := c.Meta.Agent
	h.mu.Unlock()
	if agent != "" {
		t.Fatalf("不該改：%q", agent)
	}
	// 選了、資料夾換成沒有那個代理：還沒建立 session 的退回預設
	h.mu.Lock()
	c.Meta.SessionStarted, c.Meta.Agent = false, "reviewer"
	reset := h.validateDraftAgent(c, agyCustomizations{Agents: []agyCustomAgent{{Name: "other"}}})
	h.mu.Unlock()
	if !reset || c.Meta.Agent != "" {
		t.Fatal("代理不存在要退回預設")
	}
}
