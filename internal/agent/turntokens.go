package agent

// 這一輪進行中的 token（C# TurnTokenRules；標頭的 lastTurn、turnLive）：一輪進行中顯示這一輪到目前為止 CLI 即時回報的累計
// （每次模型呼叫的增量加總），還沒收到任何增量時照舊顯示上一輪；一輪結束後是 CLI 回報的這一輪最終用量。
// 同一筆增量也記進側欄的 token 計數與每週 5% 分段（tokens.go 的 recordTokenUsage，第 4 工作）。

type tokenCount struct {
	input, cached, output int64
}

func (t tokenCount) zero() bool { return t.input == 0 && t.cached == 0 && t.output == 0 }

// addTokens：Claude 的一筆用量增量（四個欄位：input、cache_creation、cache_read、output）記到對話的帳戶與這一輪的即時累計
func (h *Hub) addTokens(c *Conv, model string, f [4]int64) {
	d := tokenDelta{Input: f[0] + f[1] + f[2], Cached: f[2], CacheWrite: f[1], Output: f[3]}
	if d.zero() {
		return
	}
	if model == "" && c.Meta.Model != "default" {
		model = c.Meta.Model
	}
	h.recordTokenUsage(c.Meta.AccountID, model, d)
	c.x.turnTokens.input += d.Input
	c.x.turnTokens.cached += d.Cached
	c.x.turnTokens.output += d.Output
	if c.running {
		c.dirtyHeader = true
	}
}

func init() {
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if c.running && !c.x.turnTokens.zero() {
			s := turnTokensText(c.x.turnTokens.input, c.x.turnTokens.output)
			hd.LastTurn = &s
			hd.TurnLive = true
		}
	})
	registerTurnBeginHook(func(h *Hub, c *Conv, user *Item) { c.x.turnTokens = tokenCount{} })
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) { c.x.turnTokens = tokenCount{} })
	// 結束前把側欄的 token 計數寫回（持有 h.mu 時呼叫）
	registerShutdownHook(func(h *Hub) { h.tally().flush() })
}
