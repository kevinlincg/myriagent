package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
)

// 背景工作的純規則（C# 的 BackgroundTaskDetailRules、BackgroundWorkRules）：標頭 background 的內容、「詳細」的說明、停止後的提示。
// 不碰 Hub 狀態，方便單獨測試。

// bgTool 是一個背景工作對到的工具卡（C# 的 AgentBackgroundTool）：開始它的工具的顯示名稱、種類、一行摘要與完整說明
type bgTool struct {
	ToolName string
	ToolKind string
	Title    string
	Detail   string
	TaskID   string // 能以 get_task_output 看輸出的（Claude 的背景指令與 Monitor）
	StopID   string // 能單獨停止的（Claude 的 task_id）
}

// bgMaxTasks：標頭最多列幾個背景工作的說明（數量另外給）
const bgMaxTasks = 5

// bgFirstLine：一行摘要（C# TextRules.FirstLine）：第一個非空白行、去頭尾空白、超過 200 字截斷
func bgFirstLine(text string) string {
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		l = strings.TrimSpace(l)
		if r := []rune(l); len(r) > 200 {
			return string(r[:200]) + "…"
		}
		return l
	}
	return ""
}

// bgTaskKey：標頭 background.tasks[].key（taskDetail 以它找回那一個）：工具名稱＋一行摘要的 SHA-256 前 12 碼（6 位元組），前面加 t
func bgTaskKey(t bgTool) string {
	sum := sha256.Sum256([]byte(t.ToolName + "\n" + bgFirstLine(t.Title)))
	return "t" + hex.EncodeToString(sum[:6])
}

// bgDetail：「詳細」對話框的內容
type bgDetail struct {
	Explain      string
	AgentNote    string // 空字串＝沒有
	Content      string // 空字串＝沒有
	ContentLabel string
}

func blankToEmpty(s string) string { return strings.TrimSpace(s) }

// describeBackground：依工具的種類與說明產生「詳細」的內容
func describeBackground(t bgTool) bgDetail {
	title := bgFirstLine(t.Title)
	switch t.ToolKind {
	case "agent":
		what := "子代理（另一個代理）在背景處理一件工作"
		if title != "" {
			what = "子代理（另一個代理）在背景處理「" + title + "」"
		}
		return bgDetail{Explain: what + "，做完會把結果交給這個對話的代理。", Content: blankToEmpty(t.Detail), ContentLabel: "交代給子代理的工作"}
	case "bash":
		note, command := splitBgCommand(t.Detail, t.Title)
		return bgDetail{Explain: explainBgCommand(command), AgentNote: note, Content: command, ContentLabel: "指令"}
	}
	what := "一件工作"
	if title != "" {
		what = "「" + title + "」"
	}
	var explain string
	switch {
	case t.ToolName == "Monitor":
		explain = "持續監看" + what + "的輸出，有新的事件就通知代理；通常要停止才會結束。"
	case strings.Contains(t.ToolName, "排程") || strings.Contains(t.ToolName, "計時"):
		explain = "排定的計時或排程：時間到了會叫代理處理" + what + "。"
	default:
		explain = "代理以「" + t.ToolName + "」在背景執行" + what + "，完成後代理會接著處理。"
	}
	return bgDetail{Explain: explain, Content: blankToEmpty(t.Detail), ContentLabel: "內容"}
}

// splitBgCommand：指令卡的說明拆成代理寫的說明與指令全文（Claude 的是「description＋空行＋指令」，空行之後的第一行就是一行摘要）；
// 其他整段都是指令。沒有說明時用一行摘要
func splitBgCommand(detail, title string) (note, command string) {
	if strings.TrimSpace(detail) == "" {
		return "", blankToEmpty(title)
	}
	first := bgFirstLine(title)
	if split := strings.Index(detail, "\n\n"); split > 0 && first != "" {
		rest := detail[split+2:]
		if bgFirstLine(rest) == first {
			return blankToEmpty(detail[:split]), strings.TrimSpace(rest)
		}
	}
	return "", strings.TrimSpace(detail)
}

var (
	bgDevServerRe = regexp.MustCompile(`(?i)\b(npm|pnpm|yarn|bun)\s+(run\s+)?(dev|start|serve|preview)\b|\bvite(\s|$)|\bnext\s+(dev|start)\b|\bdotnet\s+(watch|run)\b|\bhttp\.server\b|\buvicorn\b|\bflask\s+run\b|\bng\s+serve\b|\bwebpack(-dev-server|\s+serve)\b|\b(hugo|jekyll)\s+serve|\brails\s+s(erver)?\b|\bdocker(-|\s+)compose\s+up\b|\bnodemon\b|\bhttp-server\b|\bnpx\s+serve\b`)
	bgWatchRe     = regexp.MustCompile(`(?i)\btail\s+(-\w*f|--follow)\b|\bGet-Content\b.*-Wait\b|\bwatch\s|--watch\b|\binotifywait\b`)
	bgTestRe      = regexp.MustCompile(`(?i)\b(dotnet|go|cargo|mvn|gradlew?|deno|bun)\s+test\b|\b(npm|pnpm|yarn)\s+(run\s+)?test|\bpytest\b|\bjest\b|\bvitest\b|\bmocha\b|\bnode\s+--test\b|\bplaywright\s+test\b|\bphpunit\b|\brspec\b|\bctest\b|\bunittest\b`)
	bgBuildRe     = regexp.MustCompile(`(?i)\bdotnet\s+(build|publish|pack|msbuild)\b|\bmsbuild\b|\b(npm|pnpm|yarn|bun)\s+(run\s+)?build\b|\btsc\b|\bcargo\s+build\b|\bgo\s+build\b|\bc?make\b|\bgradlew?\s+(build|assemble)|\bmvn\s+(package|install|compile|verify)\b|\bwebpack\b`)
	bgInstallRe   = regexp.MustCompile(`(?i)\b(npm|pnpm|yarn|bun)\s+(install|i|add|ci)\b|\bpip3?\s+install\b|\buv\s+(pip|sync|add)\b|\bdotnet\s+(restore|tool\s+install)\b|\b(winget|choco|scoop|apt|apt-get|brew)\s+install\b`)
	bgDeployRe    = regexp.MustCompile(`(?i)deploy|\bgit\s+push\b|\bscp\b|\brsync\b|\bnpm\s+publish\b|\bkubectl\s+apply\b|\bterraform\s+apply\b|Publish-`)
	bgWaitRe      = regexp.MustCompile(`(?i)\b(sleep|Start-Sleep)\b|\btimeout\s+/t\b|\buntil\b.*\bdo\b|\bwhile\b.*\b(sleep|Start-Sleep)\b|\bping\s+(-n|-c)\s+\d+`)
	bgNetworkRe   = regexp.MustCompile(`(?i)\b(curl|wget|Invoke-WebRequest|Invoke-RestMethod|iwr|irm)\b|\bgit\s+(clone|fetch|pull)\b`)
	bgScriptRe    = regexp.MustCompile(`(?i)\b(?:python3?|py|node|deno|bun|tsx|ts-node|pwsh|powershell(?:\.exe)?|bash|sh|ruby|php)\b[^;&|]*?\s"?([^\s"]+\.(?:py|js|mjs|cjs|ts|ps1|sh|rb|php))\b`)
)

// explainBgCommand：依指令的樣子寫一句白話的說明（依序比對：開發伺服器、監看、測試、建置、安裝、部署、等待、網路、腳本）。
// 一串指令裡有測試也有等待時算測試：等待通常只是在等別的東西
func explainBgCommand(c string) string {
	switch {
	case bgDevServerRe.MatchString(c):
		return "啟動開發伺服器或其他會一直執行的程式（例如網站的預覽），通常要停止才會結束。"
	case bgWatchRe.MatchString(c):
		return "持續監看檔案或記錄的變化（有改動就重新執行或印出來），通常要停止才會結束。"
	case bgTestRe.MatchString(c):
		return "執行測試，跑完會得到通過或失敗的結果，代理會接著看結果。"
	case bgBuildRe.MatchString(c):
		return "建置專案（編譯、打包），完成後代理會接著處理。"
	case bgInstallRe.MatchString(c):
		return "安裝或還原套件，完成後代理會接著處理。"
	case bgDeployRe.MatchString(c):
		return "部署或上傳到別的地方，完成後代理會接著處理；中途停止可能讓對方停在做到一半的狀態。"
	case bgWaitRe.MatchString(c):
		return "等待一段時間，或反覆檢查某個條件、成立了才結束（輪詢），結束時代理會接著處理。"
	case bgNetworkRe.MatchString(c):
		return "下載或連到網路服務，完成後代理會接著處理。"
	}
	if m := bgScriptRe.FindStringSubmatch(c); m != nil {
		// 檔名取最後一段（路徑分隔符 \ 與 / 都算）
		name := m[1]
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		return "執行腳本 " + filepath.Base(name) + "，完成後代理會接著處理。"
	}
	return "在背景執行指令，完成後代理會接著處理。"
}

// bgNoOutputNote：看不到輸出時的說明（Claude 的背景指令與 Monitor 以 get_task_output 問、Codex 用工具卡收到的輸出，都不走這裡）
func bgNoOutputNote(provider, toolKind string) string {
	switch provider {
	case "Claude":
		if toolKind == "agent" {
			return "子代理沒有即時的輸出，做完時結果會交給代理。"
		}
		return "這個背景工作沒有即時的輸出。"
	case "Codex":
		return "Codex 還沒有送來這個指令的輸出。"
	case "Antigravity":
		return "Antigravity 看不到背景工作執行中的輸出。"
	case "Grok":
		return "Grok 看不到背景工作執行中的輸出。"
	}
	return "這個背景工作沒有即時的輸出。"
}

// bgHasTaskOutput：背景工作看不看得到輸出（get_task_output 只認指令與 Monitor：實測 2.1.310 其他回「no shell or Monitor task with that task_id」）：
// 種類是 local_bash 或含 monitor；CLI 沒給種類時看工具卡是不是指令
func bgHasTaskOutput(taskType, toolKind string) bool {
	if taskType != "" {
		t := strings.ToLower(taskType)
		return strings.HasPrefix(t, "local_bash") || strings.Contains(t, "monitor")
	}
	return toolKind == "bash"
}

// bgLabels：提示與接續訊息列出的背景工作：「執行指令：npm test」（沒有摘要就只有工具名稱），同一個說明只列一次、最多 bgMaxTasks 個
func bgLabels(tools []bgTool) []string {
	var labels []string
	for _, t := range tools {
		name := strings.TrimSpace(t.ToolName)
		if name == "" {
			name = "工具"
		}
		label := name
		if title := bgFirstLine(t.Title); title != "" {
			label = name + "：" + title
		}
		dup := false
		for _, l := range labels {
			if l == label {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		labels = append(labels, label)
		if len(labels) == bgMaxTasks {
			break
		}
	}
	return labels
}

// bgStoppedNotice：使用者強制停止背景工作之後對話裡的提示（noticeKind backgroundTask）。
// count 是停止的背景工作數（全部停止時可能比對到工具的多），tools 是它們之中對到工具的
func bgStoppedNotice(count int, tools []bgTool) string {
	labels := bgLabels(tools)
	head := "已強制停止背景工作"
	if count > 1 {
		head = "已強制停止 " + itoa(count) + " 個背景工作"
	}
	list := ""
	if len(labels) > 0 {
		list = "：" + strings.Join(labels, "、")
		if count > len(labels) {
			list += " 等"
		}
	}
	return head + list + "（代理不會自動接著處理）。"
}

// bgView：標頭的 background {count, startedAt, tasks:[{key, tool, title, startedAt, taskId?, stopId?}]}。
// tools 與 starts（毫秒，同順序，可以比 tools 短）對應；count 小於 1 回 nil。同一個說明只列一次（開始時間取最早的）、最多 bgMaxTasks 個；
// 外層 startedAt 是最早開始的（列不下的也算），都沒有時用 since（0＝不明，回 nil）
func bgView(count int, tools []bgTool, starts []int64, since int64) map[string]any {
	if count < 1 {
		return nil
	}
	tasks := []map[string]any{}
	listed := map[string]map[string]any{}
	var earliest int64
	for i, t := range tools {
		var start int64
		if i < len(starts) {
			start = starts[i]
		}
		if start > 0 && (earliest == 0 || start < earliest) {
			earliest = start
		}
		title := bgFirstLine(t.Title)
		key := t.ToolName + "\n" + title
		if task, dup := listed[key]; dup {
			if cur, _ := task["startedAt"].(int64); task != nil && start > 0 && (cur == 0 || start < cur) {
				task["startedAt"] = start
			}
			continue
		}
		if len(tasks) == bgMaxTasks {
			// 列滿了照樣看完：外層的開始時間要算到列不下的（也要記下這個說明，後面同說明的才不會被當成新的）
			listed[key] = nil
			continue
		}
		item := map[string]any{"key": bgTaskKey(t), "tool": t.ToolName, "title": nil, "startedAt": nil}
		if title != "" {
			item["title"] = title
		}
		if start > 0 {
			item["startedAt"] = start
		}
		if t.TaskID != "" {
			item["taskId"] = t.TaskID
		}
		if t.StopID != "" {
			item["stopId"] = t.StopID
		}
		tasks = append(tasks, item)
		listed[key] = item
	}
	if earliest == 0 {
		earliest = since
	}
	var outer any
	if earliest > 0 {
		outer = earliest
	}
	return map[string]any{"count": count, "startedAt": outer, "tasks": tasks}
}

// bgCompletedTitle：一輪正常結束的通知標題：背景工作還在跑就不是「已完成」（代理回一句「等測試跑完」就結束這一輪）。
// 照樣通知：背景跑的可能是一直不會結束的開發伺服器，代理的回覆使用者要看得到
func bgCompletedTitle(backgroundWork bool) string {
	if backgroundWork {
		return "代理已回覆，背景工作還在執行"
	}
	return "代理已回覆"
}
