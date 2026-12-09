package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
)

// 假 CLI「claudeterms」：不送 init，收到使用者訊息就拒絕啟動（只有 app 設了 CLAUDE_CODE_STARTUP_FAILURE_RESULTS 才有結構化的原因，同真的 CLI）
func init() { fakeCLIs["claudeterms"] = fakeClaudeTerms }

func fakeClaudeTerms() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 64<<20)
	out := bufio.NewWriter(os.Stdout)
	for in.Scan() {
		var msg map[string]any
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "control_request":
			id, _ := msg["request_id"].(string)
			emit(out, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": map[string]any{}}})
		case "user":
			res := map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "errors": []any{"consumer terms need review"}}
			if os.Getenv("CLAUDE_CODE_STARTUP_FAILURE_RESULTS") == "1" {
				res["startup_failure_reason"] = os.Getenv("MYRIAGENT_FAKE_REASON")
				res["errors"] = []any{os.Getenv("MYRIAGENT_FAKE_ERRORS")}
			}
			emit(out, res)
		}
	}
}

// recordConsole：記下要開的終端機（不開真的視窗）
type recordConsole struct {
	mu    sync.Mutex
	calls []recordedConsole
	err   error
}

type recordedConsole struct {
	path    string
	args    []string
	env     []string
	workDir string
	title   string
}

func (r *recordConsole) Start(path string, args, env []string, title string) (consoleProc, string, error) {
	return r.StartIn(path, args, env, title, "")
}

func (r *recordConsole) StartIn(path string, args, env []string, title, workDir string) (consoleProc, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, "claude", r.err
	}
	r.calls = append(r.calls, recordedConsole{path, args, env, workDir, title})
	return doneProc{}, "", nil
}

func (r *recordConsole) got() []recordedConsole {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedConsole(nil), r.calls...)
}

type doneProc struct{}

func (doneProc) Wait(_ context.Context) (int, error) { return 0, nil }
func (doneProc) Kill()                               {}
func (doneProc) Exited() bool                        { return true }

func TestClaudeStartupFailureOf(t *testing.T) {
	if claudeStartupFailureOf(map[string]any{"is_error": true}) != nil || claudeStartupFailureOf(map[string]any{"startup_failure_reason": "  "}) != nil {
		t.Fatal("沒有原因不該算啟動失敗")
	}
	f := claudeStartupFailureOf(map[string]any{"startup_failure_reason": "consumer_terms_review_in_terminal", "errors": []any{"請在終端機看條款", 3, " "}})
	if f == nil || f.terms != "terminal" || f.termsURL != "" || !strings.Contains(f.message, "開終端機處理") || !strings.HasSuffix(f.message, "\n\n請在終端機看條款") {
		t.Fatalf("終端機的條款：%+v", f)
	}
	f = claudeStartupFailureOf(map[string]any{"startup_failure_reason": "consumer_terms_accept_on_web",
		"errors": []any{"Visit https://evil.example/claude.ai/terms or https://claude.ai/terms/update, then retry."}})
	if f == nil || f.terms != "web" || f.termsURL != "https://claude.ai/terms/update" || !strings.Contains(f.message, "\n\nhttps://claude.ai/terms/update\n\n") {
		t.Fatalf("網頁的條款（只收 claude.ai 的網址）：%+v", f)
	}
	// 子網域收、長得像的主機與 http 不收
	for u, want := range map[string]string{
		"see https://console.anthropic.com/x).":          "https://console.anthropic.com/x",
		"see https://notclaude.ai/x":                     "",
		"see https://claude.ai.evil.com/x":               "",
		"see http://claude.ai/x":                         "",
		"https://user:pw@evil.com/ https://claude.com/a": "https://claude.com/a",
	} {
		if got := claudeTermsURL(u); got != want {
			t.Errorf("claudeTermsURL(%q) = %q，要 %q", u, got, want)
		}
	}
	f = claudeStartupFailureOf(map[string]any{"startup_failure_reason": "weird", "errors": []any{"oops"}})
	if f.terms != "" || f.message != "Claude 拒絕開始（weird）：oops" {
		t.Fatalf("不認得的原因：%+v", f)
	}
	if f = claudeStartupFailureOf(map[string]any{"startup_failure_reason": "cwd_unavailable"}); !strings.HasPrefix(f.message, "工作資料夾不見了") || strings.Contains(f.message, "\n\n") {
		t.Fatalf("沒有原文：%q", f.message)
	}
}

// termsHub：Claude 拒絕啟動的中樞，終端機換成記錄器；回傳草稿 id
func termsHub(t *testing.T, reason, errs string) (*Hub, *testView, *recordConsole, string) {
	h, tv := newTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_CLI", "claudeterms")
	t.Setenv("MYRIAGENT_FAKE_REASON", reason)
	t.Setenv("MYRIAGENT_FAKE_ERRORS", errs)
	rc := &recordConsole{}
	h.mu.Lock()
	h.ar().console = rc
	h.mu.Unlock()
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	return h, tv, rc, id
}

func waitTermsHeader(tv *testView, id string) map[string]any {
	tv.t.Helper()
	return tv.wait("標頭帶 claudeTerms", func(m map[string]any) bool {
		hd, _ := m["header"].(map[string]any)
		return m["type"] == "header" && hd["id"] == id && hd["claudeTerms"] != nil
	})["header"].(map[string]any)
}

func TestClaudeTermsTerminalFlow(t *testing.T) {
	h, tv, rc, id := termsHub(t, "consumer_terms_review_in_terminal", "terms pending")
	hd := waitTermsHeader(tv, id)
	terms := hd["claudeTerms"].(map[string]any)
	if terms["action"] != "terminal" || terms["url"] != nil || terms["account"] == "" {
		t.Fatalf("claudeTerms：%v", terms)
	}
	tv.wait("對話裡有中文說明", func(m map[string]any) bool {
		it := itemOf(m)
		return it != nil && it["kind"] == "Error" && strings.Contains(it["html"].(string), "開終端機處理")
	})

	// 開終端機：以帳戶的設定資料夾、對話的工作資料夾（先建好）、不帶參數
	h.mu.Lock()
	wd := h.convs[id].workDir(h)
	h.mu.Unlock()
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": id})
	tv.wait("已開啟的提示", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "已開啟終端機視窗") && m["level"] == "info"
	})
	calls := rc.got()
	if len(calls) != 1 || len(calls[0].args) != 0 || calls[0].workDir != wd || calls[0].title != "Claude" || calls[0].path != os.Args[0] {
		t.Fatalf("終端機呼叫：%+v", calls)
	}

	// 工作資料夾不見了：改用使用者資料夾
	if err := os.RemoveAll(wd); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": id})
	if calls = rc.got(); len(calls) != 2 || calls[1].workDir != home {
		t.Fatalf("資料夾不見了要用使用者資料夾：%+v", calls)
	}

	// 換了帳戶：標頭不再帶、指令不做事
	h.mu.Lock()
	h.convs[id].Meta.AccountID = "other"
	got := h.headerClaudeTerms(h.convs[id])
	h.mu.Unlock()
	if got != nil {
		t.Fatalf("換了帳戶不該顯示：%v", got)
	}
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": id})
	if len(rc.got()) != 2 {
		t.Fatal("換了帳戶不該開終端機")
	}
}

func TestClaudeTermsWebAndNoopCases(t *testing.T) {
	_, tv, rc, id := termsHub(t, "consumer_terms_accept_on_web", "Accept at https://claude.ai/terms")
	hd := waitTermsHeader(tv, id)
	terms := hd["claudeTerms"].(map[string]any)
	if terms["action"] != "web" || terms["url"] != "https://claude.ai/terms" {
		t.Fatalf("claudeTerms：%v", terms)
	}
	// 網頁的不開終端機
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": id})
	// 沒有 claudeTerms 的對話、不存在的對話：不做事
	other := tv.newDraft()
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": other})
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": "nope"})
	tv.send(map[string]any{"cmd": "claudeTermsTerminal"})
	if n := len(rc.got()); n != 0 {
		t.Fatalf("不該開終端機：%d 次", n)
	}
}

func TestClaudeTermsNoTerminalAndFailures(t *testing.T) {
	_, tv, rc, id := termsHub(t, "consumer_terms_review_in_terminal", "x")
	waitTermsHeader(tv, id)
	rc.mu.Lock()
	rc.err = errNoTerminal
	rc.mu.Unlock()
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": id})
	tv.wait("沒有終端機要說指令", func(m map[string]any) bool {
		return m["type"] == "toast" && m["level"] == "error" && strings.Contains(m["text"].(string), "找不到可以開啟的終端機")
	})
	rc.mu.Lock()
	rc.err = os.ErrPermission
	rc.mu.Unlock()
	tv.send(map[string]any{"cmd": "claudeTermsTerminal", "conversationId": id})
	tv.wait("開不了", func(m map[string]any) bool {
		return m["type"] == "toast" && strings.Contains(m["text"].(string), "開不了終端機視窗")
	})
}

func TestClaudeTermsClearedWhenCLIStarts(t *testing.T) {
	h, tv, _, id := termsHub(t, "consumer_terms_review_in_terminal", "x")
	waitTermsHeader(tv, id)
	h.mu.Lock()
	c := h.convs[id]
	h.onClaudeSystem(c, map[string]any{"subtype": "init"})
	cleared := c.terms == nil && h.headerClaudeTerms(c) == nil && c.dirtyHeader
	h.mu.Unlock()
	if !cleared {
		t.Fatal("CLI 成功啟動後要拿掉 claudeTerms")
	}
}

// 沒有結構化原因（app 沒要求）的失敗照舊只是一般的錯誤、不會出現 claudeTerms
func TestPlainFailureHasNoTerms(t *testing.T) {
	h, tv := newTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_CLI", "claudeterms")
	id := tv.newDraft()
	h.mu.Lock()
	c := h.convs[id]
	h.onClaudeResult(c, map[string]any{"type": "result", "is_error": true, "result": "boom"})
	got := c.terms
	h.mu.Unlock()
	if got != nil {
		t.Fatal("一般錯誤不該有 claudeTerms")
	}
}
