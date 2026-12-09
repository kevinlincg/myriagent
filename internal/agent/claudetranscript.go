package agent

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Claude CLI 逐字稿（<設定資料夾>/projects/<專案資料夾>/<sessionId>.jsonl）的位置與讀取（C# ClaudeStreamRules.ProjectFolderName、
// TranscriptPath、FindTranscript、FindTranscriptElsewhere、ClaudeRewindRules.ReadLines）。回溯、延伸、/goal 都靠它

// 專案資料夾名稱長度上限：超過就被 CLI 截斷再加雜湊（算法不公開，只能比前綴）
const maxProjectFolderNameLength = 200

var claudeNonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// projectFolderName：CLI 存放這個工作資料夾逐字稿的專案資料夾名稱：英數字以外的字元都換成「-」（C:\repo\proj → C--repo-proj）
func projectFolderName(workingDirectory string) string {
	p := workingDirectory
	if len(p) > 3 {
		p = strings.TrimRight(p, `/\`)
	}
	return claudeNonAlnum.ReplaceAllString(p, "-")
}

// isProjectFolderFor：專案資料夾名稱是不是這個工作資料夾的（不分大小寫；名稱過長時只比截斷的前綴）
func isProjectFolderFor(folderName, workingDirectory string) bool {
	expected := projectFolderName(workingDirectory)
	if len(expected) <= maxProjectFolderNameLength {
		return strings.EqualFold(folderName, expected)
	}
	return strings.HasPrefix(strings.ToLower(folderName), strings.ToLower(expected[:maxProjectFolderNameLength]+"-"))
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// claudeTranscriptPath：CLI 放這個 session 逐字稿的位置（依建立 session 時的工作資料夾；不檢查是否存在）
func claudeTranscriptPath(configDir, sessionID, workingDirectory string) string {
	return filepath.Join(configDir, "projects", projectFolderName(workingDirectory), sessionID+".jsonl")
}

// findClaudeTranscript：這個工作資料夾底下這個 session 現有的逐字稿；都沒有回空字串
func findClaudeTranscript(configDir, sessionID, workingDirectory string) string {
	if configDir == "" || !uuidRe.MatchString(sessionID) {
		return ""
	}
	expected := claudeTranscriptPath(configDir, sessionID, workingDirectory)
	if fileExists(expected) {
		return expected
	}
	projects := filepath.Join(configDir, "projects")
	if len(projectFolderName(workingDirectory)) <= maxProjectFolderNameLength {
		return ""
	}
	entries, err := os.ReadDir(projects)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		cand := filepath.Join(projects, e.Name(), sessionID+".jsonl")
		if e.IsDir() && isProjectFolderFor(e.Name(), workingDirectory) && fileExists(cand) {
			return cand
		}
	}
	return ""
}

// findClaudeTranscriptElsewhere：換過工作資料夾時逐字稿還在原來的專案資料夾：找最新的那份（目前資料夾對應的專案資料夾裡有就回空字串）
func findClaudeTranscriptElsewhere(configDir, sessionID, workingDirectory string) string {
	if configDir == "" || !uuidRe.MatchString(sessionID) {
		return ""
	}
	projects := filepath.Join(configDir, "projects")
	if fileExists(filepath.Join(projects, projectFolderName(workingDirectory), sessionID+".jsonl")) {
		return ""
	}
	entries, err := os.ReadDir(projects)
	if err != nil {
		return ""
	}
	newest, newestTime := "", time.Time{}
	for _, e := range entries {
		cand := filepath.Join(projects, e.Name(), sessionID+".jsonl")
		fi, err := os.Stat(cand)
		if !e.IsDir() || err != nil || fi.IsDir() {
			continue
		}
		if isProjectFolderFor(e.Name(), workingDirectory) {
			return ""
		}
		if newest == "" || fi.ModTime().After(newestTime) {
			newest, newestTime = cand, fi.ModTime()
		}
	}
	return newest
}

// workDirVariants：工作資料夾與它解開符號連結後的路徑（CLI 以真實的工作資料夾算專案資料夾名稱，macOS 的 /var → /private/var 就是這樣）
func workDirVariants(wd string) []string {
	out := []string{wd}
	if r, err := filepath.EvalSymlinks(wd); err == nil && r != wd {
		out = append(out, r)
	}
	return out
}

// transcriptFor：這個對話目前的逐字稿（回溯對話、延伸時讀）：延伸出來還沒分支的是原對話逐字稿的副本，否則照設定推算
func (h *Hub) transcriptFor(c *Conv) string {
	a := h.account(c.Meta.AccountID)
	if a == nil || c.Meta.SessionID == "" {
		return ""
	}
	if c.Meta.SessionStarted && c.Meta.ForkSourceTranscript != "" {
		return c.Meta.ForkSourceTranscript
	}
	dir := a.claudeConfigDir()
	for _, wd := range workDirVariants(c.workDir(h)) {
		if p := findClaudeTranscript(dir, c.Meta.SessionID, wd); p != "" {
			return p
		}
	}
	// 換過工作資料夾：逐字稿還在原來的專案資料夾
	for _, wd := range workDirVariants(c.workDir(h)) {
		if p := findClaudeTranscriptElsewhere(dir, c.Meta.SessionID, wd); p != "" {
			return p
		}
	}
	return ""
}

// readTranscriptLines 讀整份逐字稿的行（CLI 還在寫也沒關係）；讀不到回空
func readTranscriptLines(path string) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadString('\n')
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			lines = append(lines, line)
		}
		if err != nil {
			break
		}
	}
	return lines
}

// 回溯對話的分支點
type rewindKind int

const (
	rewindNotFound rewindKind = iota // 逐字稿裡找不到這則（舊的訊息、不是在這個 app 送的）或剛好在壓縮之後：不能回溯對話
	rewindFirst                      // 這則就是第一則：開新的 session
	rewindAt                         // 從 assistantUuid 之後分支
)

type rewindPoint struct {
	kind          rewindKind
	assistantUuid string
}

// findRewindPoint：在逐字稿找到這則使用者訊息（uuid 是送出時給的），沿 parentUuid 往前找最近的 assistant——
// 以 --resume-session-at 它 --fork-session 啟動就是「這則之前」的對話（實測 2.1.310：給使用者訊息本身會連那則一起留著、代理接著回答它）
func findRewindPoint(lines []string, userUuid string) rewindPoint {
	type entry struct{ typ, subtype, parent string }
	entries := map[string]entry{}
	for _, line := range lines {
		if line == "" || line[0] != '{' {
			continue
		}
		var o map[string]any
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		u, ok := o["uuid"].(string)
		if !ok {
			continue
		}
		p, _ := o["parentUuid"].(string)
		entries[u] = entry{str(o, "type"), str(o, "subtype"), p}
	}
	self, ok := entries[userUuid]
	if !ok || self.typ != "user" {
		return rewindPoint{kind: rewindNotFound}
	}
	parent := self.parent
	for guard := 0; guard <= len(entries); guard++ {
		if parent == "" {
			return rewindPoint{kind: rewindFirst}
		}
		e, ok := entries[parent]
		if !ok {
			return rewindPoint{kind: rewindNotFound}
		}
		if e.typ == "assistant" {
			return rewindPoint{kind: rewindAt, assistantUuid: parent}
		}
		// 壓縮的分界（parentUuid 是 null）：前面的內容已經換成摘要，分不出「這則之前」
		if e.typ == "system" && e.subtype == "compact_boundary" {
			return rewindPoint{kind: rewindNotFound}
		}
		parent = e.parent
	}
	return rewindPoint{kind: rewindNotFound}
}

// describeRewindFilesError：CLI 的錯誤 → 給人看的說明
func describeRewindFilesError(err string) string {
	e := strings.TrimSpace(err)
	l := strings.ToLower(e)
	switch {
	case strings.Contains(l, "not enabled"):
		return "這個 Claude 程序沒有開檔案還原點（app 更新之前開的程序）：送一則訊息讓程序重開之後，新的訊息才有還原點"
	case strings.Contains(l, "no file checkpoint"):
		return "這則訊息沒有檔案還原點（app 開始記還原點之前送的訊息）"
	case e == "":
		return "檔案還原不了"
	}
	return e
}
