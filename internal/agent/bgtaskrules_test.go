package agent

import (
	"strings"
	"testing"
)

func TestBgTaskKeyShape(t *testing.T) {
	k := bgTaskKey(bgTool{ToolName: "執行指令", Title: "npm test"})
	if len(k) != 13 || k[0] != 't' {
		t.Fatalf("key：%q", k)
	}
	// 只看工具名稱與一行摘要（多行的標題取第一個非空行）
	if k != bgTaskKey(bgTool{ToolName: "執行指令", Title: "\n npm test \nmore", Detail: "x", TaskID: "a"}) {
		t.Fatal("key 應該只由工具名稱與一行摘要決定")
	}
	if k == bgTaskKey(bgTool{ToolName: "子代理", Title: "npm test"}) {
		t.Fatal("工具名稱不同 key 要不同")
	}
}

func TestExplainBgCommandOrder(t *testing.T) {
	cases := map[string]string{
		"npm run dev":                     "啟動開發伺服器",
		"tail -f app.log":                 "持續監看",
		"go test ./... && sleep 5":        "執行測試", // 測試與等待並存算測試
		"npm run build":                   "建置專案",
		"brew install jq":                 "安裝或還原套件",
		"rsync -a a b":                    "部署或上傳",
		"sleep 30":                        "等待一段時間",
		"curl https://example.com":        "下載或連到網路服務",
		"python3 scripts/run_report.py x": "執行腳本 run_report.py",
		"echo hi":                         "在背景執行指令",
	}
	for cmd, want := range cases {
		if got := explainBgCommand(cmd); !strings.Contains(got, want) {
			t.Errorf("%q → %q，要含 %q", cmd, got, want)
		}
	}
}

func TestDescribeBackgroundKinds(t *testing.T) {
	d := describeBackground(bgTool{ToolName: "子代理", ToolKind: "agent", Title: "整理文件", Detail: " 請整理 "})
	if !strings.Contains(d.Explain, "「整理文件」") || d.Content != "請整理" || d.ContentLabel != "交代給子代理的工作" {
		t.Fatalf("agent：%+v", d)
	}
	d = describeBackground(bgTool{ToolName: "Monitor", ToolKind: "other", Title: "tail log"})
	if !strings.HasPrefix(d.Explain, "持續監看「tail log」的輸出") || d.ContentLabel != "內容" {
		t.Fatalf("monitor：%+v", d)
	}
	d = describeBackground(bgTool{ToolName: "排程", ToolKind: "other"})
	if !strings.HasPrefix(d.Explain, "排定的計時或排程") {
		t.Fatalf("schedule：%+v", d)
	}
	// Claude 的指令卡：說明＋空行＋指令；空行後第一行等於一行摘要才拆
	note, cmd := splitBgCommand("等測試\n\nnpm test\n--flag", "npm test")
	if note != "等測試" || cmd != "npm test\n--flag" {
		t.Fatalf("split：%q %q", note, cmd)
	}
	note, cmd = splitBgCommand("a\n\nb", "zzz")
	if note != "" || cmd != "a\n\nb" {
		t.Fatalf("split 對不上：%q %q", note, cmd)
	}
}

func TestBgViewDedupeLimitAndStart(t *testing.T) {
	var tools []bgTool
	var starts []int64
	for i := 0; i < 7; i++ {
		tools = append(tools, bgTool{ToolName: "執行指令", Title: "job" + string(rune('a'+i)), StopID: "s"})
		starts = append(starts, int64(1000-i)) // 最後一個（列不下的）最早
	}
	tools = append(tools, bgTool{ToolName: "執行指令", Title: "joba"}) // 重複的說明
	starts = append(starts, 500)                                   // 更早：套到 joba 上
	v := bgView(8, tools, starts, 0)
	tasks := v["tasks"].([]map[string]any)
	if len(tasks) != bgMaxTasks {
		t.Fatalf("最多列 %d 個：%d", bgMaxTasks, len(tasks))
	}
	if v["count"] != 8 {
		t.Fatalf("count：%v", v["count"])
	}
	if tasks[0]["startedAt"] != int64(500) {
		t.Fatalf("同一個說明開始時間取最早：%v", tasks[0]["startedAt"])
	}
	if v["startedAt"] != int64(500) {
		t.Fatalf("外層 startedAt：%v", v["startedAt"])
	}
	if bgView(0, tools, starts, 0) != nil {
		t.Fatal("count 0 要是 nil")
	}
	if v := bgView(1, nil, nil, 77); v["startedAt"] != int64(77) {
		t.Fatalf("沒有對到工具時用 since：%v", v["startedAt"])
	}
}

func TestBgStoppedNoticeAndTaskOutput(t *testing.T) {
	one := []bgTool{{ToolName: "執行指令", Title: "npm test"}}
	if got := bgStoppedNotice(1, one); got != "已強制停止背景工作：執行指令：npm test（代理不會自動接著處理）。" {
		t.Fatal(got)
	}
	if got := bgStoppedNotice(3, one); got != "已強制停止 3 個背景工作：執行指令：npm test 等（代理不會自動接著處理）。" {
		t.Fatal(got)
	}
	if got := bgStoppedNotice(2, nil); got != "已強制停止 2 個背景工作（代理不會自動接著處理）。" {
		t.Fatal(got)
	}
	if !bgHasTaskOutput("local_bash", "") || !bgHasTaskOutput("monitor_x", "agent") || bgHasTaskOutput("local_agent", "bash") || !bgHasTaskOutput("", "bash") || bgHasTaskOutput("", "agent") {
		t.Fatal("bgHasTaskOutput")
	}
	out, total, trunc := parseTaskOutput(map[string]any{"output": strings.Repeat("字", taskOutputMaxChars+5), "total_bytes": float64(9)})
	if len([]rune(out)) != taskOutputMaxChars || total != 9 || !trunc {
		t.Fatalf("超過上限只留尾端：%d %d %v", len([]rune(out)), total, trunc)
	}
}
