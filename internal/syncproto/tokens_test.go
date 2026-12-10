package syncproto

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTokenRulesAndPlan(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	id := LogicalAccountID("d_test", "a")
	r := TokenRow{id, TokenDay(now), 10, 2, 3}
	if CheckTokenRows([]TokenRow{r}) != nil {
		t.Fatal("合格格被拒")
	}
	for _, rows := range [][]TokenRow{nil, {r, r}, {{id, "2026-02-30", 1, 0, 0}}, {{id, r.Day, -1, 0, 0}}, {{id, r.Day, MaxTokenCount + 1, 0, 0}}, {{"bad", r.Day, 0, 0, 0}}} {
		if CheckTokenRows(rows) == nil {
			t.Fatalf("應拒絕：%v", rows)
		}
	}
	many := make([]TokenRow, MaxTokenRows)
	for i := range many {
		many[i] = TokenRow{LogicalAccountID("d_test", fmt.Sprint(i)), r.Day, 1, 0, 0}
	}
	if CheckTokenRows(many) != nil {
		t.Fatal("3000 格應接受")
	}
	many = append(many, TokenRow{LogicalAccountID("d_test", "extra"), r.Day, 1, 0, 0})
	if CheckTokenRows(many) == nil {
		t.Fatal("3001 格應拒絕")
	}
	if p := PlanTokens(nil, []TokenRow{r}); p == nil || !p.Full {
		t.Fatal("首次要整份")
	}
	if PlanTokens([]TokenRow{r}, []TokenRow{r}) != nil {
		t.Fatal("沒變不送")
	}
	more := r
	more.Input++
	if p := PlanTokens([]TokenRow{r}, []TokenRow{more}); p == nil || p.Full || len(p.Rows) != 1 {
		t.Fatal("增加只送差異")
	}
	if p := PlanTokens([]TokenRow{more}, []TokenRow{r}); p == nil || !p.Full {
		t.Fatal("減少要整份")
	}
	if p := PlanTokens([]TokenRow{r}, []TokenRow{}); p == nil || !p.Full {
		t.Fatal("刪格要整份")
	}
	rows := []DeviceTokenRow{{"self", r}, {"other", r}, {"other2", r}}
	out := AggregateTokens(rows, "self")
	if len(out) != 1 || out[0].Input != 20 {
		t.Fatalf("自己要排除，其他要相加：%v", out)
	}
	future := r
	future.Day = TokenDay(now.AddDate(0, 0, 1))
	if got := SumTokens([]TokenRow{r, future}, id, now, 30); got.Input != 10 {
		t.Fatal("未來不算")
	}
	if TokensView([]TokenRow{r}, now)["scope"] != "all" {
		t.Fatal("瀏覽器的範圍要 all")
	}
}
func TestScheduleRedactAndSnapshot(t *testing.T) {
	secrets := []string{"--api-key=secret-value", "--password 'two words'", "TOKEN=token-value", "https://user:secret-pass@example.com/", "sk-abcdefghijklmnopqrstuvwx", "ABCD1234ABCD1234ABCD1234ABCD1234ABCD"}
	for _, s := range secrets {
		got := RedactSchedule(s)
		if got == s || !strings.Contains(got, SecretMask) {
			t.Fatalf("沒有遮：%q -> %q", s, got)
		}
	}
	path := "/usr/local/ABCD1234ABCD1234ABCD1234ABCD1234ABCD"
	if RedactSchedule(path) != path {
		t.Fatal("路徑不要當金鑰")
	}
	local := map[string]any{"entries": []any{map[string]any{"origin": "other", "xml": "private"}, map[string]any{"origin": "agent", "action": "run --password secret-value", "xml": "private", "runs": []any{}}}, "timed": []any{map[string]any{"text": strings.Repeat("字", 310), "accountId": "private"}}, "devices": []any{"private"}}
	snapshot := ScheduleSnapshot(local)
	if snapshot["devices"] != nil {
		t.Fatal("不可把其他電腦再上傳")
	}
	es := snapshot["entries"].([]any)
	if len(es) != 1 || es[0].(map[string]any)["xml"] != nil || strings.Contains(es[0].(map[string]any)["action"].(string), "secret-value") {
		t.Fatalf("摘要不合格：%v", snapshot)
	}
	tm := snapshot["timed"].([]any)[0].(map[string]any)
	if tm["textPartial"] != true || len([]rune(tm["text"].(string))) != 301 || tm["accountId"] != nil {
		t.Fatalf("文字摘要不合格：%v", tm)
	}
	if CheckScheduleSnapshot(snapshot) != nil {
		t.Fatal("合法摘要被拒")
	}
	snapshot["entries"] = make([]any, MaxScheduleEntries+1)
	if CheckScheduleSnapshot(snapshot) == nil {
		t.Fatal("太多列未拒")
	}
}
func TestScheduleCommandCatalog(t *testing.T) {
	dev := "d_00000000000000000000000000"
	for name, cmd := range map[string]map[string]any{
		"scheduleAction": {"cmd": "scheduleAction", "deviceId": dev, "path": "job", "action": "run"},
		"scheduleAgent":  {"cmd": "scheduleAgent", "deviceId": dev, "path": "job", "task": "custom", "note": nil, "accountId": nil},
		"timedSave":      {"cmd": "timedSave", "deviceId": dev, "id": nil, "conversation": strings.Repeat("a", 32), "whenKind": "daily", "whenValue": "09:00", "text": strings.Repeat("字", 20000), "label": nil},
		"timedAction":    {"cmd": "timedAction", "deviceId": dev, "id": "tm_1", "action": "pause"},
	} {
		if e := CheckShape(cmd); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		want := 2
		if name == "scheduleAgent" {
			want = 1
		}
		if tier := EvaluateTier(cmd, TierFacts{}, false); tier.Level != want || tier.FullAccess {
			t.Fatalf("%s 層級不合：%+v", name, tier)
		}
		if name == "timedSave" {
			cmd["text"] = strings.Repeat("字", 20001)
			if CheckShape(cmd) == nil {
				t.Fatal("太長文字未拒")
			}
		}
	}
}

func TestScheduleSnapshotLimitsAndOthers(t *testing.T) {
	valid := map[string]any{"entries": []any{}, "timed": []any{}}
	if CheckScheduleSnapshot(valid) != nil {
		t.Fatal("空摘要應接受")
	}
	for _, bad := range []map[string]any{nil, {"entries": []any{nil}, "timed": []any{}}, {"entries": []any{}, "timed": make([]any, 201)}, {"entries": []any{}, "timed": []any{}, "error": strings.Repeat("x", MaxScheduleSnapshotChars)}} {
		if CheckScheduleSnapshot(bad) == nil {
			t.Fatal("不合格摘要未拒絕")
		}
	}
	all := make([]DeviceSchedules, 66)
	for i := range all {
		all[i] = DeviceSchedules{DeviceID: fmt.Sprintf("d_%026d", i), Snapshot: valid}
	}
	others := OtherSchedules(all, all[0].DeviceID)
	if len(others) != 64 {
		t.Fatalf("其他台最多64：%d", len(others))
	}
	for _, d := range others {
		if d.DeviceID == all[0].DeviceID {
			t.Fatal("排程摘要包含自己")
		}
	}
	if CheckSchedulesUpdate(SchedulesUpdate{Devices: all}) == nil {
		t.Fatal("超過64台未拒絕")
	}
	if CheckSchedulesUpdate(SchedulesUpdate{Devices: others}) != nil {
		t.Fatal("64台被拒")
	}
}

func TestScheduleRedactsBeforeTruncation(t *testing.T) {
	for _, key := range []string{"sk-ant-abcdefghijklmnopqrstuvwx", "ghp_abcdefghijklmnopqrstuvwxyz123456"} {
		text := strings.Repeat("字", 290) + key
		snapshot := ScheduleSnapshot(map[string]any{"entries": []any{}, "timed": []any{map[string]any{"text": text}}})
		entry := snapshot["timed"].([]any)[0].(map[string]any)
		got := entry["text"].(string)
		if strings.Contains(got, "sk-ant-") || strings.Contains(got, "ghp_") || !strings.Contains(got, SecretMask) || entry["textPartial"] != true {
			t.Fatalf("300字界線洩漏金鑰前綴：%q", got)
		}
	}
}
