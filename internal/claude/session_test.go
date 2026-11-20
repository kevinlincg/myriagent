package claude

import (
	"strings"
	"testing"
)

func TestArgsNewAndResume(t *testing.T) {
	a := strings.Join(Args(Options{SessionID: "s1", PermissionMode: "plan", Model: "opus", Effort: "high"}), " ")
	for _, want := range []string{"-p", "--input-format stream-json", "--output-format stream-json", "--permission-prompt-tool stdio",
		"--permission-mode plan", "--session-id s1", "--model opus", "--effort high", `"CLAUDE_CODE_EFFORT_LEVEL":"high"`, "--disallowedTools CronCreate,"} {
		if !strings.Contains(a, want) {
			t.Errorf("新對話的參數少了 %q：%s", want, a)
		}
	}
	r := strings.Join(Args(Options{SessionID: "s1", Resume: true}), " ")
	if !strings.Contains(r, "--resume s1") || strings.Contains(r, "--session-id") || strings.Contains(r, "--model") {
		t.Errorf("續接的參數不對：%s", r)
	}
}

func TestEnvDropsInheritedConfigDir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/somewhere/else")
	env := strings.Join(buildEnv(Options{}), "\n")
	if strings.Contains(env, "/somewhere/else") {
		t.Fatal("繼承來的 CLAUDE_CONFIG_DIR 沒有拿掉：所有帳戶都會變成同一個")
	}
	env = strings.Join(buildEnv(Options{ConfigDir: "/acct"}), "\n")
	if !strings.Contains(env, "CLAUDE_CONFIG_DIR=/acct") {
		t.Fatal("隔離帳戶的設定資料夾沒有帶給 CLI")
	}
}

func TestArgsRewindForkAgentStyle(t *testing.T) {
	a := strings.Join(Args(Options{SessionID: "s1", Resume: true, ResumeAt: "a-9"}), " ")
	if !strings.Contains(a, "--resume s1 --resume-session-at a-9 --fork-session") || strings.Contains(a, "--session-id") {
		t.Errorf("回溯的參數：%s", a)
	}
	f := strings.Join(Args(Options{SessionID: "new", Resume: true, ResumeTranscript: "/x/old.jsonl", ForkSession: true}), " ")
	if !strings.Contains(f, "--resume /x/old.jsonl") || !strings.Contains(f, "--fork-session --session-id new") {
		t.Errorf("延伸的參數：%s", f)
	}
	g := strings.Join(Args(Options{SessionID: "s", Agent: "reviewer", OutputStyle: "Explanatory"}), " ")
	if !strings.Contains(g, "--agent reviewer") || !strings.Contains(g, `"outputStyle":"Explanatory"`) || !strings.Contains(g, "--forward-subagent-text") {
		t.Errorf("主代理與輸出風格：%s", g)
	}
}

func TestFindRewindPoint(t *testing.T) {
	entries := []map[string]any{
		{"uuid": "u1", "type": "user"},
		{"uuid": "a1", "type": "assistant", "parentUuid": "u1"},
		{"uuid": "t1", "type": "user", "parentUuid": "a1"},
		{"uuid": "u2", "type": "user", "parentUuid": "t1"},
		{"uuid": "c1", "type": "system", "subtype": "compact_boundary"},
		{"uuid": "u3", "type": "user", "parentUuid": "c1"},
	}
	for uuid, want := range map[string]RewindPoint{"u1": {Kind: "first"}, "u2": {Kind: "at", AssistantUUID: "a1"}, "u3": {Kind: "notFound"}, "zz": {Kind: "notFound"}} {
		if got := FindRewindPoint(entries, uuid); got != want {
			t.Errorf("%s：%+v，要 %+v", uuid, got, want)
		}
	}
}

func TestArgsSafeModeAndSharedLaunch(t *testing.T) {
	a := strings.Join(Args(Options{SessionID: "s", AutoMemoryDir: "/m", McpConfig: "/x/mcp.json", Agent: "reviewer"}), " ")
	if !strings.Contains(a, `"autoMemoryDirectory":"/m"`) || !strings.Contains(a, "--mcp-config /x/mcp.json") || !strings.Contains(a, "--agent reviewer") {
		t.Errorf("共用設定的記憶資料夾與 MCP：%s", a)
	}
	b := strings.Join(Args(Options{SessionID: "s", SafeMode: true, AutoMemoryDir: "/m", McpConfig: "/x/mcp.json", Agent: "reviewer"}), " ")
	if !strings.Contains(b, "--safe-mode --setting-sources project,local") || strings.Contains(b, "--mcp-config") || strings.Contains(b, "autoMemoryDirectory") || strings.Contains(b, "--agent") {
		t.Errorf("精簡模式不帶自訂代理、記憶資料夾與 MCP：%s", b)
	}
}
