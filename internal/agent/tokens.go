package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// token 計數（C# AgentHub.Tokens.cs、TokenTallyStore、TurnTokenRules）：
//   - 側欄帳戶卡：各帳戶每天用掉的 token（usage-tokens.json，本機日期 → 帳戶 → 輸入〔含快取〕、快取讀取、輸出），保留 30 天；
//     init 的 tokens 欄位與 tokens 訊息（變了就送，與其他更新一起合併）。只記這台電腦上 app 經手的對話。
//   - 輸入框下方那一行（Header.lastTurn、turnLive）：一輪進行中顯示這一輪到目前為止即時記到的累計。
// 每一筆用量只記一次：串流的每次呼叫記增量，一輪結束只補 modelUsage 裡串流看不到的（context.go）。

const tokenRetentionDays = 30

type tokenCount struct {
	input, cached, output int64
}

func (t tokenCount) zero() bool { return t.input == 0 && t.cached == 0 && t.output == 0 }

type tokenDay struct {
	Input  int64 `json:"input"`
	Cached int64 `json:"cached"`
	Output int64 `json:"output"`
}

// tokenTally：usage-tokens.json（自己一把鎖：flush 在背景寫檔）
type tokenTally struct {
	mu    sync.Mutex
	path  string
	Days  map[string]map[string]*tokenDay `json:"days"`
	dirty bool                            // 有變動要寫檔
	sent  bool                            // 有變動要送給網頁
	day   string
}

func loadTokenTally(path string) *tokenTally {
	t := &tokenTally{path: path, Days: map[string]map[string]*tokenDay{}}
	if b, err := os.ReadFile(path); err == nil {
		var saved struct {
			Days map[string]map[string]*tokenDay `json:"days"`
		}
		if json.Unmarshal(b, &saved) == nil && saved.Days != nil {
			t.Days = saved.Days
		}
	}
	return t
}

func dayKey(t time.Time) string { return t.Format("2006-01-02") }

// tokenClock 可在測試換掉（本機日期決定記在哪一天）
var tokenClock = time.Now

func (t *tokenTally) add(accountID string, now time.Time, d tokenCount) {
	if accountID == "" || d.zero() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key := dayKey(now)
	accts := t.Days[key]
	if accts == nil {
		accts = map[string]*tokenDay{}
		t.Days[key] = accts
		// 新的一天：丟掉超過保留天數的
		cut := dayKey(now.AddDate(0, 0, -(tokenRetentionDays - 1)))
		for k := range t.Days {
			if k < cut {
				delete(t.Days, k)
			}
		}
	}
	day := accts[accountID]
	if day == nil {
		day = &tokenDay{}
		accts[accountID] = day
	}
	day.Input += max(0, d.input)
	day.Cached += max(0, d.cached)
	day.Output += max(0, d.output)
	t.dirty, t.sent = true, true
}

// sum：某帳戶從 now 往回 days 天（含今天）的合計
func (t *tokenTally) sum(accountID string, now time.Time, days int) tokenCount {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out tokenCount
	for i := 0; i < days; i++ {
		if d := t.Days[dayKey(now.AddDate(0, 0, -i))][accountID]; d != nil {
			out.input += d.Input
			out.cached += d.Cached
			out.output += d.Output
		}
	}
	return out
}

func (t *tokenTally) flush() {
	t.mu.Lock()
	if !t.dirty {
		t.mu.Unlock()
		return
	}
	b, err := json.MarshalIndent(struct {
		Days map[string]map[string]*tokenDay `json:"days"`
	}{t.Days}, "", "  ")
	t.dirty = false
	t.mu.Unlock()
	if err != nil {
		return
	}
	tmp := t.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, t.path)
	}
}

func (h *Hub) tokens() *tokenTally {
	if h.x.tokens == nil {
		h.x.tokens = loadTokenTally(filepath.Join(h.root, "usage-tokens.json"))
	}
	return h.x.tokens
}

// tokensView（docs/web-protocol.md 的 Tokens）
func (h *Hub) tokensView() map[string]any {
	now := tokenClock()
	t := h.tokens()
	accts := map[string]any{}
	ids := make([]string, 0, len(h.accounts))
	for _, a := range h.accounts {
		ids = append(ids, a.ID)
	}
	sort.Strings(ids)
	for _, id := range ids {
		accts[id] = map[string]any{
			"today": countView(t.sum(id, now, 1)),
			"week":  countView(t.sum(id, now, 7)),
			"month": countView(t.sum(id, now, tokenRetentionDays)),
		}
	}
	t.mu.Lock()
	t.day = dayKey(now)
	t.mu.Unlock()
	return map[string]any{"day": dayKey(now), "accounts": accts}
}

func countView(c tokenCount) map[string]any {
	return map[string]any{"input": c.input, "cached": c.cached, "output": c.output}
}

// addTokens：一筆用量增量（四個欄位：input、cache_creation、cache_read、output）記到對話的帳戶與這一輪的即時累計
func (h *Hub) addTokens(c *Conv, f [4]int64) {
	d := tokenCount{input: f[0] + f[1] + f[2], cached: f[2], output: f[3]}
	if d.zero() {
		return
	}
	h.tokens().add(c.Meta.AccountID, tokenClock(), d)
	c.x.turnTokens.input += d.input
	c.x.turnTokens.cached += d.cached
	c.x.turnTokens.output += d.output
	if c.running {
		c.dirtyHeader = true
	}
}

// pushTokensIfChanged：有變動或跨了本機日期才送（flush 的時候呼叫；持有 h.mu）
func (h *Hub) pushTokensIfChanged() {
	t := h.tokens()
	t.mu.Lock()
	send := t.sent || (t.day != "" && t.day != dayKey(tokenClock()))
	t.sent = false
	t.mu.Unlock()
	if send {
		h.broadcast(map[string]any{"type": "tokens", "tokens": h.tokensView()})
	}
}

func init() {
	registerInitField("tokens", func(h *Hub, v *View) any { return h.tokensView() })
	// 合併送出（每 200 ms 看一次有沒有變動），30 秒寫一次檔；結束時寫回
	registerStartHook(func(h *Hub) { h.tokensLoop() })
	// 結束前寫回（convevents.go 的 shutdownHooks：持有 h.mu 時呼叫）
	registerShutdownHook(func(h *Hub) { h.tokens().flush() })
	// 輸入框下方那一行：一輪進行中顯示這一輪到目前為止的即時累計（TurnTokenRules.Shown）
	registerHeaderDecorator(func(h *Hub, c *Conv, hd *Header) {
		if c.running && !c.x.turnTokens.zero() {
			s := turnTokensText(c.x.turnTokens.input, c.x.turnTokens.output)
			hd.LastTurn = &s
			hd.TurnLive = true
		}
	})
	registerTurnBeginHook(func(h *Hub, c *Conv, user *Item) { c.x.turnTokens = tokenCount{} })
	registerTurnEndHook(func(h *Hub, c *Conv, outcome string) { c.x.turnTokens = tokenCount{} })
}

// tokensLoop：合併送出 tokens（每 200 ms 看一次有沒有變動），30 秒寫一次檔；中樞關閉就結束
func (h *Hub) tokensLoop() {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	n := 0
	for range tick.C {
		h.mu.Lock()
		if h.x.closed {
			h.mu.Unlock()
			return
		}
		h.pushTokensIfChanged()
		t := h.tokens()
		h.mu.Unlock()
		if n++; n%150 == 0 {
			t.flush()
		}
	}
}
