package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Antigravity 工作資料夾的專案層級自訂項（C# AntigravityWorkspaceScanner、AgentHub.AntigravityWorkspace.cs）：
// 唯讀掃描 .agents／_agents／.agent／_agent 的 skills/*/SKILL.md、workflows/*.md、agents/*.md、skills.json、plugins.json，
// 加上全域（~/.gemini/config/agents）與已啟用外掛的 agents/*.md。結果給標頭的斜線指令（Skills／Workflows）與自訂代理清單，
// 讓 setAgent 能在首輪建立前指定 --agent。掃描在背景做、有變化才重送標頭；絕不在持有 h.mu 時碰磁碟。
// 與 C# 的差異：規則檔（rules/*.md 的摘要，DiscoverWorkspaceRules）沒有移植（標頭沒有用到）；重掃的時機是顯示標頭（距上次超過 10 秒）與每輪結束，
// C# 另外在開對話、換資料夾、換帳戶時掃

const (
	agyMaxMarkdown  = 64 * 1024
	agyMaxParents   = 16
	agyRescanPeriod = 10 * time.Second
)

var (
	agyWorkspaceRoots = []string{".agents", "_agents", ".agent", "_agent"}
	agySafeIdentRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/-]*$`)
	agySpaceRunRe     = regexp.MustCompile(`\s+`)
)

// agyBuiltinCommands：agy 內建的工作流程指令（帳戶還沒回報指令清單時的保底）
var agyBuiltinCommands = []Command{
	{Name: "plan", Description: "先分析並擬定逐步實作計畫，確認後再動手"},
	{Name: "grill-me", Description: "透過互動訪談釐清需求細節與設計決策，對齊實作計畫"},
	{Name: "goal", Description: "設定長時間目標，持續徹底執行並驗證直到目標完全達成"},
	{Name: "teamwork", Description: "啟動多個自主子代理分工協作處理大型任務"},
	{Name: "swarm", Description: "將任務拆解並派發給多個平行子代理同時執行"},
	{Name: "boost", Description: "深度思考、多角度策略規劃與嚴格驗證模式"},
	{Name: "learn", Description: "將這次的修正或複雜設定整理成規則供日後對話沿用"},
	{Name: "browser", Description: "使用瀏覽器搜尋網頁或與網頁應用程式互動"},
	{Name: "schedule", Description: "設定單次計時器或定期排程執行指令"},
	{Name: "automation", Description: "設計並建立定期自動執行的背景排程工作"},
	{Name: "run-workflow", Description: "撰寫並執行協調多個子代理的 Python 工作流腳本"},
	{Name: "migrate-agent-settings", Description: "將其他代理的 MCP、技能與規則匯入成單一 Antigravity 外掛"},
	{Name: "migrate-workflows", Description: "將舊版 workflows 自動遷移為新版 SKILL.md 技能"},
	{Name: "compact", Description: "壓縮並摘要目前的對話脈絡，釋放上下文空間"},
}

type agyCustomAgent struct{ Name, Label, Description string }

type agyCustomizations struct {
	Commands []Command
	Agents   []agyCustomAgent
}

func (a agyCustomizations) same(b agyCustomizations) bool {
	if len(a.Commands) != len(b.Commands) || len(a.Agents) != len(b.Agents) {
		return false
	}
	for i := range a.Commands {
		if a.Commands[i] != b.Commands[i] {
			return false
		}
	}
	for i := range a.Agents {
		if a.Agents[i] != b.Agents[i] {
			return false
		}
	}
	return true
}

// ---- 掃描 ----

func scanAgyWorkspace(workDir, agyConfigDir string) agyCustomizations {
	return agyCustomizations{Commands: agyDiscoverCommands(workDir), Agents: agyDiscoverAgents(workDir, agyConfigDir)}
}

func agyIsLink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func agyIsDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// agyWorkspaceChain：工作資料夾往上到 git 根目錄（含）為止，最多 16 層
func agyWorkspaceChain(workDir string) []string {
	cur, err := filepath.Abs(workDir)
	if err != nil {
		return nil
	}
	var out []string
	for depth := 0; depth < agyMaxParents && cur != ""; depth++ {
		out = append(out, cur)
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return out
}

func agyReadHead(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := make([]byte, agyMaxMarkdown)
	n, _ := f.Read(buf)
	return string(buf[:n]), true
}

func agyCleanDescription(raw string, max int) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return truncate(agySpaceRunRe.ReplaceAllString(strings.TrimSpace(raw), " "), max)
}

func agySlashDisabled(fm map[string]string) bool {
	return strings.EqualFold(frontMatterText(fm, "disable-slash-command"), "true") ||
		strings.EqualFold(frontMatterText(fm, "disable_slash_command"), "true") ||
		strings.EqualFold(frontMatterText(fm, "user-invocable"), "false")
}

func agyValidAgentName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 128 && !strings.EqualFold(name, "default") && agySafeIdentRe.MatchString(name)
}

func agyAddCommand(content, fallback string, seen map[string]bool, out *[]Command) {
	fm := parseFrontMatter(content)
	if agySlashDisabled(fm) {
		return
	}
	name := strings.TrimLeft(strings.TrimSpace(firstNonBlank(frontMatterText(fm, "name"), fallback)), "/")
	if name == "" || len(name) > 128 || !agySafeIdentRe.MatchString(name) || seen[strings.ToLower(name)] {
		return
	}
	seen[strings.ToLower(name)] = true
	hint := agyCleanDescription(frontMatterText(fm, "argument-hint"), 80)
	if hint == "" {
		hint = agyCleanDescription(frontMatterText(fm, "argument_hint"), 80)
	}
	*out = append(*out, Command{Name: name, Description: agyCleanDescription(frontMatterText(fm, "description"), 160), ArgumentHint: hint})
}

func agySortedEntries(dir string, wantDir bool) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		if agyIsDir(p) == wantDir {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

func agyScanSkillDirs(skillsDir string, seen map[string]bool, out *[]Command) {
	for _, d := range agySortedEntries(skillsDir, true) {
		agyAddSkill(d, seen, out)
	}
}

func agyAddSkill(dir string, seen map[string]bool, out *[]Command) {
	folder := filepath.Base(dir)
	if folder == "" || folder[0] == '.' || agyIsLink(dir) {
		return
	}
	file := filepath.Join(dir, "SKILL.md")
	if agyIsLink(file) {
		return
	}
	if content, ok := agyReadHead(file); ok {
		agyAddCommand(content, folder, seen, out)
	}
}

func agyScanWorkflowFiles(dir string, seen map[string]bool, out *[]Command) {
	for _, f := range agySortedEntries(dir, false) {
		if !strings.EqualFold(filepath.Ext(f), ".md") {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		if stem == "" || stem[0] == '.' || agyIsLink(f) {
			continue
		}
		if content, ok := agyReadHead(f); ok {
			agyAddCommand(content, stem, seen, out)
		}
	}
}

// agySafeSubpath：agy 1.5.2 的安全規則：skills.json、plugins.json 的路徑必須是工作區內的相對子路徑
// （拒絕絕對路徑、.. 越界、符號連結）
func agySafeSubpath(workspace, rel string) (string, bool) {
	rel = strings.TrimSpace(rel)
	if workspace == "" || rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) || strings.Contains(rel, ":") {
		return "", false
	}
	root := filepath.Clean(workspace)
	full := filepath.Clean(filepath.Join(root, rel))
	if full == root || !strings.HasPrefix(full, root+string(filepath.Separator)) {
		return "", false
	}
	if agyIsDir(full) && agyIsLink(full) {
		return "", false
	}
	return full, true
}

func agyManifestPaths(workspace, manifest, arrayKey string) []string {
	if agyIsLink(manifest) {
		return nil
	}
	text, ok := agyReadHead(manifest)
	if !ok {
		return nil
	}
	var doc any
	if json.Unmarshal([]byte(text), &doc) != nil {
		return nil
	}
	var items []any
	switch x := doc.(type) {
	case []any:
		items = x
	case map[string]any:
		for _, k := range []string{arrayKey, "paths", "items"} {
			if l, ok := x[k].([]any); ok {
				items = l
				break
			}
		}
	}
	var out []string
	for _, it := range items {
		raw := ""
		switch v := it.(type) {
		case string:
			raw = v
		case map[string]any:
			if e, ok := v["enabled"].(bool); ok && !e {
				continue
			}
			if d, ok := v["disabled"].(bool); ok && d {
				continue
			}
			raw = firstNonBlank(str(v, "path"), str(v, "dir"), str(v, "source"))
		}
		if full, ok := agySafeSubpath(workspace, raw); ok && agyIsDir(full) {
			out = append(out, full)
		}
	}
	return out
}

func agyPluginDisabled(dir string) bool {
	for _, rel := range []string{"plugin.json", filepath.Join(".antigravity-plugin", "plugin.json"), filepath.Join(".gemini-plugin", "plugin.json"), filepath.Join(".claude-plugin", "plugin.json")} {
		text, ok := agyReadHead(filepath.Join(dir, rel))
		if !ok {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(text), &obj) == nil {
			if d, ok := obj["disabled"].(bool); ok && d {
				return true
			}
		}
		break
	}
	return false
}

func agyDiscoverCommands(workDir string) []Command {
	var out []Command
	if strings.TrimSpace(workDir) == "" || !filepath.IsAbs(workDir) || !agyIsDir(workDir) {
		return out
	}
	seen := map[string]bool{}
	for _, dir := range agyWorkspaceChain(workDir) {
		for _, rn := range agyWorkspaceRoots {
			root := filepath.Join(dir, rn)
			if !agyIsDir(root) || agyIsLink(root) {
				continue
			}
			agyScanSkillDirs(filepath.Join(root, "skills"), seen, &out)
			agyScanWorkflowFiles(filepath.Join(root, "workflows"), seen, &out)
			for _, sp := range agyManifestPaths(dir, filepath.Join(root, "skills.json"), "skills") {
				if _, err := os.Stat(filepath.Join(sp, "SKILL.md")); err == nil {
					agyAddSkill(sp, seen, &out)
				} else {
					agyScanSkillDirs(sp, seen, &out)
				}
			}
			for _, pd := range agyManifestPaths(dir, filepath.Join(root, "plugins.json"), "plugins") {
				if agyPluginDisabled(pd) {
					continue
				}
				agyScanSkillDirs(filepath.Join(pd, "skills"), seen, &out)
				agyScanWorkflowFiles(filepath.Join(pd, "workflows"), seen, &out)
				agyScanWorkflowFiles(filepath.Join(pd, "commands"), seen, &out)
			}
		}
	}
	return out
}

func agyAgentHidden(fm map[string]string) bool {
	return strings.EqualFold(frontMatterText(fm, "disabled"), "true") || strings.EqualFold(frontMatterText(fm, "hidden"), "true") ||
		strings.EqualFold(frontMatterText(fm, "mainAgent"), "false") || strings.EqualFold(frontMatterText(fm, "main_agent"), "false") ||
		strings.EqualFold(frontMatterText(fm, "mode"), "subagent")
}

func agyAddAgentFile(file, fallback string, seen map[string]bool, out *[]agyCustomAgent) {
	content, ok := agyReadHead(file)
	if !ok {
		return
	}
	fm := parseFrontMatter(content)
	if agyAgentHidden(fm) {
		return
	}
	name := strings.TrimSpace(firstNonBlank(frontMatterText(fm, "name"), fallback))
	if !agyValidAgentName(name) || seen[strings.ToLower(name)] {
		return
	}
	seen[strings.ToLower(name)] = true
	label := name
	if raw := firstNonBlank(frontMatterText(fm, "label"), frontMatterText(fm, "title")); strings.TrimSpace(raw) != "" {
		label = firstNonBlank(truncate(agySpaceRunRe.ReplaceAllString(strings.TrimSpace(raw), " "), 64), name)
	}
	*out = append(*out, agyCustomAgent{Name: name, Label: label, Description: agyCleanDescription(frontMatterText(fm, "description"), 160)})
}

func agyScanAgentFiles(dir string, seen map[string]bool, out *[]agyCustomAgent) {
	if !agyIsDir(dir) || agyIsLink(dir) {
		return
	}
	for _, f := range agySortedEntries(dir, false) {
		if !strings.EqualFold(filepath.Ext(f), ".md") {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		if stem == "" || stem[0] == '.' || strings.EqualFold(stem, "README") || agyIsLink(f) {
			continue
		}
		agyAddAgentFile(f, stem, seen, out)
	}
	for _, d := range agySortedEntries(dir, true) {
		folder := filepath.Base(d)
		md := filepath.Join(d, "agent.md")
		if folder == "" || folder[0] == '.' || agyIsLink(d) || agyIsLink(md) {
			continue
		}
		if _, err := os.Stat(md); err == nil {
			agyAddAgentFile(md, folder, seen, out)
		}
	}
}

func agyScanPluginAgents(customConfig, agyConfigJSON string, seen map[string]bool, out *[]agyCustomAgent) {
	pluginsDir := filepath.Join(customConfig, "plugins")
	if !agyIsDir(pluginsDir) {
		return
	}
	var overrides map[string]bool
	if text, ok := agyReadHead(agyConfigJSON); ok {
		var cfg map[string]any
		if json.Unmarshal([]byte(text), &cfg) == nil {
			if po, ok := cfg["plugins"].(map[string]any); ok {
				overrides = map[string]bool{}
				for k, v := range po {
					switch x := v.(type) {
					case bool:
						overrides[strings.ToLower(k)] = x
					case map[string]any:
						if e, ok := x["enabled"].(bool); ok {
							overrides[strings.ToLower(k)] = e
						}
					}
				}
			}
		}
	}
	for _, d := range agySortedEntries(pluginsDir, true) {
		id := filepath.Base(d)
		if id == "" || id[0] == '.' {
			continue
		}
		if en, ok := overrides[strings.ToLower(id)]; ok {
			if !en {
				continue
			}
		} else if agyPluginDisabled(d) {
			continue
		}
		agyScanAgentFiles(filepath.Join(d, "agents"), seen, out)
	}
}

// agyDiscoverAgents：依載入優先順序：工作資料夾 .agents/agents → 全域 ~/.gemini/config/agents → 已啟用外掛 plugins/*/agents
func agyDiscoverAgents(workDir, agyConfigDir string) []agyCustomAgent {
	var out []agyCustomAgent
	seen := map[string]bool{}
	if strings.TrimSpace(workDir) != "" && filepath.IsAbs(workDir) && agyIsDir(workDir) {
		for _, dir := range agyWorkspaceChain(workDir) {
			for _, rn := range agyWorkspaceRoots {
				root := filepath.Join(dir, rn)
				if !agyIsDir(root) || agyIsLink(root) {
					continue
				}
				agyScanAgentFiles(filepath.Join(root, "agents"), seen, &out)
				for _, pd := range agyManifestPaths(dir, filepath.Join(root, "plugins.json"), "plugins") {
					if !agyPluginDisabled(pd) {
						agyScanAgentFiles(filepath.Join(pd, "agents"), seen, &out)
					}
				}
			}
		}
	}
	if strings.TrimSpace(agyConfigDir) != "" {
		if gemini := filepath.Dir(filepath.Clean(agyConfigDir)); gemini != "" && gemini != "." {
			custom := filepath.Join(gemini, "config")
			agyScanAgentFiles(filepath.Join(custom, "agents"), seen, &out)
			agyScanPluginAgents(custom, filepath.Join(agyConfigDir, "config.json"), seen, &out)
		}
		agyScanAgentFiles(filepath.Join(agyConfigDir, "agents"), seen, &out)
	}
	return out
}

// agyMergeCommands：帳戶層級指令與工作資料夾指令合併（不分大小寫去重；工作資料夾有說明的覆寫非內建的同名指令、補齊缺漏的說明）
func agyMergeCommands(base, ws []Command) []Command {
	if len(ws) == 0 {
		return base
	}
	merged := make([]Command, 0, len(base)+len(ws))
	idx := map[string]int{}
	for _, c := range base {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		if _, dup := idx[strings.ToLower(c.Name)]; dup {
			continue
		}
		idx[strings.ToLower(c.Name)] = len(merged)
		merged = append(merged, c)
	}
	for _, w := range ws {
		if strings.TrimSpace(w.Name) == "" {
			continue
		}
		if i, ok := idx[strings.ToLower(w.Name)]; ok {
			builtin := false
			for _, b := range agyBuiltinCommands {
				builtin = builtin || strings.EqualFold(b.Name, w.Name)
			}
			if w.Description != "" && !builtin {
				merged[i] = w
			} else if merged[i].Description == "" && w.Description != "" {
				merged[i].Description = w.Description
			}
			continue
		}
		idx[strings.ToLower(w.Name)] = len(merged)
		merged = append(merged, w)
	}
	return merged
}

// ---- 快取（背景掃描） ----

type agyWorkspaceEntry struct {
	cust       agyCustomizations
	scannedAt  time.Time
	scanning   bool
	pendingRun bool
}

type agyWorkspaceCache struct {
	mu sync.Mutex // 只保護 m（不拿 h.mu 時也要能讀）
	m  map[string]*agyWorkspaceEntry
}

var agyWorkspaceCaches sync.Map // *Hub → *agyWorkspaceCache

func agyCacheOf(h *Hub) *agyWorkspaceCache {
	c, _ := agyWorkspaceCaches.LoadOrStore(h, &agyWorkspaceCache{m: map[string]*agyWorkspaceEntry{}})
	return c.(*agyWorkspaceCache)
}
