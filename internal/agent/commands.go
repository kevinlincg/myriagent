package agent

import (
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

// handle 處理網頁送來的一則指令（docs/web-protocol.md 第二節）
func (h *Hub) handle(v *View, msg map[string]any) {
	cmd := str(msg, "cmd")
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	if h.closing || v.closed || interceptCommand(h, v, msg) {
		return
	}
	id := str(msg, "conversationId")
	c := h.convs[id]
	if c != nil && contextHandoffActive(c) {
		switch cmd {
		case "setAccount", "setOption", "setFolder", "resetFolder", "rewind", "forkConversation":
			h.toastLevel(v, "正在交接完整上下文，請稍候再變更對話設定", "error")
			return
		}
	}
	switch cmd {
	case "ready":
		v.mode = orDefault(str(msg, "mode"), "main")
		v.ready = true
		h.sendTo(v, h.initMsg(v, str(msg, "conversationId")))
		for _, f := range afterInitHooks {
			f(h, v)
		}
	case "layout":
		if v.mode == "main" {
			h.settings.Layout = msg["layout"]
			h.saveSettings()
		}
	case "visible":
		v.visible = map[string]bool{}
		ids, _ := msg["conversationIds"].([]any)
		for _, x := range ids {
			if s, ok := x.(string); ok {
				v.visible[s] = true
				if cc := h.convs[s]; cc != nil && cc.unread {
					cc.unread = false
					cc.dirtyList = true
				}
				if cc := h.convs[s]; cc != nil && v.open[s] {
					h.fireConvEvent(convVisible, v, cc)
				}
			}
		}
	case "newConversation":
		if automatic, _ := msg["autoAccount"].(bool); automatic {
			h.newAutoConversation(v, str(msg, "provider"), msg["paneId"])
		} else {
			h.newConversation(v, str(msg, "accountId"), msg["paneId"])
		}
	case "open":
		if c == nil {
			h.sendTo(v, map[string]any{"type": "conversationClosed", "conversationId": id})
			return
		}
		v.open[id] = true
		if c.unread && v.visible[id] {
			c.unread = false
			c.dirtyList = true
		}
		h.sendTo(v, h.conversationMsg(c, nil))
		h.fireConvEvent(convOpened, v, c)
	case "close":
		delete(v.open, id)
		delete(v.visible, id)
		if c != nil && c.Meta.IsDraft && !h.openElsewhere(id, nil) {
			h.discardDraft(c)
		}
	case "loadOlder":
		if c != nil {
			h.sendTo(v, h.olderItems(c, str(msg, "beforeId")))
		}
	case "send":
		if c != nil {
			h.sendWithMode(v, c, str(msg, "text"), str(msg, "sendMode"))
		}
	case "stop":
		if c != nil && c.running {
			c.stopping = true
			c.status = "停止中…"
			c.dirtyHeader = true
			if p := h.provider(c); p != nil {
				p.Stop(h, c)
			}
		}
	case "cancelQueued":
		if c != nil {
			qid := str(msg, "id")
			for i, q := range c.queue {
				if q.ID == qid {
					c.queue = append(c.queue[:i:i], c.queue[i+1:]...)
					c.dirtyComp = true
					break
				}
			}
		}
	case "approve", "approvePlan", "answer", "skipQuestion":
		if c != nil {
			h.respondCard(c, cmd, msg)
		}
	case "rename":
		if c != nil {
			t := strings.TrimSpace(str(msg, "title"))
			if t != "" {
				c.Meta.Title = truncateRunes(t, 80)
				c.changed()
				h.syncAgentSessionTitle(c)
			}
		}
	case "delete":
		if c != nil {
			if stop, _ := msg["stopPrograms"].(bool); stop {
				h.stopConversationPrograms(c)
			}
			h.deleteConversation(c)
		}
	case "setOption":
		if c != nil {
			h.setOption(v, c, str(msg, "key"), str(msg, "value"))
		}
	case "setAccount":
		if c != nil {
			h.setAccount(v, c, str(msg, "accountId"), str(msg, "when"))
		}
	case "setFolder":
		if c != nil {
			h.setFolder(v, c, str(msg, "path"))
		}
	case "resetFolder":
		if c != nil && !c.running {
			c.Meta.CustomFolder, c.Meta.WorkingDirectory = false, ""
			h.restartSession(c)
			c.changed()
			h.fireConvEvent(convFolderChanged, nil, c)
		}
	case "chooseFolder":
		if c != nil {
			go h.chooseFolder(v, c.Meta.ID)
		}
	case "openFolder":
		if c != nil {
			openInFileManager(c.workDir(h))
		}
	// openPath、revealPath：files.go（只開本機路徑、白名單外的只在檔案管理員選取）
	case "openUrl":
		if u := str(msg, "url"); strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
			openInFileManager(u)
		}
	case "setting":
		h.applySetting(v, str(msg, "key"), msg["value"])
	case "setConversationDefault":
		h.setConversationDefault(str(msg, "provider"), str(msg, "key"), msg["value"])
	case "clientError":
		log.Printf("網頁錯誤：%v", msg["message"])
	default:
		if f := commandHandlers[cmd]; f != nil {
			f(h, v, c, msg)
		} else if cmd != "" {
			log.Printf("還沒支援的指令：%s", cmd)
		}
	}
}

// commandHandlers：各功能自己登記的指令（在各自檔案的 init 裡呼叫 registerCommand），不必改上面的 switch。
// 呼叫時持有 h.mu；c 是 msg.conversationId 對到的對話（沒有是 nil）
var commandHandlers = map[string]func(h *Hub, v *View, c *Conv, msg map[string]any){}

func registerCommand(name string, f func(h *Hub, v *View, c *Conv, msg map[string]any)) {
	commandHandlers[name] = f
}

func (h *Hub) initMsg(v *View, popout string) map[string]any {
	m := map[string]any{
		"type": "init", "mode": v.mode, "windowRole": nil, "popoutConversationId": nilIfEmpty(popout),
		"app":            map[string]any{"version": Version, "build": Build, "release": Version + "-" + Build, "commitAt": nil},
		"edition":        "standalone",
		"settings":       h.settingsView(),
		"accounts":       h.accountViews(),
		"conversations":  h.conversationList(),
		"cli":            h.cliViews(),
		"providers":      h.providerViews(),
		"devicesCli":     nil,
		"appUpdate":      nil,
		"layout":         h.settings.Layout,
		"restoredDrafts": []string{},
		"movedIn":        []string{},
		"remote":         nil,
		"syncStarting":   false,
		"tokens":         nil,
		"health":         nil,
		"schedules":      nil,
	}
	for k, f := range initExtras {
		m[k] = f(h, v)
	}
	return m
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func toAnswers(v any) map[string][]string {
	out := map[string][]string{}
	m, _ := v.(map[string]any)
	for k, x := range m {
		arr, _ := x.([]any)
		for _, a := range arr {
			if s, ok := a.(string); ok {
				out[k] = append(out[k], s)
			}
		}
	}
	return out
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ---- 對話 ----

func (h *Hub) pickAccount(id string) *Account {
	if a := h.account(id); a != nil {
		return a
	}
	if a := h.account(h.settings.LastAccount); a != nil {
		return a
	}
	for _, a := range h.accounts {
		if a.status == "ready" {
			return a
		}
	}
	if len(h.accounts) > 0 {
		return h.accounts[0]
	}
	return nil
}

func (h *Hub) newConversation(v *View, accountID string, paneID any) {
	a := h.pickAccount(accountID)
	if a == nil {
		h.toast(v, "還沒有可以用的帳戶")
		return
	}
	d := h.conversationDefault(a.Provider)
	model := "default"
	if d.Model != nil {
		model = *d.Model
	} else if m := h.settings.LastModel[a.ID]; m != "" {
		model = m
	}
	h.openNewConversation(v, a, model, paneID)
}

// 已選定帳戶與模型後建立草稿；不啟動 CLI。
func (h *Hub) openNewConversation(v *View, a *Account, model string, paneID any) {
	d := h.conversationDefault(a.Provider)
	c := &Conv{Meta: ConvMeta{
		ID: newID("c"), AccountID: a.ID, Provider: a.Provider, Title: "新對話", Model: model, Effort: "default",
		Permission: d.Permission, CreatedAt: nowMs(), UpdatedAt: nowMs(), IsDraft: true,
	}}
	c.init()
	h.convs[c.Meta.ID] = c
	v.open[c.Meta.ID] = true
	h.sendTo(v, h.conversationMsg(c, paneID))
	h.fireConvEvent(convOpened, v, c)
}

func (h *Hub) send(v *View, c *Conv, text string) {
	h.sendWithMode(v, c, text, "")
}

func (h *Hub) sendWithMode(v *View, c *Conv, text, mode string) {
	text = strings.TrimRight(text, " \t\r\n")
	if mode != "" && mode != "queue" && mode != "steer" {
		h.rejectSend(v, c, text, "不明的送出方式，請重新選擇")
		return
	}
	if contextHandoffActive(c) || contextSwitchWaiting(c) {
		if mode == "steer" || c.sendBlockedByImport() || strings.TrimSpace(text) == "/clear" {
			h.rejectSend(v, c, text, "正在交接或等待背景工作完成後換帳戶，請稍候再送出")
		} else if strings.TrimSpace(text) != "" || c.hasAttachmentsFor(v) {
			c.queue = append(c.queue, QueuedMessage{ID: newID("q"), Text: text, atts: c.takeAttachmentsFor(v)})
			c.dirtyComp = true
		} else if contextSwitchWaiting(c) {
			h.toastLevel(v, "正在等待背景工作結束後換帳戶；可在帳戶選單取消換帳戶，繼續使用目前帳戶", "info")
		} else {
			h.toastLevel(v, "正在交接完整上下文，完成後會接續佇列", "info")
		}
		return
	}
	if mode == "steer" {
		h.sendExplicitSteer(v, c, text)
		return
	}
	if strings.TrimSpace(text) == "" && !c.hasAttachmentsFor(v) {
		// 空送：佇列暫停時從第一則接著送
		if !c.running && len(c.queue) > 0 {
			next := c.queue[0]
			c.queue = c.queue[1:]
			c.dirtyComp = true
			h.startTurnShown(c, next.Text, next.shown(), next.atts)
		}
		return
	}
	if strings.TrimSpace(text) == "/clear" {
		h.clearConversation(v, c)
		return
	}
	if c.sendBlockedByImport() { // 附件、語音還在處理（attachcmds.go、voicemsg.go）
		h.rejectSend(v, c, text, "附件還在處理中，請稍候")
		return
	}
	if c.Meta.IsDraft {
		c.Meta.IsDraft = false
		c.Meta.Title = titleFrom(text)
		c.Meta.CreatedAt = nowMs()
		if !c.Meta.Ephemeral { // 臨時對話不改一般新對話預設的帳戶
			h.settings.LastAccount = c.Meta.AccountID
			h.saveSettings()
		}
	}
	atts := c.takeAttachmentsFor(v) // 遠端送出保留本機待送附件
	if c.running {
		if mode != "queue" && len(atts) == 0 && h.trySteer(c, text) { // 執行中直接插進這一輪（steer.go）；帶附件的不插
			return
		}
		c.queue = append(c.queue, QueuedMessage{ID: newID("q"), Text: text, atts: atts})
		c.dirtyComp = true
		return
	}
	h.startTurnWith(c, text, atts)
}

func titleFrom(text string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(text), "\n", 2)[0])
	if line == "" {
		return "新對話" // 只有附件、沒有字
	}
	return truncateRunes(line, 40)
}

func (h *Hub) clearConversation(v *View, c *Conv) {
	if c.Meta.IsDraft {
		h.toast(v, "還沒有內容")
		return
	}
	if c.running {
		h.sendTo(v, map[string]any{"type": "sendRejected", "conversationId": c.Meta.ID, "reason": "running"})
		h.toast(v, "執行中不能清除，請先停止")
		return
	}
	if err := h.removeConversationHandoff(c); err != nil {
		h.toastLevel(v, "無法清除舊交接資料："+err.Error(), "error")
		return
	}
	if err := os.Remove(contextHandoffPath(h, c)); err != nil && !os.IsNotExist(err) {
		// 清除未成功就保留交接標記，並盡量還原可讀的包，不能裸送下一則訊息。
		_, rebuildErr := h.buildConversationHandoff(c)
		message := "無法清除交接狀態：" + err.Error()
		if rebuildErr != nil {
			message += "；完整交接資料亦無法重建：" + rebuildErr.Error()
		}
		h.toastLevel(v, message, "error")
		return
	}
	requestedContextSwitches.Delete(c)
	h.restartSession(c)
	c.Meta.SessionID = ""
	c.Meta.SessionStarted = false
	c.Meta.LastTurn = ""
	c.notice(h, "clear", "已清除對話，接下來從頭開始")
	c.changed()
}

// restartSession 關掉目前的程序（下一則訊息以新的設定重開）
func (h *Hub) restartSession(c *Conv) {
	h.closeSession(c)
}

func (h *Hub) deleteConversation(c *Conv) {
	h.restartSession(c)
	delete(h.convs, c.Meta.ID)
	if !c.Meta.IsDraft && !runDeleteHooks(h, c) {
		_ = os.RemoveAll(h.convDir(c.Meta.ID))
	}
	for v := range h.views {
		delete(v.open, c.Meta.ID)
		delete(v.visible, c.Meta.ID)
	}
	h.broadcast(map[string]any{"type": "conversationClosed", "conversationId": c.Meta.ID})
	h.pushConversations()
	h.pushAccounts()
}

func (h *Hub) setOption(v *View, c *Conv, key, value string) {
	if value == "" {
		value = "default"
	}
	switch key {
	case "model":
		c.Meta.Model = value
		h.settings.LastModel[c.Meta.AccountID] = value
		h.saveSettings()
		if p := h.provider(c); p != nil && p.Alive(c) && !p.SetOption(h, c, key, value) {
			h.closeSession(c)
		}
	case "effort":
		c.Meta.Effort = value
		if p := h.provider(c); p != nil && p.Alive(c) && !p.SetOption(h, c, key, value) {
			if c.running {
				h.toast(v, "新的推理強度從下一則訊息開始生效")
			} else {
				h.closeSession(c)
			}
		}
	case "permission":
		if value == "default" {
			value = h.conversationDefault(c.Meta.Provider).Permission
		}
		c.Meta.Permission = value
		if p := h.provider(c); p != nil && p.Alive(c) && !p.SetOption(h, c, key, value) {
			if c.running {
				h.toast(v, "新的權限模式從下一則訊息開始生效")
			} else {
				h.closeSession(c)
			}
		}
	default:
		return
	}
	c.changed()
}

func (h *Hub) setAccount(v *View, c *Conv, accountID string, when ...string) {
	timing := ""
	if len(when) > 0 {
		timing = when[0]
	}
	h.requestContextAccountSwitch(v, c, accountID, timing)
}

func (h *Hub) setFolder(v *View, c *Conv, path string) {
	if c.running {
		h.toast(v, "執行中不能換資料夾")
		return
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		h.toast(v, "找不到這個資料夾："+path)
		return
	}
	c.Meta.CustomFolder, c.Meta.WorkingDirectory = true, path
	h.rememberFolder(path)
	h.restartSession(c)
	c.changed()
	h.fireConvEvent(convFolderChanged, nil, c)
}

func (h *Hub) rememberFolder(path string) {
	list := []string{path}
	for _, p := range h.settings.RecentFolders {
		if p != path && len(list) < 10 {
			list = append(list, p)
		}
	}
	h.settings.RecentFolders = list
	h.saveSettings()
}

// chooseFolder 開系統的選資料夾對話框（macOS：osascript；Linux：zenity）；在 goroutine 上跑，不持有鎖
func (h *Hub) chooseFolder(v *View, convID string) {
	var out []byte
	var err error
	switch runtime.GOOS {
	case "darwin":
		out, err = exec.Command("osascript", "-e", `POSIX path of (choose folder with prompt "選擇工作資料夾")`).Output()
	default:
		out, err = exec.Command("zenity", "--file-selection", "--directory").Output()
	}
	if err != nil {
		return // 取消
	}
	path := strings.TrimRight(strings.TrimSpace(string(out)), "/")
	if path == "" {
		path = "/"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.convs[convID]; c != nil {
		h.setFolder(v, c, path)
	}
	h.kick()
}

func openInFileManager(p string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", p).Start()
	} else {
		_ = exec.Command("xdg-open", p).Start()
	}
}

func revealInFileManager(p string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", "-R", p).Start()
	} else {
		_ = exec.Command("xdg-open", filepath.Dir(p)).Start()
	}
}

func (h *Hub) olderItems(c *Conv, beforeID string) map[string]any {
	end := len(c.Items)
	for i, it := range c.Items {
		if it.ID == beforeID {
			end = i
			break
		}
	}
	start := end - pageSize
	if start < 0 {
		start = 0
	}
	return map[string]any{"type": "olderItems", "conversationId": c.Meta.ID, "beforeId": nilIfEmpty(beforeID), "items": c.Items[start:end], "hasMore": start > 0}
}

func (h *Hub) applySetting(v *View, key string, value any) {
	kind, ok := settingKinds[key]
	if !ok {
		h.toast(v, "這個設定在這一版還不能改："+key)
		return
	}
	switch kind {
	case "bool":
		if _, ok := value.(bool); !ok {
			return
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return
		}
	case "theme":
		if s, _ := value.(string); s != "dark" && s != "light" && s != "system" {
			return
		}
	case "string":
		if value != nil {
			if _, ok := value.(string); !ok {
				return
			}
		}
	}
	if f := settingHooks[key]; f != nil {
		value = f(h, h.setting(key), value)
	}
	h.settings.Values[key] = value
	h.saveSettings()
	h.broadcast(map[string]any{"type": "settings", "settings": h.settingsView()})
}

// settingHooks：各功能在設定改變時要做的事（registerSettingHook 登記；呼叫時持有 h.mu、型別已檢查過）。
// 收到改之前與新的值，回要存的值（可以正規化）
var settingHooks = map[string]func(h *Hub, before, value any) any{}

func registerSettingHook(key string, f func(h *Hub, before, value any) any) { settingHooks[key] = f }

func (h *Hub) setConversationDefault(provider, key string, value any) {
	all, _ := h.settings.Values["conversationDefaults"].(map[string]any)
	if all == nil {
		all = map[string]any{}
	}
	pm, _ := all[provider].(map[string]any)
	if pm == nil {
		pm = map[string]any{}
	}
	pm[key] = value
	all[provider] = pm
	h.settings.Values["conversationDefaults"] = all
	h.saveSettings()
	h.broadcast(map[string]any{"type": "settings", "settings": h.settingsView()})
}

// serveMedia：對話裡的圖片與影片（/media?path=…）。只提供畫面上登記過的本機檔案、白名單格式（同 C# 的 AgentWebView.ServeMedia；mediaallow.go），
// 帶 Range 標頭時回 206（http.ServeContent）
func (h *Hub) serveMedia(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	ct := mediaContentType(p)
	if p == "" || ct == "" || !isLocalPath(p) || !isMediaAllowed(p) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "", fi.ModTime(), f)
}
