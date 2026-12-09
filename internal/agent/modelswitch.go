package agent

import (
	"context"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// 安全機制把對話換到別的模型（Claude 的 model_refusal_fallback；web-protocol 的 Header.modelSwitch、modelSwitchBack；
// C# AgentHub.ModelRefusal.cs、ClaudeEventRules.RefusalFallback）：CLI 攔下一則回覆之後整個對話改用接手的模型，
// 加一則提示、撤回的回覆從對話拿掉，輸入框上方常駐一行直到換回來（換回鈕、自己選模型、程序重開、實際的回覆又是原本的模型）。
// 只在記憶體：換過去的是活著的那個 CLI 程序，程序重開就照對話設定的模型

// modelSwitchState：original 是原本的模型（CLI 給的完整名稱），fallback 是接手的模型
type modelSwitchState struct {
	original string
	fallback string
}

func init() {
	registerCommand("modelSwitchBack", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			h.modelSwitchBack(v, c)
		}
	})
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) { c.msgItems, c.uuidMsg = nil, nil })
}

var modelIDRe = regexp.MustCompile(`^claude-([a-z]+)-(\d{1,2})(?:-(\d{1,2}))?(?:-\d{8})?(?:\[[^\]]*\])?$`)

// modelLabel：模型的顯示名稱：「claude-fable-5-2」→「Fable 5.2」；不是這種樣子的照原文，沒有是「原本的模型」
func modelLabel(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "原本的模型"
	}
	m := modelIDRe.FindStringSubmatch(id)
	if m == nil {
		return id
	}
	version := m[2]
	if m[3] != "" {
		version += "." + m[3]
	}
	r := []rune(m[1])
	r[0] = unicode.ToUpper(r[0])
	return string(r) + " " + version
}

// sameModel：同一個模型（不看 [1m] 這類視窗的後綴與大小寫）
func sameModel(a, b string) bool {
	bare := func(s string) string {
		t := strings.TrimSpace(s)
		if i := strings.IndexByte(t, '['); i > 0 {
			return t[:i]
		}
		return t
	}
	return strings.EqualFold(bare(a), bare(b))
}

func refusalCategory(cat string) string {
	switch cat {
	case "":
		return ""
	case "cyber":
		return "（類別：資安）"
	case "bio":
		return "（類別：生物）"
	}
	return "（類別：" + cat + "）"
}

// refusalNotice：model_refusal_fallback 的提示、是不是整個對話換過去、是不是換回原本的
func refusalNotice(msg map[string]any) (head string, switched, reverted bool, fallback, original string) {
	original, fallback = str(msg, "original_model"), str(msg, "fallback_model")
	reverted = str(msg, "direction") == "revert"
	session := str(msg, "scope") != "local"
	label := func(m string) string {
		if m != "" {
			return modelLabel(m)
		}
		return "另一個模型"
	}
	why := refusalCategory(str(msg, "api_refusal_category"))
	switch {
	case reverted:
		o := ""
		if original != "" {
			o = " " + modelLabel(original)
		}
		head = "Claude 已換回原本的模型" + o
	case session:
		orig := "選定的模型"
		if original != "" {
			orig = modelLabel(original)
		}
		head = "Claude 的安全機制攔下了這次回覆" + why + "，改用 " + label(fallback) + " 接著回答（原本是 " + orig + "）。" +
			"這種判斷偶爾會誤攔一般的程式或資安工作；之後的回覆也是接手的模型，桌面版按輸入框上方的「換回」可以換回去"
	default:
		head = "Claude 的安全機制攔下了子代理或旁支提問的回覆" + why + "，那一次改用 " + label(fallback) + " 回答，對話本身的模型沒有變"
	}
	switched = session && !reverted && fallback != ""
	return
}

// retractedUuids：model_refusal_fallback 的 retracted_message_uuids、assistant 的 supersedes
func retractedUuids(v any) []string {
	var out []string
	arr, _ := v.([]any)
	for _, x := range arr {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// observeModelEvents：看 CLI 的安全機制換模型事件與回覆的模型（observeClaude 呼叫；持有 h.mu）
func (h *Hub) observeModelEvents(c *Conv, msg map[string]any) {
	switch str(msg, "type") {
	case "assistant":
		if isSubagent(msg) {
			return
		}
		// 這則取代了之前的訊息（工具呼叫讀不懂而重答、安全機制改用別的模型）：先把被取代的拿掉
		h.retract(c, retractedUuids(msg["supersedes"]))
		if m, _ := msg["message"].(map[string]any); m != nil {
			if u := str(msg, "uuid"); u != "" && str(m, "id") != "" {
				if c.uuidMsg == nil {
					c.uuidMsg = map[string]string{}
				}
				c.uuidMsg[u] = str(m, "id")
			}
			// 主對話的回覆實際是哪個模型：不是接手的那個，就表示換回來了
			if model := str(m, "model"); model != "" && c.modelSwitch != nil && !sameModel(model, c.modelSwitch.fallback) {
				c.modelSwitch = nil
				c.dirtyHeader = true
			}
		}
	case "system":
		switch str(msg, "subtype") {
		case "model_refusal_fallback":
			h.retract(c, retractedUuids(msg["retracted_message_uuids"]))
			head, switched, reverted, fallback, original := refusalNotice(msg)
			c.notice(h, "", head)
			if reverted {
				c.modelSwitch = nil
			} else if switched {
				// 接手的模型又被攔、再換一個：「換回」仍是最早的那個
				orig := original
				if c.modelSwitch != nil {
					orig = c.modelSwitch.original
				}
				c.modelSwitch = &modelSwitchState{original: orig, fallback: fallback}
				log.Printf("對話 %s 被安全機制換到 %s（原本 %s）", c.Meta.ID, fallback, original)
			}
			c.dirtyHeader = true
		case "model_refusal_no_fallback":
			c.notice(h, "", "Claude 的安全機制攔下了這次回覆"+refusalCategory(str(msg, "api_refusal_category"))+"，沒有可以接手的模型，這次停在這裡。可以換個說法再問，或先換別的模型")
		}
	}
}

// retract：撤回這些訊息畫出來的回覆與思考（不認得的略過）
func (h *Hub) retract(c *Conv, uuids []string) {
	for _, u := range uuids {
		msgID, ok := c.uuidMsg[u]
		if !ok {
			continue
		}
		delete(c.uuidMsg, u)
		for _, id := range c.msgItems[msgID] {
			if it := c.item(id); it != nil && (it.Kind == "Assistant" || it.Kind == "Thinking") {
				h.removeItem(c, it)
			}
		}
		delete(c.msgItems, msgID)
	}
}

// afterClaude：一則訊息交給共用流程之後：記下這則新畫出來的回覆與思考屬於哪則訊息（撤回時要找）
func (h *Hub) afterClaude(c *Conv, msg map[string]any, itemsBefore int) {
	if isSubagent(msg) || itemsBefore > len(c.Items) {
		return
	}
	msgID := ""
	switch str(msg, "type") {
	case "stream_event":
		msgID = c.curMessage
	case "assistant":
		if m, _ := msg["message"].(map[string]any); m != nil {
			msgID = str(m, "id")
		}
	}
	if msgID == "" {
		return
	}
	for _, it := range c.Items[itemsBefore:] {
		if it.Kind == "Assistant" || it.Kind == "Thinking" {
			if c.msgItems == nil {
				c.msgItems = map[string][]string{}
			}
			c.msgItems[msgID] = append(c.msgItems[msgID], it.ID)
		}
	}
}

// renderModelSwitch：標頭的 modelSwitch：{from, to}（顯示用的名稱）；沒換過、程序不在是 nil
func (c *Conv) renderModelSwitch() any {
	if c.modelSwitch == nil || c.sess == nil {
		return nil
	}
	return map[string]any{"from": modelLabel(c.modelSwitch.original), "to": modelLabel(c.modelSwitch.fallback)}
}

// modelSwitchBack：換回對話設定的模型（modelSwitchBack）：活著的程序立即改用（set_model）
func (h *Hub) modelSwitchBack(v *View, c *Conv) {
	cur := c.modelSwitch
	if cur == nil || c.switchingBack || c.sess == nil || !c.sess.Alive() {
		return
	}
	c.switchingBack = true
	sess, model, convID := c.sess, c.Meta.Model, c.Meta.ID
	go func() {
		var m any = model
		if model == "" || model == "default" {
			m = nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := sess.Control(ctx, map[string]any{"subtype": "set_model", "model": m})
		h.mu.Lock()
		defer h.mu.Unlock()
		defer h.kick()
		live := h.convs[convID]
		if live == nil {
			return
		}
		live.switchingBack = false
		if err != nil {
			log.Printf("換回原本的模型失敗：%v", err)
			h.toastLevel(v, "沒有換回原本的模型：Claude 沒有回應，或程序已經結束（下一則訊息會照對話設定的模型）", "error")
			return
		}
		if live.modelSwitch == cur {
			live.modelSwitch = nil
			live.dirtyHeader = true
		}
	}()
}
