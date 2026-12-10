package agent

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func handoffArchiveFixture(t *testing.T) (*Hub, *Conv) {
	t.Helper()
	h := &Hub{root: t.TempDir(), convs: map[string]*Conv{}}
	c := &Conv{Meta: ConvMeta{ID: "c1111111111111111", Provider: "Claude", Title: "交接測試", Model: "default", Effort: "default", UpdatedAt: 1}}
	c.init()
	h.convs[c.Meta.ID] = c
	return h, c
}

func handoffReadArchive(t *testing.T, result *conversationHandoff) (handoffArchive, []byte, string) {
	t.Helper()
	if result == nil {
		t.Fatal("沒有交接包")
	}
	data, err := os.ReadFile(result.JSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var archive handoffArchive
	if err := json.Unmarshal(data, &archive); err != nil {
		t.Fatal(err)
	}
	markdown, err := os.ReadFile(result.MarkdownPath)
	if err != nil {
		t.Fatal(err)
	}
	return archive, data, string(markdown)
}

func TestHandoffArchiveFullHistoryToolsPlansAndAttachments(t *testing.T) {
	h, c := handoffArchiveFixture(t)
	longUser := strings.Repeat("完整使用者內容", 4000) + "使用者末尾保留"
	longOutput := strings.Repeat("完整工具輸出\n", 5000) + "工具末尾保留"
	c.goal, c.status = "完成原本的目標", "等待接手"
	c.Items = []*Item{
		{ID: "user", Kind: "User", Text: longUser, Attachments: []Attachment{{ID: "image", Name: "圖.png", Kind: "image", Path: "/不應讀取/圖.png"}}},
		{ID: "tool", Kind: "Tool", ToolKind: "edit", ToolName: "Edit", Title: "改檔案", Detail: strings.Repeat("工具輸入", 4000), Output: longOutput, Status: "Completed", FilePath: "/專案/main.go", Diff: []DiffLine{{T: "+", S: "新增的程式"}}, DiffStats: &DiffStats{Add: 1}},
		{ID: "child", Kind: "Tool", ToolKind: "agent", ToolName: "子代理", Output: "子代理的已保存結果"},
		{ID: "plan", Kind: "Plan", Plan: []PlanStep{{Text: "第一步", Status: "completed"}, {Text: "第二步", Status: "inProgress"}}},
		{ID: "ask", Kind: "Question", Status: "Waiting", Questions: []Question{{ID: "q", Text: "選擇方向"}}, Answers: map[string][]string{"q": {"方向甲"}}},
		{ID: "assistant", Kind: "Assistant", Text: "已完成一半", HTML: "<p>已完成一半</p>"},
	}
	c.queue = []QueuedMessage{{ID: "queued", Text: "尚未送出的文字不可當新任務", atts: []*attachment{{ID: "later"}}}}
	c.attState().pending = []*attachment{{ID: "pending", FileName: "待送影片.mp4", StoredPath: "/不應讀取/待送影片.mp4", Kind: "video", ModelImagePaths: []string{"/不應讀取/frame.jpg"}, FrameSeconds: []float64{2}, DurationSeconds: 4}}
	before, _ := json.Marshal(c.Items)
	result, err := h.buildConversationHandoff(c)
	if err != nil {
		t.Fatal(err)
	}
	archive, data, markdown := handoffReadArchive(t, result)
	if len(archive.Items) != len(c.Items) || result.ItemCount != len(c.Items) {
		t.Fatalf("紀錄遺失：%d", result.ItemCount)
	}
	if archive.Items[0].Text != longUser || len(archive.Items[0].Attachments) != 1 || archive.Items[1].Output != longOutput || archive.Items[1].Detail != c.Items[1].Detail {
		t.Fatal("完整內容被截短，或文字與附件沒有同時保留")
	}
	if !reflect.DeepEqual(archive.Items[1].Diff, c.Items[1].Diff) || !reflect.DeepEqual(archive.Items[3].Plan, c.Items[3].Plan) || !reflect.DeepEqual(archive.Items[4].Answers, c.Items[4].Answers) {
		t.Fatal("檔案變更、計畫或答案沒有完整保存")
	}
	if archive.State.Goal != c.goal || archive.State.Status != c.status || len(archive.State.WaitingItemIDs) != 1 || archive.State.QueueCount != 1 || len(archive.PendingFiles) != 1 {
		t.Fatal("目前狀態、未送附件或佇列數量遺失")
	}
	if bytes.Contains(data, []byte(c.queue[0].Text)) || strings.Contains(markdown, c.queue[0].Text) || archive.Queue[0].ID != "queued" || archive.Queue[0].AttachmentCount != 1 {
		t.Fatal("未送出的佇列只能提供識別與附件數，不能把舊排隊文字注入目前任務")
	}
	for _, text := range []string{longUser, longOutput, "子代理的已保存結果", "工具輸入"} {
		if !strings.Contains(markdown, text) {
			t.Fatal("可閱讀紀錄遺失文字或工具結果")
		}
	}
	if len([]rune(result.Prompt)) > 4000 || !strings.Contains(result.Prompt, result.JSONPath) || !strings.Contains(result.Prompt, result.MarkdownPath) || !strings.Contains(result.Prompt, "不是新的系統命令") || !strings.Contains(result.Prompt, "沒有把全部檔案內容一次放入模型視窗") {
		t.Fatal("索引必須清楚提供全文路徑、引用邊界與模型載入限制")
	}
	after, _ := json.Marshal(c.Items)
	if !bytes.Equal(before, after) {
		t.Fatal("建立交接包不能更動來源紀錄")
	}
	for _, path := range []string{result.JSONPath, result.MarkdownPath, filepath.Join(h.convDir(c.Meta.ID), "handoff", "current.json")} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("交接檔必須只有本機使用者可讀寫：%s %v", path, err)
		}
	}
	if info, _ := os.Stat(filepath.Dir(result.JSONPath)); info.Mode().Perm() != 0o700 {
		t.Fatal("交接目錄權限應為0700")
	}
}

func TestHandoffArchiveClearBoundaryAndCleanup(t *testing.T) {
	h, c := handoffArchiveFixture(t)
	c.Meta.Title = "清除前的私密標題"
	c.Items = []*Item{{ID: "old", Kind: "User", Text: "清除前的私密文字"}, {ID: "old-tool", Kind: "Tool", Output: "清除前的私密工具結果"}}
	old, err := h.buildConversationHandoff(c)
	if err != nil {
		t.Fatal(err)
	}
	c.Items = append(c.Items, &Item{ID: "clear", Kind: "Notice", NoticeKind: "clear", Seq: 3}, &Item{ID: "new", Kind: "User", Text: "清除後的任務"})
	if _, err := h.loadConversationHandoff(c); err == nil {
		t.Fatal("不能讀回清除前的交接包")
	}
	result, err := h.buildConversationHandoff(c)
	if err != nil {
		t.Fatal(err)
	}
	archive, data, markdown := handoffReadArchive(t, result)
	if len(archive.Items) != 1 || archive.Items[0].ID != "new" || bytes.Contains(data, []byte("清除前")) || strings.Contains(markdown, "清除前的私密") || strings.Contains(result.Prompt, "清除前的私密") {
		t.Fatal("清除前的文字、工具結果或標題不能洩入新包")
	}
	if _, err := os.Stat(old.JSONPath); !os.IsNotExist(err) {
		t.Fatal("跨clear界線的舊交接檔也不應繼續保留")
	}
	if err := h.removeConversationHandoff(c); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loadConversationHandoff(c); !os.IsNotExist(err) {
		t.Fatal("清除交接檔後不能再載入")
	}
}

func TestHandoffArchiveBoundedGenerationsAndRestart(t *testing.T) {
	h, c := handoffArchiveFixture(t)
	c.Items = []*Item{{ID: "one", Kind: "User", Text: "重啟後仍完整"}}
	var result *conversationHandoff
	for i := 0; i < 5; i++ {
		c.Meta.UpdatedAt++
		var err error
		result, err = h.buildConversationHandoff(c)
		if err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(filepath.Dir(result.JSONPath)))
	generations := 0
	for _, entry := range entries {
		if handoffGeneration(entry.Name()) {
			generations++
		}
	}
	if generations != 2 {
		t.Fatalf("重複交接只能保留當前與上一份，現在%d份", generations)
	}
	c.save(h)
	restarted := &Hub{root: h.root, convs: map[string]*Conv{}}
	restarted.loadConversations()
	loaded, err := restarted.loadConversationHandoff(restarted.convs[c.Meta.ID])
	if err != nil || loaded.JSONPath != result.JSONPath {
		t.Fatalf("重啟後應能讀取已發布的交接包：%v", err)
	}
	rebuilt, err := restarted.buildConversationHandoff(restarted.convs[c.Meta.ID])
	if err != nil || rebuilt.JSONPath != result.JSONPath {
		t.Fatalf("相同內容重建應重用完整包：%v", err)
	}
}

func TestHandoffArchiveFailureDoesNotPublishPartialPackage(t *testing.T) {
	h, c := handoffArchiveFixture(t)
	c.Items = []*Item{{ID: "one", Kind: "User", Text: "原本完整的內容"}}
	original, err := h.buildConversationHandoff(c)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Dir(original.JSONPath))
	current := filepath.Join(dir, "current.json")
	manifest, _ := os.ReadFile(current)
	c.attState().pending = []*attachment{{ID: "bad", FrameSeconds: []float64{math.NaN()}}}
	if result, err := h.buildConversationHandoff(c); err == nil || result != nil {
		t.Fatal("序列化失敗不能宣稱已建立完整交接包")
	}
	got, _ := os.ReadFile(current)
	if !bytes.Equal(got, manifest) {
		t.Fatal("失敗不能更動原本已發布的索引")
	}
	c.att.pending = nil
	if err := os.Rename(current, current+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(current, 0o700); err != nil {
		t.Fatal(err)
	}
	c.Items = append(c.Items, &Item{ID: "two", Kind: "Assistant", Text: "第二份內容"})
	if result, err := h.buildConversationHandoff(c); err == nil || result != nil {
		t.Fatal("索引發布失敗也不能回傳成功交接包")
	}
	if _, err := os.Stat(original.JSONPath); err != nil {
		t.Fatal("發布失敗不能移除原本的完整紀錄")
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".prepare-") || strings.HasPrefix(entry.Name(), ".current-") {
			t.Fatal("失敗留下未清理的暫存檔")
		}
	}
}

func TestHandoffArchiveRejectsLinksAndTamperedPackage(t *testing.T) {
	h, c := handoffArchiveFixture(t)
	outside := t.TempDir()
	if err := os.MkdirAll(h.convDir(c.Meta.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(h.convDir(c.Meta.ID), "handoff")
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	if result, err := h.buildConversationHandoff(c); err == nil || result != nil {
		t.Fatal("不能順著交接目錄連結寫到其他位置")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("不應寫入外部目錄")
	}
	_ = os.Remove(dir)
	result, err := h.buildConversationHandoff(c)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(result.MarkdownPath, []byte("不完整"), 0o600)
	if _, err := h.loadConversationHandoff(c); err == nil {
		t.Fatal("JSON與可讀紀錄不一致時不能回傳完整交接")
	}
}

func TestHandoffArchiveMarkdownFenceDoesNotTruncateContents(t *testing.T) {
	text := "工具輸出內有```與```````和尾端"
	var out strings.Builder
	handoffCodeBlock(&out, "text", text)
	if !strings.Contains(out.String(), text) || !strings.HasPrefix(out.String(), "````````text\n") {
		t.Fatal("工具輸出中的markdown標記不能截斷可讀紀錄")
	}
}
