package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// 匯入必須只是讀取來源；第一次送訊息要接續原 session，不能只把舊內容畫到新對話。
func TestImportClaudeResumesOriginalSession(t *testing.T) {
	h, tv, log := newOpsHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	work := t.TempDir()
	h.mu.Lock()
	a := h.accounts[0]
	config := a.resolveConfigDir()
	h.mu.Unlock()
	project := filepath.Join(config, "projects", opsNonAlnum.ReplaceAllString(work, "-"))
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(project, importSID+".jsonl")
	original := []byte(importTranscript(work))
	if err := os.WriteFile(source, original, 0600); err != nil {
		t.Fatal(err)
	}
	items := listExternal(t, tv, "resume-claude")
	if len(items) != 1 {
		t.Fatalf("來源清單：%v", items)
	}
	id := importAndWait(t, tv, items[0].(map[string]any)["sourceKey"], "import-resume")
	if got, err := os.ReadFile(source); err != nil || !bytes.Equal(got, original) {
		t.Fatal("匯入不應修改來源逐字稿", err)
	}
	if len(opsLaunches(log)) != 0 {
		t.Fatal("匯入時不應啟動或接續Claude")
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接著整理"})
	tv.waitItem("Claude續接回覆", func(it map[string]any) bool { return it["kind"] == "Assistant" && htmlHas(it, "收到：接著整理") })
	launches := opsLaunches(log)
	if len(launches) != 1 || !importResumeArg(launches[0], "--resume", importSID) || opsHasArg(launches[0], "--session-id") || opsHasArg(launches[0], "--fork-session") {
		t.Fatalf("必須接續原session：%v", launches)
	}
	h.mu.Lock()
	sid := h.convs[id].Meta.SessionID
	folder := h.convs[id].workDir(h)
	h.mu.Unlock()
	if sid != importSID || folder != work {
		t.Fatalf("續接來源變了：%s %s", sid, folder)
	}
	if got, err := os.ReadFile(source); err != nil || !bytes.HasPrefix(got, original) {
		t.Fatal("續接只能附加，不能覆寫原有紀錄", err)
	}
}
func importResumeArg(args []any, flag, value string) bool {
	for i, a := range args {
		if a == flag && i+1 < len(args) && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestImportCodexResumesOriginalThread(t *testing.T) {
	h, tv, log := newCodexTestHub(t)
	tv.send(map[string]any{"cmd": "ready", "mode": "main"})
	items := listExternal(t, tv, "resume-codex")
	if len(items) != 1 {
		t.Fatalf("來源清單：%v", items)
	}
	item := items[0].(map[string]any)
	id := importAndWait(t, tv, item["sourceKey"], "import-resume-codex")
	if len(codexCalls(t, log, "thread/resume")) != 0 || len(codexCalls(t, log, "thread/start")) != 0 {
		t.Fatal("匯入預覽不能開始或續接對話")
	}
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接著整理"})
	tv.waitItem("Codex續接回覆", func(it map[string]any) bool { return it["kind"] == "Assistant" && htmlHas(it, "收到：接著整理") })
	resumes := codexCalls(t, log, "thread/resume")
	if len(resumes) != 1 || resumes[0]["threadId"] != item["sessionId"] {
		t.Fatalf("應以原thread續接：%v", resumes)
	}
	if starts := codexCalls(t, log, "thread/start"); len(starts) != 0 {
		t.Fatalf("匯入後不應建立新的thread：%v", starts)
	}
	h.mu.Lock()
	sid := h.convs[id].Meta.SessionID
	h.mu.Unlock()
	if sid != item["sessionId"] {
		t.Fatalf("續接後換了thread：%s", sid)
	}
}
