package agent

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const nativeTestSID = "e30d605d-f352-4f50-ae54-925ae4576e4b"

func nativeTestWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func nativeClaudeFixture(sid string) string {
	return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"message\":{\"role\":\"user\",\"content\":\"完整問題\"}}\n{\"type\":\"assistant\",\"sessionId\":%q,\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"tool_use\",\"id\":\"tool-1\",\"name\":\"Bash\",\"input\":{\"command\":\"echo ok\"}}]}}\n{\"type\":\"user\",\"sessionId\":%q,\"message\":{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"tool-1\",\"content\":\"完整工具結果\"}]}}\n", sid, sid, sid)
}
func nativeTestConv(t *testing.T, h *Hub, provider string) (*Conv, *Account, *Account) {
	t.Helper()
	from := &Account{ID: "native-from", Provider: provider, ConfigDir: t.TempDir(), status: "ready"}
	to := &Account{ID: "native-to", Provider: provider, ConfigDir: t.TempDir(), status: "ready"}
	c := &Conv{Meta: ConvMeta{ID: newID("c"), AccountID: from.ID, Provider: provider, SessionID: nativeTestSID, SessionStarted: true, WorkingDirectory: t.TempDir(), CustomFolder: true, Model: "default", Permission: "Ask"}}
	c.init()
	h.accounts = append(h.accounts, from, to)
	h.convs[c.Meta.ID] = c
	return c, from, to
}
func TestNativeClaudeTransferKeepsExactHistoryAndResumesDestination(t *testing.T) {
	h, tv, log := newOpsHub(t)
	t.Setenv("MYRIAGENT_FAKE_NATIVE_PROFILES", "1")
	envLog := filepath.Join(t.TempDir(), "env.json")
	t.Setenv("MYRIAGENT_FAKE_NATIVE_CLAUDE_LOG", envLog)
	h.mu.Lock()
	c, from, to := nativeTestConv(t, h, "Claude")
	source := claudeTranscriptPath(from.ConfigDir, nativeTestSID, c.workDir(h))
	workDir, _ := filepath.EvalSymlinks(c.workDir(h))
	destination := claudeTranscriptPath(to.ConfigDir, nativeTestSID, workDir)
	original := nativeClaudeFixture(nativeTestSID)
	nativeTestWrite(t, source, original)
	nativeTestWrite(t, filepath.Join(strings.TrimSuffix(source, ".jsonl"), "subagents", "agent-one.jsonl"), original)
	nativeTestWrite(t, filepath.Join(from.ConfigDir, ".credentials.json"), "private")
	nativeTestWrite(t, filepath.Join(to.ConfigDir, ".credentials.json"), "destination-private")
	ok, err := h.prepareClaudeCodexResume(c, from, to)
	if err != nil || !ok {
		h.mu.Unlock()
		t.Fatalf("無法準備Claude續接：%v %v", ok, err)
	}
	c.Meta.AccountID = to.ID
	id := c.Meta.ID
	tv.v.open[id] = true
	tv.v.ready = true
	h.mu.Unlock()
	if b, _ := os.ReadFile(destination); string(b) != original {
		t.Fatal("目的逐字稿必須逐位元組保留工具與訊息")
	}
	if b, _ := os.ReadFile(filepath.Join(to.ConfigDir, ".credentials.json")); string(b) != "destination-private" {
		t.Fatal("不得複製認證")
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接著做"})
	assistantTextEventually(t, h, id, "收到：接著做")
	launches := opsLaunches(log)
	if len(launches) != 1 || !importResumeArg(launches[0], "--resume", nativeTestSID) || opsHasArg(launches[0], "--session-id") {
		t.Fatalf("必須續接原Claude session：%v", launches)
	}
	if b, _ := os.ReadFile(source); string(b) != original {
		t.Fatal("來源不得被目的帳號改動")
	}
	if b, _ := os.ReadFile(destination); !bytes.HasPrefix(b, []byte(original)) || len(b) <= len(original) {
		h.mu.Lock()
		actual := h.transcriptFor(c)
		wd := c.workDir(h)
		sid := c.Meta.SessionID
		h.mu.Unlock()
		t.Logf("launch log: %#v account=%s targetConfig=%s", opsLog(log), c.Meta.AccountID, to.ConfigDir)
		env, _ := os.ReadFile(envLog)
		t.Logf("fake環境: %s", env)
		t.Fatalf("目的CLI必須在新設定資料夾接續寫入：destination=%s actual=%s wd=%s sid=%s size=%d original=%d", destination, actual, wd, sid, len(b), len(original))
	}
	if b, _ := os.ReadFile(filepath.Join(strings.TrimSuffix(destination, ".jsonl"), "subagents", "agent-one.jsonl")); string(b) != original {
		t.Fatal("精確session子代理歷史遺失")
	}
}
func TestNativeTransferRejectsConflictPartialAndClosingWriter(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	c, from, to := nativeTestConv(t, h, "Claude")
	source := claudeTranscriptPath(from.ConfigDir, nativeTestSID, c.workDir(h))
	workDir, _ := filepath.EvalSymlinks(c.workDir(h))
	destination := claudeTranscriptPath(to.ConfigDir, nativeTestSID, workDir)
	nativeTestWrite(t, source, nativeClaudeFixture(nativeTestSID))
	nativeTestWrite(t, destination, "existing-history\n")
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err == nil {
		t.Fatal("目的原生歷史不同必須拒絕覆寫")
	}
	if b, _ := os.ReadFile(destination); string(b) != "existing-history\n" {
		t.Fatal("衝突原件不能被覆寫")
	}
	_ = os.Remove(destination)
	nativeTestWrite(t, source, "{\"sessionId\":\""+nativeTestSID+"\"}")
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err == nil {
		t.Fatal("半行逐字稿不能當作可續接")
	}
	nativeTestWrite(t, source, nativeClaudeFixture(nativeTestSID))
	done := make(chan struct{})
	rememberNativeClosing(c, done)
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err != nil {
		t.Fatal("尚在關閉的writer必須回完整交接")
	}
	close(done)
	if ok, err := h.prepareClaudeCodexResume(c, from, to); !ok || err != nil {
		t.Fatal("writer已退出應允許續接", err)
	}
}
func TestNativeCodexTransferResumesExactRolloutWithDestinationAccount(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	t.Setenv("MYRIAGENT_FAKE_NATIVE_PROFILES", "1")
	t.Cleanup(func() {
		if t.Failed() {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, c := range h.convs {
				for _, it := range c.Items {
					if it.Kind == "Error" {
						t.Logf("Codex錯誤: %s", it.Text)
					}
				}
			}
		}
	})
	homeLog := filepath.Join(t.TempDir(), "home.log")
	t.Setenv("MYRIAGENT_FAKE_NATIVE_HOME_LOG", homeLog)
	h.mu.Lock()
	c, from, to := nativeTestConv(t, h, "Codex")
	source := filepath.Join(from.ConfigDir, "sessions", "2026", "12", "10", "rollout-2026-12-10-"+nativeTestSID+".jsonl")
	original := "{\"type\":\"session_meta\",\"payload\":{\"id\":\"" + nativeTestSID + "\"}}\n{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call_output\",\"output\":\"完整工具結果\"}}\n"
	nativeTestWrite(t, source, original)
	nativeTestWrite(t, filepath.Join(from.ConfigDir, "auth.json"), "private")
	nativeTestWrite(t, filepath.Join(to.ConfigDir, "auth.json"), "destination-private")
	ok, err := h.prepareClaudeCodexResume(c, from, to)
	if err != nil || !ok {
		h.mu.Unlock()
		t.Fatal("無法準備Codex", err)
	}
	c.Meta.AccountID = to.ID
	path := h.nativeResumePath(c)
	id := c.Meta.ID
	tv.v.open[id] = true
	tv.v.ready = true
	h.mu.Unlock()
	if path == "" || path == source {
		t.Fatal("必須使用app私有rollout副本")
	}
	if b, _ := os.ReadFile(path); string(b) != original {
		t.Fatal("完整rollout不能被節錄")
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接著做"})
	tv.waitItem("Codex接續", func(it map[string]any) bool { return it["kind"] == "Assistant" && htmlHas(it, "收到：接著做") })
	calls := codexCalls(t, log, "thread/resume")
	if len(calls) != 1 || calls[0]["threadId"] != nativeTestSID || calls[0]["path"] != path {
		t.Fatalf("未使用原ID與完整rollout：%v", calls)
	}
	if len(codexCalls(t, log, "thread/start")) != 0 {
		t.Fatal("不應偷偷建立新thread")
	}
	if b, _ := os.ReadFile(homeLog); string(b) != to.ConfigDir {
		h.mu.Lock()
		t.Logf("current account %s, config %s, native home %s", c.Meta.AccountID, h.account(c.Meta.AccountID).ConfigDir, b)
		h.mu.Unlock()
		t.Fatal("必須使用目的帳號CODEX_HOME")
	}
	if b, _ := os.ReadFile(source); string(b) != original {
		t.Fatal("來源rollout不能被改動")
	}
	if b, _ := os.ReadFile(filepath.Join(to.ConfigDir, "auth.json")); string(b) != "destination-private" {
		t.Fatal("不能搬認證")
	}
	h.mu.Lock()
	saved := h.nativeResumePath(c)
	c.Meta.SessionID = newUUID()
	if h.nativeResumePath(c) != "" {
		h.mu.Unlock()
		t.Fatal("舊sidecar不能套到新session")
	}
	c.Meta.SessionID = nativeTestSID
	c.save(h)
	h.mu.Unlock()
	h2 := &Hub{root: h.root}
	if h2.nativeResumePath(c) != saved {
		t.Fatal("重啟後應仍能找精確rollout")
	}
}
func TestNativePreparationMissingMismatchAndSameProfile(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	c, from, to := nativeTestConv(t, h, "Claude")
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err != nil {
		t.Fatal("沒有原生檔應交完整archive")
	}
	source := claudeTranscriptPath(from.ConfigDir, nativeTestSID, c.workDir(h))
	nativeTestWrite(t, source, nativeClaudeFixture(newUUID()))
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err == nil {
		t.Fatal("session不符不得複製")
	}
	nativeTestWrite(t, source, nativeClaudeFixture(nativeTestSID))
	to.ConfigDir = from.ConfigDir
	if ok, err := h.prepareClaudeCodexResume(c, from, to); !ok || err != nil {
		t.Fatal("同profile應可直接嘗試resume", err)
	}
	to.Provider = "Codex"
	if ok, _ := h.prepareClaudeCodexResume(c, from, to); ok {
		t.Fatal("跨代理不能嘗試同session")
	}
}

func TestNativeTransferRejectsDestinationSymlinkAndCodexAmbiguity(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	c, from, to := nativeTestConv(t, h, "Claude")
	nativeTestWrite(t, claudeTranscriptPath(from.ConfigDir, nativeTestSID, c.workDir(h)), nativeClaudeFixture(nativeTestSID))
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(to.ConfigDir, "projects")); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err == nil {
		t.Fatal("不能穿過目的projects symlink寫入其他資料夾")
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Fatal("拒絕時不寫入連結目的")
	}
	for _, folder := range []string{"sessions", "archived_sessions"} {
		nativeTestWrite(t, filepath.Join(from.ConfigDir, folder, "rollout-"+nativeTestSID+".jsonl"), "{}\n")
	}
	if nativeFindCodexRollout(from.ConfigDir, nativeTestSID) != "" {
		t.Fatal("同ID多份rollout不能猜哪一份最新")
	}
}
func TestNativeSnapshotRetentionAndFailedRecord(t *testing.T) {
	root := t.TempDir()
	var files []string
	for i := 0; i < 8; i++ {
		path := filepath.Join(root, fmt.Sprintf("snapshot-%d.jsonl", i))
		nativeTestWrite(t, path, "{}\n")
		files = append(files, path)
	}
	nativePruneSnapshots(root, files[0], files[1])
	entries, _ := os.ReadDir(root)
	if len(entries) != 4 {
		t.Fatalf("快照不應無限增加：%d", len(entries))
	}
	for _, p := range files[:2] {
		if _, err := os.Stat(p); err != nil {
			t.Fatal("目前與前一份來源不能刪", err)
		}
	}
	if err := nativeWriteRecord(filepath.Join(root, "missing", "record.json"), nativeResumeRecord{}); err == nil {
		t.Fatal("側存失敗必須回報錯誤")
	}
}

// acctfake 的預設防線會清掉 profile；這個 opt-in 僅給已知假 CLI，而且每個指定路徑都須在系統暫存目錄內。
func nativeFakeProfilesSafe() bool {
	if os.Getenv("MYRIAGENT_FAKE_NATIVE_PROFILES") != "1" {
		return false
	}
	mode := os.Getenv("MYRIAGENT_FAKE_CLI")
	if mode != "claudeops" && mode != "codex" {
		return false
	}
	root, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return false
	}
	for _, key := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME"} {
		path := os.Getenv(key)
		if path == "" {
			continue
		}
		resolved, e := filepath.EvalSymlinks(path)
		if e != nil {
			return false
		}
		rel, e := filepath.Rel(root, resolved)
		if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	return true
}

func TestNativeFakeProfileGuardRejectsRealOrUnknownTargets(t *testing.T) {
	t.Setenv("MYRIAGENT_FAKE_NATIVE_PROFILES", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MYRIAGENT_FAKE_CLI", "claudeops")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("GROK_HOME", "")
	if !nativeFakeProfilesSafe() {
		t.Fatal("明確暫存profile應可測試")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/")
	if nativeFakeProfilesSafe() {
		t.Fatal("不可讓假CLI寫真實profile路徑")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("MYRIAGENT_FAKE_CLI", "unknown")
	if nativeFakeProfilesSafe() {
		t.Fatal("未知模式不應略過清除環境的防線")
	}
}

func TestNativeClaudeProfileMismatchUsesArchive(t *testing.T) {
	h, _ := newTestHub(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	h.mu.Lock()
	defer h.mu.Unlock()
	c, from, to := nativeTestConv(t, h, "Claude")
	from.ConfigDir = ""
	from.IsSystemDefault = true
	if ok, err := h.prepareClaudeCodexResume(c, from, to); ok || err != nil {
		t.Fatal("resolver與launch不同時不可聲稱有原生續接資料")
	}
}

func TestNativeCodexReturnedRolloutPathTracksCurrentProfile(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	c, from, _ := nativeTestConv(t, h, "Codex")
	if err := os.MkdirAll(h.convDir(c.Meta.ID), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(from.ConfigDir, "sessions", "rollout-"+nativeTestSID+".jsonl")
	nativeTestWrite(t, path, "{\"type\":\"session_meta\",\"payload\":{\"id\":\""+nativeTestSID+"\"}}\n")
	h.rememberNativeCodexRollout(c, map[string]any{"thread": map[string]any{"id": nativeTestSID, "path": path}})
	if got := h.nativeResumePath(c); got != path {
		t.Fatal("未追蹤CLI實際繼續寫入的rollout", got)
	}
	unrelated := filepath.Join(from.ConfigDir, "auth.json")
	nativeTestWrite(t, unrelated, "private")
	h.rememberNativeCodexRollout(c, map[string]any{"thread": map[string]any{"id": nativeTestSID, "path": unrelated}})
	if h.nativeResumePath(c) != path {
		t.Fatal("不得接受認證檔作為rollout")
	}
}
