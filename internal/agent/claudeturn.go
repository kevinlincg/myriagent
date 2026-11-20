package agent

import (
	"context"
	"time"
)

// Claude 一輪的界線（C# ClaudeAgentSession 的 turnUuid／commandUuids／IsResultForOtherTurn）：每則寫給 CLI 的訊息都帶新的 uuid，
// CLI 以 command_lifecycle（queued／started／completed）回報、以 --replay-user-messages 回送，result 的 user_message_uuid
// 是那一輪開頭那則訊息的 uuid。
//
// 執行中插入（2.1.329 實測）：工具執行中寫入的，CLI 在工具結果之後回送它並 command_lifecycle started、併進同一輪，
// 最後只有一個 result（user_message_uuid 仍是開頭那則）；沒有工具邊界時，CLI 先以開頭那則的 result 結束、接著
// started 插入的那則開下一輪，再一個 result。兩種都算同一輪：這一輪的訊息改成插入的這則，它開始之前到的 result
// （uuid 是看過的另一則）不是這一輪的結尾。

type claudeTurn struct {
	// 這一輪開頭（或最近插入）那則訊息的 uuid；空＝不明（CLI 自己開的一輪）
	uuid string
	// CLI 已開始處理 uuid 那則（command_lifecycle started 或回送）
	started bool
	// 這個程序看過的指令 uuid（result 的 user_message_uuid 是其中另一則時，那個 result 不是這一輪的）
	commands map[string]bool
	order    []string
	// 最近一次插入之前的狀態（取消插入時還原）
	undo *claudeSteerUndo
	// 主對話執行中的工具數（取消插入只在有工具執行中時試）
	toolsRunning map[string]bool
	// 這一輪是閒置時 CLI 自己開的（背景工作完成的通知那一輪）
	cliTurn bool
	// 看到了停止的標記（[Request interrupted by user]）
	interrupted bool
	// 這個程序是分支出來的（回溯、延伸）：system/init 回報的 session id 是新的
	forking bool
}

type claudeSteerUndo struct {
	uuid, prevUUID     string
	prevStarted        bool
	rememberedPrevious bool
}

const maxCommandUUIDs = 256

func (t *claudeTurn) remember(uuid string) {
	if uuid == "" {
		return
	}
	if t.commands == nil {
		t.commands = map[string]bool{}
	}
	if t.commands[uuid] {
		return
	}
	t.commands[uuid] = true
	t.order = append(t.order, uuid)
	for len(t.order) > maxCommandUUIDs {
		delete(t.commands, t.order[0])
		t.order = t.order[1:]
	}
}

// begin：送出一則訊息、開始新的一輪
func (t *claudeTurn) begin(uuid string) {
	t.uuid, t.started, t.undo, t.cliTurn, t.interrupted = uuid, false, nil, false, false
	if t.commands == nil {
		t.commands = map[string]bool{}
	}
	t.toolsRunning = map[string]bool{}
}

// reset：換了程序（或程序沒了）
func (t *claudeTurn) reset() {
	forking := t.forking
	*t = claudeTurn{}
	t.forking = forking
}

// isResultForOtherTurn（ClaudeStreamRules.IsResultForOtherTurn）：只在能確定時才算——這一輪的訊息有 uuid、CLI 還沒開始處理它、
// result 的 user_message_uuid 是看過的另一則。舊版 CLI 沒有這些欄位、對不上的 uuid 一律當成這一輪的結果
func (t *claudeTurn) isResultForOtherTurn(resultUUID string) bool {
	return t.uuid != "" && !t.started && resultUUID != "" && resultUUID != t.uuid && t.commands[resultUUID]
}

// observeClaudeTurn：每一行先更新一輪的界線（呼叫時持有 h.mu）
func (h *Hub) observeClaudeTurn(c *Conv, msg map[string]any) {
	t := &c.x.claude
	switch str(msg, "type") {
	case "command_lifecycle":
		cmd := str(msg, "command_uuid")
		t.remember(cmd)
		if cmd != "" && cmd == t.uuid && str(msg, "state") == "started" {
			t.started = true
		}
	case "user":
		if isSubagent(msg) {
			return
		}
		if replay, _ := msg["isReplay"].(bool); replay {
			if u := str(msg, "uuid"); u != "" && u == t.uuid {
				t.started = true
			}
			return
		}
		m, _ := msg["message"].(map[string]any)
		content, _ := m["content"].([]any)
		for _, b := range content {
			bm, _ := b.(map[string]any)
			if str(bm, "type") == "tool_result" {
				delete(t.toolsRunning, str(bm, "tool_use_id"))
			}
			if str(bm, "type") == "text" && isInterruptMarker(str(bm, "text")) {
				t.interrupted = true
			}
		}
		if s, ok := m["content"].(string); ok && isInterruptMarker(s) {
			t.interrupted = true
		}
	case "assistant":
		if isSubagent(msg) {
			return
		}
		m, _ := msg["message"].(map[string]any)
		content, _ := m["content"].([]any)
		for _, b := range content {
			bm, _ := b.(map[string]any)
			if str(bm, "type") == "tool_use" {
				if t.toolsRunning == nil {
					t.toolsRunning = map[string]bool{}
				}
				t.toolsRunning[str(bm, "id")] = true
			}
		}
	}
}

func isInterruptMarker(s string) bool {
	return len(s) > 0 && (s == "[Request interrupted by user]" || s == "[Request interrupted by user for tool use]")
}

// claudeActivity：閒置時看到這一輪的活動（CLI 自己開的一輪：背景工作完成的通知）
func claudeActivity(msg map[string]any) bool {
	switch str(msg, "type") {
	case "stream_event", "assistant":
		return !isSubagent(msg)
	case "system":
		return str(msg, "subtype") == "init" || str(msg, "subtype") == "status" && str(msg, "status") == "requesting"
	}
	return false
}

// startCliTurn：閒置時 CLI 自己開了一輪（背景工作完成的通知）：標成執行中，畫面才看得出代理在做事、停止送得出去
func (h *Hub) startCliTurn(c *Conv) {
	c.running, c.stopping = true, false
	c.startedAt = nowMs()
	c.status = "處理背景工作的結果…"
	c.x.claude.begin("")
	c.x.claude.cliTurn = true
	c.x.idleSince = 0
	c.x.turnTokens = tokenCount{}
	c.changed()
	c.dirtyComp = true
}

// ---- Provider 的選用介面：插入與取消 ----

func (claudeProvider) SteerMessage(h *Hub, c *Conv, text string, images [][2]string, uuid string) bool {
	if c.sess == nil || !c.sess.Alive() {
		return false
	}
	t := &c.x.claude
	undo := &claudeSteerUndo{uuid: uuid, prevUUID: t.uuid, prevStarted: t.started, rememberedPrevious: t.uuid != "" && !t.commands[t.uuid]}
	if err := c.sess.SendUser(text, uuid, images); err != nil {
		return false
	}
	// 前一則（這一輪開頭那則或上一則插入的）的 result 從此不算這一輪的結尾
	t.remember(t.uuid)
	t.uuid, t.started, t.cliTurn = uuid, false, false
	t.undo = undo
	return true
}

// CancelSteer（cancel_async_message）：只在有工具執行中時試——插入的訊息在工具結果之後才被讀走，回應一定比這一輪的 result 先到；
// 沒有工具在執行時那則排在 result 之後，result 可能在還原之前就到，不試。CLI 說取消了才還原插入之前的狀態
func (claudeProvider) CancelSteer(h *Hub, c *Conv, uuid string, done func(bool)) bool {
	t := &c.x.claude
	if t.undo == nil || t.undo.uuid != uuid || !c.running || c.stopping || c.sess == nil || !c.sess.Alive() ||
		t.uuid != uuid || t.started || len(t.toolsRunning) == 0 {
		return false
	}
	sess := c.sess
	convID := c.Meta.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := sess.Control(ctx, map[string]any{"subtype": "cancel_async_message", "message_uuid": uuid})
		cancelled := err == nil && resp["cancelled"] == true
		if cancelled {
			h.mu.Lock()
			if c := h.convs[convID]; c != nil && c.sess == sess {
				t := &c.x.claude
				if t.undo != nil && t.undo.uuid == uuid && t.uuid == uuid {
					t.uuid, t.started = t.undo.prevUUID, t.undo.prevStarted
					if t.undo.rememberedPrevious {
						delete(t.commands, t.undo.prevUUID)
					}
				}
				t.undo = nil
			}
			h.mu.Unlock()
		}
		done(cancelled)
	}()
	return true
}
