package syncproto

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	FeatureSchedules         = "sched1"
	FeatureTimed             = "timed1"
	MSchedulesPublish        = "SchedulesPublish"
	MSchedulesUpdate         = "SchedulesUpdate"
	MaxScheduleSnapshotChars = 256 * 1024
	MaxScheduleEntries       = 300
	MaxScheduleTimed         = 200
	MaxScheduleDevices       = 64
	SchedulePublishInterval  = 2 * time.Second
	SecretMask               = "••••"
)

type SchedulesPublish struct {
	Snapshot map[string]any `json:"snapshot"`
}
type DeviceSchedules struct {
	DeviceID  string         `json:"deviceId"`
	UpdatedAt int64          `json:"updatedAt"`
	Snapshot  map[string]any `json:"snapshot"`
}
type SchedulesUpdate struct {
	Devices []DeviceSchedules `json:"devices"`
}

var urlSecret = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://[^:/@\s]+:)[^@/\s]+@`)
var namedSecret = regexp.MustCompile(`(?i)((?:--?|/)[\w-]*?(?:token|password|passwd|pwd|secret|api[-_]?key|apikey|access[-_]?key|auth|bearer|credential|cookie|session)[\w-]*)(=|:|\s+)("[^"]*"|'[^']*'|[^\s"']+)`)
var assignedSecret = regexp.MustCompile(`(?i)(\b[\w-]*(?:token|password|passwd|pwd|secret|api[-_]?key|apikey|access[-_]?key|credential)[\w-]*)(\s*=\s*)("[^"]*"|'[^']*'|[^\s"';&]+)`)
var knownSecret = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|sk-ant-[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})`)
var randomSecret = regexp.MustCompile(`[A-Za-z0-9_+=-]{32,}`)

// RedactSchedule 在資料離開本機前遮蔽秘密；RE2 沒有前後查找，長字串的邊界另外檢查。
func RedactSchedule(s string) string {
	s = urlSecret.ReplaceAllString(s, "${1}"+SecretMask+"@")
	s = namedSecret.ReplaceAllString(s, "${1}${2}"+SecretMask)
	s = assignedSecret.ReplaceAllString(s, "${1}${2}"+SecretMask)
	s = knownSecret.ReplaceAllString(s, SecretMask)
	ranges := randomSecret.FindAllStringIndex(s, -1)
	var b strings.Builder
	last := 0
	boundary := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(`_\/.:-`, r)
	}
	for _, p := range ranges {
		if p[0] > 0 {
			r, _ := utf8.DecodeLastRuneInString(s[:p[0]])
			if boundary(r) {
				continue
			}
		}
		if p[1] < len(s) {
			r, _ := utf8.DecodeRuneInString(s[p[1]:])
			if boundary(r) {
				continue
			}
		}
		letter, digit := false, false
		for _, r := range s[p[0]:p[1]] {
			letter = letter || unicode.IsLetter(r)
			digit = digit || unicode.IsDigit(r)
		}
		if letter && digit {
			b.WriteString(s[last:p[0]])
			b.WriteString(SecretMask)
			last = p[1]
		}
	}
	b.WriteString(s[last:])
	return b.String()
}
func objectPick(m map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}
func objectList(v any) []any { a, _ := v.([]any); return a }
func firstList(v any, n int) []any {
	a := objectList(v)
	if a == nil {
		return []any{}
	}
	if len(a) > n {
		a = a[:n]
	}
	return a
}

// ScheduleSnapshot 只留管理列與短摘要；絕不帶 XML、帳戶、完整文字或其他電腦的內容。
func ScheduleSnapshot(local map[string]any) map[string]any {
	// JSON 往返複製，送出之後不會被本機排程更新改動。
	raw, _ := json.Marshal(local)
	var copy map[string]any
	_ = json.Unmarshal(raw, &copy)
	entries, timed := []any{}, []any{}
	other := 0
	for _, v := range objectList(copy["entries"]) {
		e, ok := v.(map[string]any)
		if !ok {
			continue
		}
		origin, _ := e["origin"].(string)
		if origin != "agent" && origin != "adopted" && origin != "suspected" {
			other++
			continue
		}
		if len(entries) >= MaxScheduleEntries {
			break
		}
		o := objectPick(e, strings.Fields("path name folder state enabled origin managed trigger workFolder runAs conditions lastRun last nextRun missed streak autoDiagnose diagnoseBlock")...)
		action, _ := e["action"].(string)
		o["action"] = RedactSchedule(action)
		o["runs"] = firstList(e["runs"], 14)
		o["upcoming"] = firstList(e["upcoming"], 48)
		for k, keys := range map[string]string{"provenance": "source verb at conversationId title provider", "management": "conversationId title provider running", "lastDiagnosis": "at conversationId"} {
			if m, ok := e[k].(map[string]any); ok {
				o[k] = objectPick(m, strings.Fields(keys)...)
			}
		}
		entries = append(entries, o)
	}
	for _, v := range firstList(copy["timed"], MaxScheduleTimed) {
		t, ok := v.(map[string]any)
		if !ok {
			continue
		}
		o := objectPick(t, strings.Fields("id label when cron at folder enabled done newConversation conversationId conversationTitle conversationExists provider nextAt createdAt")...)
		text, _ := t["text"].(string)
		// 先遮蔽完整原文，避免金鑰橫跨截斷界線時只露出前綴。
		short := RedactSchedule(text)
		if r := []rune(short); len(r) > 300 {
			short = string(r[:300]) + "…"
		}
		o["text"], o["textPartial"] = short, short != text
		o["upcoming"] = firstList(t["upcoming"], 48)
		if m, ok := t["createdBy"].(map[string]any); ok {
			o["createdBy"] = objectPick(m, "conversationId", "title", "provider")
		}
		if m, ok := t["last"].(map[string]any); ok {
			o["last"] = m
		}
		runs := []any{}
		for _, v := range firstList(t["runs"], 14) {
			if m, ok := v.(map[string]any); ok {
				runs = append(runs, objectPick(m, "at", "level", "text", "late"))
			}
		}
		o["runs"] = runs
		timed = append(timed, o)
	}
	out := objectPick(copy, "machine", "scannedAt", "error", "failing")
	out["entries"], out["timed"], out["otherCount"] = entries, timed, other
	return out
}
func CheckScheduleSnapshot(m map[string]any) error {
	if m == nil {
		return fmt.Errorf("沒有摘要")
	}
	raw, e := json.Marshal(m)
	if e != nil || utf8.RuneCount(raw) > MaxScheduleSnapshotChars {
		return fmt.Errorf("摘要太大")
	}
	for k, n := range map[string]int{"entries": MaxScheduleEntries, "timed": MaxScheduleTimed} {
		a, ok := m[k].([]any)
		if !ok || len(a) > n {
			return fmt.Errorf("%s 不合格", k)
		}
		for _, v := range a {
			if m, ok := v.(map[string]any); !ok || m == nil {
				return fmt.Errorf("%s 不是物件", k)
			}
		}
	}
	return nil
}
func CheckSchedulesUpdate(u SchedulesUpdate) error {
	if u.Devices == nil || len(u.Devices) > MaxScheduleDevices {
		return fmt.Errorf("devices 不合格")
	}
	seen := map[string]bool{}
	for _, d := range u.Devices {
		if !IsDeviceID(d.DeviceID) || seen[d.DeviceID] {
			return fmt.Errorf("裝置不合格")
		}
		seen[d.DeviceID] = true
		if e := CheckScheduleSnapshot(d.Snapshot); e != nil {
			return e
		}
	}
	return nil
}
func OtherSchedules(all []DeviceSchedules, self string) []DeviceSchedules {
	out := []DeviceSchedules{}
	for _, d := range all {
		if d.DeviceID != self {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	if len(out) > MaxScheduleDevices {
		out = out[:MaxScheduleDevices]
	}
	return out
}
func SchedulesBrowserView(all []DeviceSchedules) map[string]any {
	return map[string]any{"machine": nil, "loaded": true, "scanning": false, "scannedAt": nil, "error": nil, "entries": []any{}, "timed": []any{}, "failing": 0, "autoDiagnose": nil, "accountId": nil, "devices": all}
}
