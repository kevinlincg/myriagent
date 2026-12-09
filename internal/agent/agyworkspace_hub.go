package agent

import (
	"strings"
	"time"
)

// Antigravity 工作資料夾自訂項的快取、標頭欄位與 setAgent（C# AgentHub.AntigravityWorkspace.cs）；掃描規則在 agyworkspace.go

func init() {
	// 一輪結束：代理可能新增了 skills、workflows、agents，強制重掃
	registerTurnEndHook(func(h *Hub, c *Conv, _ string) { h.requestAgyScan(c, true) })
}

func agyWorkspaceKey(h *Hub, c *Conv, a *Account) (key, workDir, cfgDir string) {
	workDir = c.workDir(h)
	if a != nil {
		cfgDir = a.resolveConfigDir()
	}
	if strings.TrimSpace(workDir) == "" {
		return "", "", ""
	}
	return cfgDir + "|" + workDir, workDir, cfgDir
}

// requestAgyScan：排程背景掃描這個 Antigravity 對話的工作資料夾與設定資料夾（持有 h.mu；不碰磁碟）
func (h *Hub) requestAgyScan(c *Conv, force bool) {
	if c == nil || c.Meta.Provider != "Antigravity" {
		return
	}
	a := h.account(c.Meta.AccountID)
	if a != nil && a.SafeMode {
		return
	}
	key, wd, cfg := agyWorkspaceKey(h, c, a)
	if key == "" {
		return
	}
	cache := agyCacheOf(h)
	cache.mu.Lock()
	entry := cache.m[key]
	if entry == nil {
		entry = &agyWorkspaceEntry{}
		cache.m[key] = entry
	}
	if entry.scanning {
		if force {
			entry.pendingRun = true
		}
		cache.mu.Unlock()
		return
	}
	fresh := !entry.scannedAt.IsZero() && time.Since(entry.scannedAt) < agyRescanPeriod
	cust := entry.cust
	if !force && fresh {
		cache.mu.Unlock()
		h.validateDraftAgent(c, cust)
		return
	}
	entry.scanning, entry.pendingRun = true, false
	cache.mu.Unlock()
	go h.runAgyScan(key, wd, cfg)
}

func (h *Hub) runAgyScan(key, wd, cfg string) {
	for {
		scanned := scanAgyWorkspace(wd, cfg)
		h.mu.Lock()
		cache := agyCacheOf(h)
		cache.mu.Lock()
		entry := cache.m[key]
		changed := entry.scannedAt.IsZero() || !entry.cust.same(scanned)
		entry.cust, entry.scannedAt, entry.scanning = scanned, time.Now(), false
		again := entry.pendingRun
		entry.pendingRun = false
		if again {
			entry.scanning = true
		}
		cache.mu.Unlock()
		for _, c := range h.convs {
			if c.Meta.Provider != "Antigravity" {
				continue
			}
			a := h.account(c.Meta.AccountID)
			if a != nil && a.SafeMode {
				continue
			}
			if k, _, _ := agyWorkspaceKey(h, c, a); k != key {
				continue
			}
			if reset := h.validateDraftAgent(c, scanned); changed || reset {
				c.dirtyHeader = true
			}
		}
		h.mu.Unlock()
		h.kick()
		if !again {
			return
		}
	}
}

// cachedAgyWorkspace：目前快取的自訂項（不碰磁碟；還沒掃過回空的並排程背景掃描，過了 10 秒會重掃）
func (h *Hub) cachedAgyWorkspace(c *Conv, a *Account) agyCustomizations {
	if a != nil && a.SafeMode {
		return agyCustomizations{}
	}
	key, _, _ := agyWorkspaceKey(h, c, a)
	if key == "" {
		return agyCustomizations{}
	}
	h.requestAgyScan(c, false)
	cache := agyCacheOf(h)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if e := cache.m[key]; e != nil {
		return e.cust
	}
	return agyCustomizations{}
}

// validateDraftAgent：還沒建立 CLI session 的對話若換了資料夾、原本選的自訂代理在新資料夾已不存在，退回預設代理；回傳有沒有重設
func (h *Hub) validateDraftAgent(c *Conv, cust agyCustomizations) bool {
	if c.running || c.Meta.SessionStarted || c.Meta.Agent == "" || c.Meta.Provider != "Antigravity" {
		return false
	}
	for _, a := range cust.Agents {
		if strings.EqualFold(a.Name, c.Meta.Agent) {
			return false
		}
	}
	c.Meta.Agent = ""
	c.needSave = true
	return true
}

// fillAgyHeader：標頭的斜線指令（內建＋工作資料夾的 Skills／Workflows）與自訂代理（持有 h.mu；fillConvOps 呼叫）
func (h *Hub) fillAgyHeader(c *Conv, hd *Header) {
	a := h.account(c.Meta.AccountID)
	cust := h.cachedAgyWorkspace(c, a)
	safe := a != nil && a.SafeMode
	var base []Command
	switch {
	case safe: // 精簡模式不載入 CLI 斜線指令與 Skills
	case a != nil && len(a.commands) > 0:
		base = append(base, a.commands...)
	default:
		base = append(base, agyBuiltinCommands...)
	}
	cmds := agyMergeCommands(base, cust.Commands)
	if !hasCommand(cmds, "clear") {
		cmds = append(cmds, Command{Name: "clear", Description: "清除對話，從頭開始"})
	}
	hd.Commands = cmds
	if safe {
		return
	}
	hd.Agent = orDefault(c.Meta.Agent, "default")
	if len(cust.Agents) > 0 || c.Meta.Agent != "" {
		items := []map[string]any{{"value": "default", "label": "預設", "description": "Antigravity 內建主代理"}}
		for _, x := range cust.Agents {
			items = append(items, map[string]any{"value": x.Name, "label": x.Label, "description": nilIfEmpty(x.Description)})
		}
		hd.Agents = items
	}
}

// setAgyAgent：Antigravity 的自訂主代理：只能在首輪建立 session 前選（啟動時帶 --agent）
func (h *Hub) setAgyAgent(v *View, c *Conv, agent string) {
	if c.running || c.Meta.SessionStarted {
		h.toast(v, "自訂代理只能在送出第一則訊息前選擇；請開新對話再指定代理")
		return
	}
	if a := h.account(c.Meta.AccountID); a != nil && a.SafeMode {
		h.toast(v, "這個帳戶開啟了精簡模式，不載入自訂代理")
		return
	}
	n := normalizeAgent(agent)
	if n != "" && !agyValidAgentName(n) {
		return
	}
	if c.Meta.Agent == n {
		return
	}
	c.Meta.Agent = n
	c.needSave = true
	c.dirtyHeader = true
}

// agyLaunchArgs：agy acp --stdio；新對話且非精簡模式時帶 --agent
func agyLaunchArgs(c *Conv, a *Account) []string {
	args := append([]string{}, agyACPArgs...)
	if !c.Meta.SessionStarted && !(a != nil && a.SafeMode) {
		if n := normalizeAgent(c.Meta.Agent); n != "" && agyValidAgentName(n) {
			args = append(args, "--agent", n)
		}
	}
	return args
}
