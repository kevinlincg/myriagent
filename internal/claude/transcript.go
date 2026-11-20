package claude

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 逐字稿（CLI 存在 <設定資料夾>/projects/<專案資料夾>/<session id>.jsonl；ClaudeStreamRules 的 ProjectFolderName、TranscriptPath、FindTranscript）

const maxProjectFolderName = 200

var nonAlphanumeric = regexp.MustCompile(`[^a-zA-Z0-9]`)

// ProjectFolderName：CLI 存放這個工作資料夾逐字稿的專案資料夾名稱：英數字以外的字元都換成「-」（/Users/a/proj → -Users-a-proj）。
// CLI 以它自己的 cwd（作業系統給的實際路徑）算：macOS 的 /var、/tmp 是 /private/… 的連結，先解開連結
func ProjectFolderName(workDir string) string {
	p := workDir
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return nonAlphanumeric.ReplaceAllString(p, "-")
}

// ConfigDirOf：帳戶的設定資料夾（空＝預設的 ~/.claude：啟動 CLI 時不帶繼承來的 CLAUDE_CONFIG_DIR，見 buildEnv）
func ConfigDirOf(configDir string) string {
	if configDir != "" {
		return configDir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// TranscriptPath：這個 session 逐字稿推算的位置（不檢查是否存在）
func TranscriptPath(configDir, sessionID, workDir string) string {
	return filepath.Join(ConfigDirOf(configDir), "projects", ProjectFolderName(workDir), sessionID+".jsonl")
}

func isProjectFolderFor(name, workDir string) bool {
	exp := ProjectFolderName(workDir)
	if len(exp) <= maxProjectFolderName {
		return strings.EqualFold(name, exp)
	}
	return strings.HasPrefix(strings.ToLower(name), strings.ToLower(exp[:maxProjectFolderName]+"-"))
}

// FindTranscript：這個工作資料夾底下這個 session 現有的逐字稿；都沒有時找其他專案資料夾（換過工作資料夾，取最新的）；找不到回空字串
func FindTranscript(configDir, sessionID, workDir string) string {
	if sessionID == "" {
		return ""
	}
	exp := TranscriptPath(configDir, sessionID, workDir)
	if _, err := os.Stat(exp); err == nil {
		return exp
	}
	projects := filepath.Join(ConfigDirOf(configDir), "projects")
	dirs, err := os.ReadDir(projects)
	if err != nil {
		return ""
	}
	var newest string
	var newestTime int64
	for _, d := range dirs {
		cand := filepath.Join(projects, d.Name(), sessionID+".jsonl")
		fi, err := os.Stat(cand)
		if err != nil {
			continue
		}
		if isProjectFolderFor(d.Name(), workDir) {
			return cand
		}
		if t := fi.ModTime().UnixNano(); newest == "" || t > newestTime {
			newest, newestTime = cand, t
		}
	}
	return newest
}

// ReadTranscript 讀整份逐字稿的每一筆（JSON 物件）；讀不到回 nil
func ReadTranscript(path string) []map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []map[string]any
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && line[0] == '{' {
			var m map[string]any
			if json.Unmarshal(line, &m) == nil {
				out = append(out, m)
			}
		}
		if err != nil {
			break
		}
	}
	return out
}

// RewindPoint：回溯對話的分支點（ClaudeRewindRules.Find）
type RewindPoint struct {
	Kind          string // "notFound" | "first" | "at"
	AssistantUUID string
}

// FindRewindPoint：在逐字稿找到這則使用者訊息，沿 parentUuid 往前找最近的 assistant——以 --resume-session-at 它 --fork-session
// 啟動就是「這則之前」的對話。這則就是第一則時開新的 session；遇到壓縮的分界（前面已換成摘要）回 notFound
func FindRewindPoint(entries []map[string]any, userUUID string) RewindPoint {
	type entry struct{ typ, subtype, parent string }
	m := map[string]entry{}
	for _, e := range entries {
		u, _ := e["uuid"].(string)
		if u == "" {
			continue
		}
		t, _ := e["type"].(string)
		st, _ := e["subtype"].(string)
		p, _ := e["parentUuid"].(string)
		m[u] = entry{t, st, p}
	}
	self, ok := m[userUUID]
	if !ok || self.typ != "user" {
		return RewindPoint{Kind: "notFound"}
	}
	parent := self.parent
	for guard := 0; guard <= len(m); guard++ {
		if parent == "" {
			return RewindPoint{Kind: "first"}
		}
		e, ok := m[parent]
		if !ok {
			return RewindPoint{Kind: "notFound"}
		}
		if e.typ == "assistant" {
			return RewindPoint{Kind: "at", AssistantUUID: parent}
		}
		if e.typ == "system" && e.subtype == "compact_boundary" {
			return RewindPoint{Kind: "notFound"}
		}
		parent = e.parent
	}
	return RewindPoint{Kind: "notFound"}
}
