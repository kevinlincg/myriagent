package syncproto

import (
	"fmt"
	"sort"
	"time"
)

// tok1 上傳這台的計數，tok2 下傳其他電腦的合計；只供顯示，不影響額度判斷。
const (
	FeatureTokens              = "tok1"
	FeatureTokensOthers        = "tok2"
	MTokensPublish             = "TokensPublish"
	MTokensUpdate              = "TokensUpdate"
	TokenRetentionDays         = 30
	MaxTokenRows               = 3000
	MaxTokenCount        int64 = 1_000_000_000_000_000
	TokenPublishInterval       = 5 * time.Second
	TokenRecheckInterval       = 60 * time.Second
	TallyFanoutInterval        = 2 * time.Second
	TallyFirstSendDelay        = 5 * time.Second
)

type TokenRow struct {
	LogicalAccountID string `json:"logicalAccountId"`
	Day              string `json:"day"`
	Input            int64  `json:"input"`
	Cached           int64  `json:"cached"`
	Output           int64  `json:"output"`
}
type TokensPublish struct {
	Full bool       `json:"full"`
	Rows []TokenRow `json:"rows"`
}
type TokensUpdate struct {
	Rows []TokenRow `json:"rows"`
}
type DeviceTokenRow struct {
	DeviceID string
	Row      TokenRow
}
type TokenCount struct {
	Input  int64 `json:"input"`
	Cached int64 `json:"cached"`
	Output int64 `json:"output"`
}

func (c TokenCount) Add(o TokenCount) TokenCount {
	return TokenCount{c.Input + o.Input, c.Cached + o.Cached, c.Output + o.Output}
}
func (r TokenRow) Count() TokenCount { return TokenCount{r.Input, r.Cached, r.Output} }
func TokenDay(t time.Time) string    { return t.Format("2006-01-02") }
func IsTokenDay(s string) bool {
	t, e := time.Parse("2006-01-02", s)
	return e == nil && TokenDay(t) == s
}
func CheckTokenRows(rows []TokenRow) error {
	if rows == nil || len(rows) > MaxTokenRows {
		return fmt.Errorf("沒有內容或格數太多")
	}
	seen := map[string]bool{}
	for _, r := range rows {
		k := r.LogicalAccountID + "/" + r.Day
		if !IsLogicalAccountID(r.LogicalAccountID) || !IsTokenDay(r.Day) || seen[k] {
			return fmt.Errorf("帳戶、日期或重複格不合格")
		}
		for _, n := range []int64{r.Input, r.Cached, r.Output} {
			if n < 0 || n > MaxTokenCount {
				return fmt.Errorf("計數不合格")
			}
		}
		seen[k] = true
	}
	return nil
}
func clampToken(n int64) int64 {
	if n < 0 {
		return 0
	}
	if n > MaxTokenCount {
		return MaxTokenCount
	}
	return n
}

// AggregateTokens 排除自己、同格加總，日期新到舊；呼叫者先濾撤銷、刪除與保留期。
func AggregateTokens(rows []DeviceTokenRow, self string) []TokenRow {
	sums := map[string]TokenRow{}
	for _, d := range rows {
		if d.DeviceID == self {
			continue
		}
		r := d.Row
		k := r.Day + "/" + r.LogicalAccountID
		s := sums[k]
		s.LogicalAccountID, s.Day = r.LogicalAccountID, r.Day
		s.Input = clampToken(s.Input + clampToken(r.Input))
		s.Cached = clampToken(s.Cached + clampToken(r.Cached))
		s.Output = clampToken(s.Output + clampToken(r.Output))
		sums[k] = s
	}
	out := []TokenRow{}
	for _, r := range sums {
		if r.Input != 0 || r.Cached != 0 || r.Output != 0 {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day > out[j].Day
		}
		return out[i].LogicalAccountID < out[j].LogicalAccountID
	})
	if len(out) > MaxTokenRows {
		out = out[:MaxTokenRows]
	}
	return out
}
func SumTokens(rows []TokenRow, logical string, today time.Time, days int) TokenCount {
	from, to := TokenDay(today.AddDate(0, 0, 1-days)), TokenDay(today)
	var sum TokenCount
	for _, r := range rows {
		if r.LogicalAccountID == logical && r.Day >= from && r.Day <= to {
			sum = sum.Add(r.Count())
		}
	}
	return sum
}

// PlanTokens 首次、刪格或計數變小送整份，否則只送有變的格；沒變回 nil。
func PlanTokens(sent, current []TokenRow) *TokensPublish {
	full := sent == nil
	before := map[string]TokenRow{}
	now := map[string]TokenRow{}
	for _, r := range sent {
		before[r.Day+"/"+r.LogicalAccountID] = r
	}
	for _, r := range current {
		now[r.Day+"/"+r.LogicalAccountID] = r
	}
	for k, r := range before {
		n, ok := now[k]
		if !ok || n.Input < r.Input || n.Cached < r.Cached || n.Output < r.Output {
			full = true
		}
	}
	if full {
		return &TokensPublish{true, current}
	}
	changed := []TokenRow{}
	for _, r := range current {
		if before[r.Day+"/"+r.LogicalAccountID] != r {
			changed = append(changed, r)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	return &TokensPublish{false, changed}
}
func TokensView(rows []TokenRow, today time.Time) map[string]any {
	ids := map[string]bool{}
	from, to := TokenDay(today.AddDate(0, 0, -29)), TokenDay(today)
	for _, r := range rows {
		if r.Day >= from && r.Day <= to {
			ids[r.LogicalAccountID] = true
		}
	}
	accounts := map[string]any{}
	for id := range ids {
		accounts[id] = map[string]any{"today": SumTokens(rows, id, today, 1), "week": SumTokens(rows, id, today, 7), "month": SumTokens(rows, id, today, 30)}
	}
	return map[string]any{"day": TokenDay(today), "scope": "all", "accounts": accounts}
}
