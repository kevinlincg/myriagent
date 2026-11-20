package agent

import (
	"context"
	"math"
	"strings"
	"time"
)

// 上下文用量（C# ContextUsageRules、ClaudeStreamParser.RecordMessageUsage、CloseTurnTokens）：Header.context。
//   - used：主對話最近一次 API 呼叫的 message_start／message_delta usage（input＋cache_creation＋cache_read＋output；/compact 的 pre_tokens 就是這個數）
//   - window：result 的 modelUsage[目前的模型].contextWindow；每輪之後以 get_context_usage 補上 CLI 實際採用的視窗（rawMaxTokens）與自動壓縮門檻
//   - 只在記憶體：app 重開、/clear、壓縮之後是 null，等下一次模型呼叫
// 同一份 usage 的增量也記成 token 計數（tokens.go）。

type contextUsage struct {
	used, window, autoCompact int64
	coldResume                map[string]any // get_context_usage 的 coldResumeQuota（{perMillion, minPercent}）
}

// claudeUsage：這個程序的 token 記帳（換程序就重來）
type claudeUsage struct {
	messages  map[string][4]int64 // 訊息 id → 四個欄位（input、cache_creation、cache_read、output）
	models    map[string]string   // 訊息 id → 模型
	model     string              // 主對話最近一則訊息的模型
	counted   [4]int64            // 上一個 result 之後已記的
	lastModel map[string][4]int64 // 上一個 result 的 modelUsage（這個程序的累計）；nil＝還沒有基準
}

var usageKeys = [4]string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens"}

func mergeMessageUsage(before [4]int64, usage map[string]any) [4]int64 {
	var after [4]int64
	for i, k := range usageKeys {
		if v, ok := usage[k].(float64); ok && v >= 0 {
			after[i] = int64(v)
		} else {
			after[i] = before[i]
		}
	}
	return after
}

// callTokens：一次 API 呼叫的上下文大小；輸入三欄都是 0 時不明
func callTokens(f [4]int64) int64 {
	in := f[0] + f[1] + f[2]
	if in <= 0 {
		return 0
	}
	return in + f[3]
}

func contextSeverity(used, window, auto int64) string {
	limit := float64(window)
	if auto > 0 {
		limit = float64(auto)
	}
	if limit <= 0 {
		return "ok"
	}
	r := float64(used) / limit
	switch {
	case r >= 0.95:
		return "max"
	case r >= 0.85:
		return "high"
	case r >= 0.70:
		return "warn"
	}
	return "ok"
}

// contextView（ContextUsageRules.ToView）：用量或視窗不明時 nil
func contextView(u contextUsage) map[string]any {
	if u.used <= 0 || u.window <= 0 {
		return nil
	}
	var auto any
	a := int64(0)
	if u.autoCompact > 0 && u.autoCompact <= u.window {
		a = u.autoCompact
		auto = a
	}
	pct := math.Round(math.Min(100, float64(u.used)*100/float64(u.window))*10) / 10
	return map[string]any{"used": u.used, "window": u.window, "percent": pct, "autoCompactAt": auto, "severity": contextSeverity(u.used, u.window, a)}
}

func (c *Conv) claudeUsage() *claudeUsage {
	u := &c.x.usage
	if u.messages == nil {
		u.messages, u.models = map[string][4]int64{}, map[string]string{}
	}
	return u
}

func init() {
	registerClaudeObserver(func(h *Hub, c *Conv, msg map[string]any) {
		switch str(msg, "type") {
		case "stream_event":
			if isSubagent(msg) {
				return
			}
			ev, _ := msg["event"].(map[string]any)
			u := c.claudeUsage()
			switch str(ev, "type") {
			case "message_start":
				m, _ := ev["message"].(map[string]any)
				id := str(m, "id")
				if model := str(m, "model"); model != "" {
					u.models[id], u.model = model, model
				}
				if usage, ok := m["usage"].(map[string]any); ok {
					h.recordMessageUsage(c, id, usage)
				}
			case "message_delta":
				if usage, ok := ev["usage"].(map[string]any); ok {
					h.recordMessageUsage(c, c.curMessage, usage)
				}
			}
		case "system":
			if str(msg, "subtype") == "compact_boundary" {
				c.x.ctx.used = 0
				c.dirtyHeader = true
			}
		case "result":
			h.closeTurnUsage(c, msg)
		}
	})
	claudeProcessGoneHooks = append(claudeProcessGoneHooks, func(c *Conv) { c.x.usage = claudeUsage{} })
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if c.Meta.IsDraft {
			return
		}
		if v := contextView(c.x.ctx); v != nil {
			hd.Context = v
		}
		if !c.running && c.x.ctx.coldResume != nil && c.Meta.Provider == "Claude" {
			hd.ColdResume = c.x.ctx.coldResume
		}
	})
	// 一輪結束之後問 CLI 實際採用的視窗與自動壓縮門檻（get_context_usage）
	registerClaudeResultHandler(func(h *Hub, c *Conv, msg map[string]any, outcome string) {
		if c.sess == nil {
			return
		}
		sess, convID := c.sess, c.Meta.ID
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			resp, err := sess.Control(ctx, map[string]any{"subtype": "get_context_usage"})
			cancel()
			if err != nil {
				return
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			c := h.convs[convID]
			if c == nil || c.sess != sess {
				return
			}
			if w := num(resp["rawMaxTokens"]); w > 0 {
				c.x.ctx.window = w
			} else if w := num(resp["maxTokens"]); w > 0 {
				c.x.ctx.window = w
			}
			if enabled, ok := resp["isAutoCompactEnabled"].(bool); ok && !enabled {
				c.x.ctx.autoCompact = 0
			} else if a := num(resp["autoCompactThreshold"]); a > 0 {
				c.x.ctx.autoCompact = a
			}
			c.x.ctx.coldResume = nil
			if q, ok := resp["coldResumeQuota"].(map[string]any); ok {
				per, _ := q["percentPerMillionTokens"].(float64)
				minPct, _ := q["minPercent"].(float64)
				if per > 0 && minPct > 0 {
					c.x.ctx.coldResume = map[string]any{"perMillion": per, "minPercent": minPct}
				}
			}
			c.dirtyHeader = true
			h.kick()
		}()
	})
}

// recordMessageUsage：主對話一則訊息的用量更新了：上下文用量換成這次呼叫的大小，比上次多的部分記成 token
func (h *Hub) recordMessageUsage(c *Conv, id string, usage map[string]any) {
	u := c.claudeUsage()
	before := u.messages[id]
	after := mergeMessageUsage(before, usage)
	u.messages[id] = after
	if t := callTokens(after); t > 0 && t != c.x.ctx.used {
		c.x.ctx.used = t
		c.dirtyHeader = true
	}
	var inc [4]int64
	for i := range inc {
		inc[i] = max(0, after[i]-before[i])
		u.counted[i] += inc[i]
	}
	model := u.models[id]
	if model == "" {
		model = u.model
	}
	h.addTokens(c, model, inc)
}

// closeTurnUsage：一輪的 result：視窗取 modelUsage 裡目前模型那一列；modelUsage（這個程序的累計）比上一則 result 多、
// 但串流沒記到的部分補記（子代理、壓縮那次呼叫、CLI 自己的小模型呼叫）。這個程序的第一則 result 沒有基準（--resume 時含恢復的舊用量），只記下基準
func (h *Hub) closeTurnUsage(c *Conv, msg map[string]any) {
	u := c.claudeUsage()
	mu, _ := msg["modelUsage"].(map[string]any)
	if w := modelWindow(mu, u.model); w > 0 && w != c.x.ctx.window {
		if c.x.ctx.window != 0 {
			c.x.ctx.autoCompact = 0 // 換了模型：舊的門檻作廢
		}
		c.x.ctx.window = w
		c.dirtyHeader = true
	}
	if mu != nil {
		totals := map[string][4]int64{}
		for name, v := range mu {
			row, _ := v.(map[string]any)
			totals[name] = [4]int64{num(row["inputTokens"]), num(row["cacheCreationInputTokens"]), num(row["cacheReadInputTokens"]), num(row["outputTokens"])}
		}
		if u.lastModel != nil {
			var extra [4]int64
			for i := 0; i < 4; i++ {
				var inc int64
				for name, t := range totals {
					inc += max(0, t[i]-u.lastModel[name][i])
				}
				extra[i] = max(0, inc-u.counted[i])
			}
			h.addTokens(c, u.model, extra)
		}
		u.lastModel = totals
	}
	u.counted = [4]int64{}
	u.messages, u.models = map[string][4]int64{}, map[string]string{}
}

// modelWindow（ContextUsageRules.ClaudeWindow）：認得的模型找不到時，只有一列有 contextWindow 才用它
func modelWindow(mu map[string]any, model string) int64 {
	if mu == nil {
		return 0
	}
	if model != "" {
		for name, v := range mu {
			if strings.EqualFold(name, model) {
				row, _ := v.(map[string]any)
				return num(row["contextWindow"])
			}
		}
	}
	var found int64
	n := 0
	for _, v := range mu {
		row, _ := v.(map[string]any)
		if w := num(row["contextWindow"]); w > 0 {
			found = w
			n++
		}
	}
	if n == 1 {
		return found
	}
	return 0
}
