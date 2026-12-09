package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasQuotaAndModelScope(t *testing.T) {
	now := int64(2_000_000_000_000)
	full := []usageWindow{{Key: "session", Percent: 100}}
	if hasQuota(full, "sonnet", now) || !hasQuota(nil, "sonnet", now) {
		t.Fatal("滿了沒額度；沒有用量資料不算沒額度")
	}
	// 重置時間已過：歸零
	if !hasQuota([]usageWindow{{Key: "session", Percent: 100, ResetsAt: now - 1}}, "sonnet", now) {
		t.Fatal("重置時間已過要歸零")
	}
	if hasQuota([]usageWindow{{Key: "weekly", Percent: 10, Locked: true}}, "", now) {
		t.Fatal("鎖定沒額度")
	}
	// 模型專屬的每週上限只管名稱含它的模型
	opus := []usageWindow{{Key: "weekly:Opus", Percent: 100}}
	if !hasQuota(opus, "sonnet", now) || hasQuota(opus, "claude-opus-4", now) || hasQuota(opus, "default", now) {
		t.Fatal("weekly:Opus 的範圍")
	}
	// Antigravity 的模型分桶
	agy := []usageWindow{{Key: "agy-gemini-pro", Label: "Gemini Pro", Percent: 100}, {Key: "agy-3p", Label: "Claude/GPT", Percent: 10}}
	if hasQuota(agy, "gemini-3", now) || !hasQuota(agy, "claude-sonnet", now) {
		t.Fatal("agy 分桶")
	}
}

func setAcct(a *Account, status string, windows []usageWindow) {
	a.status = status
	if windows != nil {
		a.rt.usage = &usageSnapshot{Windows: windows}
	}
}

func TestPlanTitleAccounts(t *testing.T) {
	h, _ := newTestHub(t)
	mk := func(id, provider string) *Account { return &Account{ID: id, Label: id, Provider: provider} }
	cl1, cl2, cx, agy, gk := mk("cl1", "Claude"), mk("cl2", "Claude"), mk("cx", "Codex"), mk("agy", "Antigravity"), mk("gk", "Grok")
	h.mu.Lock()
	defer h.mu.Unlock()
	h.accounts = []*Account{gk, agy, cx, cl2, cl1}
	for _, a := range h.accounts {
		setAcct(a, "ready", nil)
	}
	ids := func(own string) string {
		var out []string
		for _, a := range h.planTitleAccounts(own, 1) {
			out = append(out, a.ID)
		}
		return strings.Join(out, ",")
	}
	// 對話自己的帳戶先；其他同種優先，再照代理順序（Claude、Codex、Antigravity、Grok）
	if got := ids("cx"); got != "cx,cl2,cl1,agy,gk" {
		t.Fatalf("自己的是 Codex：%s", got)
	}
	// 同種優先：Claude 的對話，借用順序＝帳戶清單順序（cl2 在 cl1 前）
	if got := ids("cl1"); got != "cl1,cl2,cx,agy,gk" {
		t.Fatalf("自己的是 Claude：%s", got)
	}
	// 自己未登入：不試；借用的只收 ready（API Key、檢查中、未登入都不借）
	cl1.status, cx.status, agy.status = "notLoggedIn", "apiKey", "checking"
	if got := ids("cl1"); got != "cl2,gk" {
		t.Fatalf("狀態：%s", got)
	}
	// 額度用完的不試（自己與借用的都一樣）
	cl1.status, cx.status = "ready", "ready"
	setAcct(cl2, "ready", []usageWindow{{Key: "session", Percent: 100}})
	setAcct(cl1, "ready", []usageWindow{{Key: "session", Percent: 100}})
	if got := ids("cl1"); got != "cx,gk" {
		t.Fatalf("額度：%s", got)
	}
}

func TestParseTitleResults(t *testing.T) {
	// Codex
	if r := parseCodexTitle(0, "", "", "「修正報表日期」。\n", false); r.title != "修正報表日期" {
		t.Fatalf("%+v", r)
	}
	if r := parseCodexTitle(0, "", "", "  ", false); r.err != "模型沒有回標題" {
		t.Fatalf("%+v", r)
	}
	if r := parseCodexTitle(1, "進度\n", "WARN x\nERROR: 額度用完\n其他", "", false); r.err != "結束碼 1：ERROR: 額度用完" {
		t.Fatalf("%+v", r)
	}
	if r := parseCodexTitle(0, "", "", "x", true); r.err != "執行逾時" {
		t.Fatalf("%+v", r)
	}
	// Antigravity：取 response，回傳 conversation_id 供清理
	r, id := parseAgyTitle(0, "log\n"+`{"status":"SUCCESS","response":"比較三家物流","conversation_id":"abc"}`, "", false)
	if r.title != "比較三家物流" || id != "abc" {
		t.Fatalf("%+v %s", r, id)
	}
	if r, _ := parseAgyTitle(0, `{"status":"ERROR","error":{"message":"沒登入"}}`, "", false); r.err != "結束碼 0：沒登入" {
		t.Fatalf("%+v", r)
	}
	// Grok：JSON 封套與純文字
	if r := parseGrokTitle(0, `{"result":"整理客戶名單"}`, "", false); r.title != "整理客戶名單" {
		t.Fatalf("%+v", r)
	}
	if r := parseGrokTitle(0, "純文字標題\n", "", false); r.title != "純文字標題" {
		t.Fatalf("%+v", r)
	}
	if r := parseGrokTitle(2, `{"is_error":true,"result":"壞了"}`, "", false); r.err != "結束碼 2：壞了" {
		t.Fatalf("%+v", r)
	}
	// 參數：不留紀錄、唯讀、提示最後
	args := strings.Join(codexTitleArgs("/o"), " ")
	if !strings.Contains(args, "--ephemeral") || !strings.Contains(args, "--sandbox read-only") || !strings.Contains(args, "--output-last-message /o") {
		t.Fatal(args)
	}
	if a := agyTitleArgs("節錄", "/l"); a[0] != "--log-file" || !strings.HasSuffix(a[len(a)-1], "\n\n節錄") {
		t.Fatalf("%v", a)
	}
	if a := grokTitleArgs("/p", "sid"); a[0] != "--prompt-file" || a[1] != "/p" || a[3] != "sid" {
		t.Fatalf("%v", a)
	}
}

func TestCleanupTitleArtifacts(t *testing.T) {
	home := t.TempDir()
	id := "11111111-2222-4333-8444-555555555555"
	conv, brain := filepath.Join(home, "conversations"), filepath.Join(home, "brain", id)
	os.MkdirAll(conv, 0o755)
	os.MkdirAll(brain, 0o755)
	for _, s := range []string{".db", ".db-wal", ".db-shm"} {
		os.WriteFile(filepath.Join(conv, id+s), []byte("x"), 0o644)
	}
	keep := filepath.Join(conv, "99999999-2222-4333-8444-555555555555.db")
	os.WriteFile(keep, []byte("x"), 0o644)
	cleanupAgyTitleArtifacts(home, "../x") // 不是 UUID：什麼都不動
	cleanupAgyTitleArtifacts(home, id)
	if _, err := os.Stat(filepath.Join(conv, id+".db")); err == nil {
		t.Fatal("臨時對話要刪")
	}
	if _, err := os.Stat(brain); err == nil {
		t.Fatal("brain 要刪")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("別人的對話不能動")
	}
	// Grok：session 刪掉，空的專案資料夾一起刪；還有別的 session 的留著
	gh := t.TempDir()
	sid := "aaaaaaaa-2222-4333-8444-555555555555"
	p1, p2 := filepath.Join(gh, "sessions", "p1"), filepath.Join(gh, "sessions", "p2")
	os.MkdirAll(filepath.Join(p1, sid), 0o755)
	os.WriteFile(filepath.Join(p1, "prompt_history.jsonl"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(p2, sid), 0o755)
	os.MkdirAll(filepath.Join(p2, "other"), 0o755)
	cleanupGrokTitleSession(gh, sid)
	if _, err := os.Stat(p1); err == nil {
		t.Fatal("只剩 prompt_history 的專案資料夾要刪")
	}
	if _, err := os.Stat(filepath.Join(p2, "other")); err != nil {
		t.Fatal("有別的 session 的專案資料夾要留")
	}
	if _, err := os.Stat(filepath.Join(p2, sid)); err == nil {
		t.Fatal("session 要刪")
	}
}

// Codex 的對話按「自動重新命名」：用自己的帳戶跑 codex exec（假 CLI），標題取它的最後回覆；節錄從 stdin 給
func TestAutoTitleCodexExec(t *testing.T) {
	_, tv, id := codexThreadHub(t)
	logPath := filepath.Join(t.TempDir(), "exec.log")
	t.Setenv("MYRIAGENT_FAKE_CODEX_EXEC_LOG", logPath)
	tv.send(map[string]any{"cmd": "autoTitle", "conversationId": id})
	tv.wait("改名", func(m map[string]any) bool {
		if m["type"] != "conversations" {
			return false
		}
		for _, c := range anyList(m["items"]) {
			cm, _ := c.(map[string]any)
			if cm["id"] == id && cm["title"] == "Codex 產生的標題" {
				return true
			}
		}
		return false
	})
	b, _ := os.ReadFile(logPath)
	if !strings.Contains(string(b), "<conversation>") || !strings.Contains(string(b), "你好") {
		t.Fatalf("stdin 的節錄：%q", b)
	}
}

func TestPbtxtTitleUpsert(t *testing.T) {
	if got := upsertPbtxtTitle("", "新\n標題\"x\""); got != "title:\"新 標題\\\"x\\\"\"\n" {
		t.Fatalf("%q", got)
	}
	got := upsertPbtxtTitle("pinned: true\ntitle:\"舊\"\n  title:\"重複\"\ntags:\"a\"\n", "新")
	if got != "pinned: true\ntitle:\"新\"\ntags:\"a\"\n" {
		t.Fatalf("%q", got)
	}
	if got := upsertPbtxtTitle("pinned: true\n", "新"); got != "title:\"新\"\npinned: true\n" {
		t.Fatalf("%q", got)
	}
}

// 改名時：Antigravity 寫 annotations；Claude 程序開著就送 rename_session
func TestRenameSyncsAgentSession(t *testing.T) {
	h, _ := newTestHub(t)
	a := accountOf(h, "Antigravity")
	if a == nil {
		t.Skip("沒有 Antigravity 帳戶")
	}
	h.mu.Lock()
	dir := a.resolveConfigDir()
	c := &Conv{Meta: ConvMeta{ID: "c1", Provider: "Antigravity", AccountID: a.ID, SessionID: "conv-1", Title: "新標題"}}
	h.syncAgentSessionTitle(c)
	h.mu.Unlock()
	b, err := os.ReadFile(filepath.Join(dir, "annotations", "conv-1.pbtxt"))
	if err != nil || string(b) != "title:\"新標題\"\n" {
		t.Fatalf("%q %v", b, err)
	}
	// 草稿、沒有 session id、不安全的 id 都不寫
	h.mu.Lock()
	h.syncAgentSessionTitle(&Conv{Meta: ConvMeta{Provider: "Antigravity", AccountID: a.ID, SessionID: "../evil", Title: "x"}})
	h.syncAgentSessionTitle(&Conv{Meta: ConvMeta{Provider: "Antigravity", AccountID: a.ID, Title: "x"}})
	h.mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, "evil.pbtxt")); err == nil {
		t.Fatal("不安全的 id 不能寫")
	}
	if sessionTitleName(strings.Repeat("字", 250)) != strings.Repeat("字", 200) {
		t.Fatal("名稱上限 200")
	}
}

func TestRenameSendsClaudeRenameSession(t *testing.T) {
	h, tv, logPath := newOpsHub(t)
	id := tv.newDraft()
	sendAndWait(t, h, tv, id, "整理報表")
	tv.send(map[string]any{"cmd": "rename", "conversationId": id, "title": "  我改的名字  "})
	opsWait(t, "rename_session", func() bool { return len(opsControls(logPath, "rename_session")) == 1 })
	got := opsControls(logPath, "rename_session")[0]
	if got["title"] != "我改的名字" || got["source"] != "host" {
		t.Fatalf("%v", got)
	}
}
