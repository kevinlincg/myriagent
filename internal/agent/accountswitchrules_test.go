package agent

import (
	"strings"
	"testing"
	"time"
)

func TestSwitchExhaustedUntil(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour)
	if got := switchExhaustedUntil(&reset, now); !got.Equal(reset) {
		t.Fatalf("重置時間已知：%v", got)
	}
	if got := switchExhaustedUntil(nil, now); !got.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("不知道何時重置：%v", got)
	}
	past := now.Add(-time.Minute)
	if got := switchExhaustedUntil(&past, now); !got.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("重置時間已過：%v", got)
	}
}

func readyCand(id, provider string, order int, ws ...usageWindow) switchCandidate {
	return switchCandidate{id: id, provider: provider, status: "ready", windows: ws, order: order}
}

func TestSwitchChoosePrefersEarliestReset(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	later := usageWindow{Key: usageSessionKey, Percent: 30, ResetsAt: now.Add(4 * time.Hour).UnixMilli()}
	sooner := usageWindow{Key: usageSessionKey, Percent: 60, ResetsAt: now.Add(1 * time.Hour).UnixMilli()}
	cands := []switchCandidate{
		readyCand("cur", "Claude", 0),
		readyCand("late", "Claude", 1, later),
		readyCand("soon", "Claude", 2, sooner),
		readyCand("unknown", "Claude", 3),
	}
	ch := switchChoose("Claude", "cur", "", cands, nil, now, false)
	if ch == nil || ch.id != "soon" {
		t.Fatalf("應該挑重置最早的：%+v", ch)
	}
}

// 變異：候選的過濾不看模型 → 這個測試會紅
func TestSwitchChooseFiltersByModel(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	other := readyCand("b", "Claude", 1)
	other.models = []string{"sonnet"} // 這個帳戶回報過的模型沒有 opus
	if ch := switchChoose("Claude", "cur", "opus", []switchCandidate{readyCand("cur", "Claude", 0), other}, nil, now, false); ch != nil {
		t.Fatalf("不支援這個模型的帳戶不該被挑中：%+v", ch)
	}
	if ch := switchChoose("Claude", "cur", "sonnet", []switchCandidate{readyCand("cur", "Claude", 0), other}, nil, now, false); ch == nil || ch.id != "b" {
		t.Fatalf("支援這個模型的應該被挑中：%+v", ch)
	}
	// 帳戶預設、還沒回報模型清單的都不排除
	other.models = nil
	if ch := switchChoose("Claude", "cur", "opus", []switchCandidate{other}, nil, now, false); ch == nil {
		t.Fatal("沒回報模型清單的帳戶不排除")
	}
}

func TestSwitchChooseSkipsExhaustedUnlessExpired(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	cands := []switchCandidate{readyCand("cur", "Claude", 0), readyCand("b", "Claude", 1)}
	exhausted := map[string]time.Time{"b": now.Add(10 * time.Minute)}
	if ch := switchChoose("Claude", "cur", "", cands, exhausted, now, false); ch != nil {
		t.Fatalf("剛用完的帳戶不該被挑中：%+v", ch)
	}
	if ch := switchChoose("Claude", "cur", "", cands, exhausted, now.Add(11*time.Minute), false); ch == nil || ch.id != "b" {
		t.Fatalf("記憶過期後應該可以挑：%+v", ch)
	}
}

func TestSwitchChooseExcludesBadStatusAndFullUsage(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	full := readyCand("full", "Claude", 1, usageWindow{Key: usageSessionKey, Percent: 100, ResetsAt: now.Add(time.Hour).UnixMilli()})
	locked := readyCand("locked", "Claude", 2, usageWindow{Key: usageSessionKey, Percent: 40, Locked: true})
	out := readyCand("out", "Claude", 3)
	out.status = "notLoggedIn"
	apiKey := readyCand("apikey", "Claude", 4)
	apiKey.status = "apiKey"
	if ch := switchChoose("Claude", "cur", "", []switchCandidate{readyCand("cur", "Claude", 0), full, locked, out, apiKey}, nil, now, false); ch != nil {
		t.Fatalf("用滿、鎖定、未登入、API Key 都不能接手：%+v", ch)
	}
	// 重置時間已過的時間窗先歸零
	stale := readyCand("stale", "Claude", 5, usageWindow{Key: usageSessionKey, Percent: 100, ResetsAt: now.Add(-time.Minute).UnixMilli()})
	if ch := switchChoose("Claude", "cur", "", []switchCandidate{stale}, nil, now, false); ch == nil {
		t.Fatal("重置時間已過的帳戶應該可用")
	}
}

func TestSwitchChooseCrossProviderOnlyWhenAllowed(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	cands := []switchCandidate{readyCand("cur", "Claude", 0), readyCand("codex", "Codex", 1)}
	if ch := switchChoose("Claude", "cur", "opus", cands, nil, now, false); ch != nil {
		t.Fatalf("沒開跨代理備援不該換到別家：%+v", ch)
	}
	if ch := switchChoose("Claude", "cur", "opus", cands, nil, now, true); ch == nil || ch.id != "codex" {
		t.Fatalf("開了跨代理備援應該換到 Codex：%+v", ch)
	}
	// 同種有合格的優先
	cands = append(cands, readyCand("claude2", "Claude", 2))
	if ch := switchChoose("Claude", "cur", "", cands, nil, now, true); ch == nil || ch.id != "claude2" {
		t.Fatalf("同種優先：%+v", ch)
	}
}

func TestSwitchStatusLoginExpired(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	if got := switchStatus("ready", now.Add(-time.Hour).UnixMilli(), now); got != "notLoggedIn" {
		t.Fatalf("登入到期要當未登入：%s", got)
	}
	if got := switchStatus("ready", now.Add(time.Hour).UnixMilli(), now); got != "ready" {
		t.Fatal(got)
	}
	if got := switchStatus("checking", now.Add(-time.Hour).UnixMilli(), now); got != "checking" {
		t.Fatal(got)
	}
}

func TestSwitchAppliesToModelScopedWindows(t *testing.T) {
	opus := usageWindow{Key: usageWeeklyKey + ":Opus"}
	if !switchAppliesToModel(opus, "claude-opus-4-1") || switchAppliesToModel(opus, "sonnet") || !switchAppliesToModel(opus, "default") {
		t.Fatal("模型專屬的每週上限只管名稱含這個模型的對話")
	}
	agyGemini := usageWindow{Key: agyUsageKeyPrefix + "gemini-pro", Label: "Gemini"}
	agy3p := usageWindow{Key: agyUsageKeyPrefix + "3p", Label: "Claude/GPT"}
	if switchAppliesToModel(agy3p, "gemini-3-flash") || switchAppliesToModel(agyGemini, "claude-sonnet-4-6") || !switchAppliesToModel(agyGemini, "gemini-3-flash") {
		t.Fatal("Antigravity 的模型分桶只管對應家族")
	}
}

func TestSwitchHomeRecovered(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ok := &usageSnapshot{FetchedAt: now.UnixMilli(), Windows: []usageWindow{{Key: usageSessionKey, Percent: 5}}}
	known := &quotaHome{AccountID: "a", ResetsAt: now.Add(-2 * time.Minute).UnixMilli(), ExhaustedAt: now.Add(-3 * time.Hour).UnixMilli()}
	if !switchHomeRecovered(known, "ready", nil, time.Time{}, now) {
		t.Fatal("重置時間過了（含寬限）應該恢復")
	}
	if switchHomeRecovered(known, "ready", nil, time.Time{}, now.Add(-90*time.Second)) {
		t.Fatal("重置之後的寬限內不換回去")
	}
	if switchHomeRecovered(known, "notLoggedIn", ok, time.Time{}, now) || switchHomeRecovered(known, "ready", ok, now.Add(time.Minute), now) {
		t.Fatal("未登入、記憶體還標著用完都不換回去")
	}
	// 不知道何時重置：要等 30 分鐘，而且要有用完之後查的用量
	unknown := &quotaHome{AccountID: "a", ExhaustedAt: now.Add(-time.Hour).UnixMilli()}
	if switchHomeRecovered(unknown, "ready", nil, time.Time{}, now) {
		t.Fatal("沒有用量就不換")
	}
	stale := &usageSnapshot{FetchedAt: now.Add(-2 * time.Hour).UnixMilli(), Windows: ok.Windows}
	if switchHomeRecovered(unknown, "ready", stale, time.Time{}, now) {
		t.Fatal("用完之前查的用量不算證據")
	}
	if !switchHomeRecovered(unknown, "ready", ok, time.Time{}, now) {
		t.Fatal("用完之後查到有額度，應該換回去")
	}
	if switchHomeRecovered(&quotaHome{AccountID: "a", ExhaustedAt: now.Add(-10 * time.Minute).UnixMilli()}, "ready", ok, time.Time{}, now) {
		t.Fatal("不知道何時重置時，用完之後 30 分鐘內不換回去")
	}
	full := &usageSnapshot{FetchedAt: now.UnixMilli(), Windows: []usageWindow{{Key: usageSessionKey, Percent: 100}}}
	if switchHomeRecovered(unknown, "ready", full, time.Time{}, now) {
		t.Fatal("用量顯示還是滿的不換")
	}
}

func TestSwitchExhaustedResetsAt(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ws := []usageWindow{
		{Key: usageSessionKey, Percent: 100, ResetsAt: now.Add(time.Hour).UnixMilli()},
		{Key: usageWeeklyKey, Percent: 100, Locked: true, ResetsAt: now.Add(48 * time.Hour).UnixMilli()},
		{Key: usageWeeklyKey + ":Opus", Percent: 30, ResetsAt: now.Add(72 * time.Hour).UnixMilli()},
	}
	got := switchExhaustedResetsAt(ws, "sonnet", now)
	if got == nil || !got.Equal(time.UnixMilli(ws[1].ResetsAt)) {
		t.Fatalf("用完的帳戶要等最晚的那個：%v", got)
	}
	if switchExhaustedResetsAt(nil, "", now) != nil {
		t.Fatal("沒有資料回 nil")
	}
}

func TestClaudeUsageLimitMessageShapes(t *testing.T) {
	info := map[string]any{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": float64(1_800_000_000)}
	msg := map[string]any{"type": "assistant", "error": "rate_limit", "api_error": "usage_limit_reached", "api_error_params": map[string]any{"rate_limit_info": info}}
	if !claudeIsUsageLimitMessage(msg, false) {
		t.Fatal("usage_limit_reached 要算額度用完")
	}
	if r := claudeUsageLimitResetsAt(msg); r == nil || r.Unix() != 1_800_000_000 {
		t.Fatalf("重置時間：%v", r)
	}
	// 逐字稿的駝峰
	camel := map[string]any{"error": "rate_limit", "apiError": "usage_limit_reached", "apiErrorParams": map[string]any{"rate_limit_info": info}}
	if !claudeIsUsageLimitMessage(camel, false) || claudeUsageLimitResetsAt(camel) == nil {
		t.Fatal("逐字稿的駝峰也要認")
	}
	// 別的 api_error（要額外用量等）、暫時性的 429 不算
	if claudeIsUsageLimitMessage(map[string]any{"error": "rate_limit", "api_error": "model_requires_usage_credits"}, true) {
		t.Fatal("別的原因不算")
	}
	if claudeIsUsageLimitMessage(map[string]any{"error": "rate_limit", "apiErrorIsTransient": true}, true) {
		t.Fatal("暫時性的 429 不算")
	}
	if claudeIsUsageLimitMessage(map[string]any{"error": "rate_limit"}, false) {
		t.Fatal("沒有任何額度被拒的證據不算")
	}
	if !claudeIsUsageLimitMessage(map[string]any{"error": "rate_limit"}, true) {
		t.Fatal("這一輪收到額度被拒的 rate_limit_event 算")
	}
	if claudeIsUsageLimitMessage(map[string]any{"error": "server_error", "api_error": "usage_limit_reached"}, true) {
		t.Fatal("頂層 error 不是 rate_limit 不算")
	}
	if !claudeIsUsageLimitResult(map[string]any{"is_error": true, "api_error": "usage_limit_reached"}) || claudeIsUsageLimitResult(map[string]any{"is_error": false, "api_error": "usage_limit_reached"}) {
		t.Fatal("失敗的 result 帶 usage_limit_reached 才算")
	}
}

func TestClaudeLoginLostShapes(t *testing.T) {
	synthetic := func(text string) map[string]any {
		return map[string]any{"type": "assistant", "error": "authentication_failed", "isApiErrorMessage": true,
			"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}}
	}
	if tl, ok := claudeLoginLostOf(synthetic("Failed to authenticate: this login reached its time limit and cannot be renewed. Run `claude auth login`")); !ok || !tl {
		t.Fatal("到了使用期限")
	}
	for _, text := range []string{"Login expired · Please run /login", "OAuth token revoked · Please run /login", "Not logged in · Please run /login", "Authentication required · Sign in again to continue"} {
		if tl, ok := claudeLoginLostOf(synthetic(text)); !ok || tl {
			t.Fatalf("過期、被撤銷或已登出：%s", text)
		}
	}
	// 不算的：Cloudflare 擋下的 403、暫時的網路錯誤、「Could not refresh your login」
	for _, text := range []string{"Failed to authenticate. API Error: 403 Attention Required! | Cloudflare", "Authentication error · This may be a temporary network issue", "Could not refresh your login…"} {
		if _, ok := claudeLoginLostOf(synthetic(text)); ok {
			t.Fatalf("不該算登入失效：%s", text)
		}
	}
	res := map[string]any{"type": "result", "is_error": true, "result": "Not logged in · Please run /login"}
	if _, ok := claudeLoginLostOf(res); !ok {
		t.Fatal("失敗的 result 帶同一段文字")
	}
	res["is_error"] = false
	if _, ok := claudeLoginLostOf(res); ok {
		t.Fatal("沒失敗的 result 不算")
	}
	// 代理在一般回覆裡提到這幾個字不算（沒有 authentication_failed 與 API 錯誤標記）
	plain := map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Not logged in"}}}}
	if _, ok := claudeLoginLostOf(plain); ok {
		t.Fatal("一般回覆不算")
	}
}

func TestAgyQuotaPattern(t *testing.T) {
	for _, s := range []string{"credits balance is too low to continue", "individual quota reached", "You have exhausted your daily quota", "quota has been exhausted", "weekly limit reached", "prepaid balance is insufficient"} {
		if !agyQuotaExhausted(s) {
			t.Fatalf("應該算額度用完：%s", s)
		}
	}
	for _, s := range []string{"", "429 Too Many Requests: rate limit", "UNAVAILABLE (code 503)"} {
		if agyQuotaExhausted(s) {
			t.Fatalf("不該算：%s", s)
		}
	}
}

func TestSwitchNoticeAndContinuationText(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.Local)
	reset := now.Add(3 * time.Hour)
	n := switchNoticeText("甲", &reset, "乙", now.Add(2*time.Hour+5*time.Minute).UnixMilli(), now, "甲", false, false, false)
	for _, want := range []string{"「甲」的額度已用完（12/10 13:00 重置）", "已自動改用「乙」（2 小時 5 分後重置）繼續這個對話", "「甲」的額度恢復後會自動換回去。"} {
		if !strings.Contains(n, want) {
			t.Fatalf("提示少了 %q：%s", want, n)
		}
	}
	ll := switchNoticeText("甲", nil, "乙", 0, now, "甲", true, true, true)
	if !strings.Contains(ll, "登入已到期") || !strings.Contains(ll, "「甲」重新登入後會自動換回去。") {
		t.Fatalf("登入失效的提示：%s", ll)
	}
	c := switchContinuation("Claude", []string{"Bash：ls", "Edit：a.go（未完成）"}, true, "Claude", false)
	for _, want := range []string{"原本的帳戶訂閱額度用完", "另一個 Claude Code 帳戶", "上面是先前對話的節錄", "〈Bash：ls〉、〈Edit：a.go（未完成）〉", "已完成的步驟不要重做", "背景工作已隨舊的程序停止", "使用者沒有另外傳送新訊息"} {
		if !strings.Contains(c, want) {
			t.Fatalf("接續訊息少了 %q：%s", want, c)
		}
	}
	cross := switchContinuation("Codex", nil, false, "Claude", true)
	if !strings.Contains(cross, "原本的 Claude Code 帳戶登入失效") || !strings.Contains(cross, "自動改用 Codex 帳戶") || strings.Contains(cross, "已經做過的步驟") {
		t.Fatalf("跨代理、登入失效的接續訊息：%s", cross)
	}
}

func TestSwitchHistoryRecap(t *testing.T) {
	items := []*Item{{Kind: "User", Text: "舊的"}, {Kind: "Notice", NoticeKind: "clear"}, {Kind: "User", Text: "要做 X"}, {Kind: "Tool"}, {Kind: "Assistant", Text: "做到一半"}}
	r := switchHistoryRecap(items)
	if !strings.HasPrefix(r, switchRecapIntro) || !strings.Contains(r, "【使用者】要做 X\n\n【代理】做到一半") || strings.Contains(r, "舊的") || !strings.HasSuffix(r, "（節錄結束）\n\n") {
		t.Fatalf("前文節錄：%q", r)
	}
	if switchHistoryRecap(nil) != "" || switchHistoryRecap([]*Item{{Kind: "Tool"}}) != "" {
		t.Fatal("沒有可用內容回空字串")
	}
}
