package syncproto

import (
	"encoding/json"
	"errors"
	"regexp"
)

const FeatureIvy = "ivy1"
const IvyMaxResponse = 768 * 1024

var ivyJobID = regexp.MustCompile(`^[a-f0-9]{8}$`)

func init() {
	RegisterFeature(FeatureIvy)
	base := func(extra map[string]field) CommandSpec {
		f := map[string]field{"cmd": reqField(fString), "deviceId": reqField(fDeviceID), "requestId": optField(fRequestID)}
		for k, v := range extra {
			f[k] = v
		}
		return CommandSpec{Route: RouteDevice, fields: f}
	}
	job := custom(false, func(v any) error {
		s, ok := v.(string)
		if !ok || s != "" && !ivyJobID.MatchString(s) {
			return errors.New("工作編號格式錯誤")
		}
		return nil
	})
	days := custom(false, func(v any) error {
		n, ok := v.(float64)
		if !ok || n < 1 || n > 30 || n != float64(int(n)) {
			return errors.New("天數超出範圍")
		}
		return nil
	})
	body := custom(false, func(v any) error {
		if _, ok := v.(map[string]any); !ok {
			return errors.New("動作內容須為物件")
		}
		b, e := json.Marshal(v)
		if e != nil || len(b) > 64*1024 {
			return errors.New("動作內容過大")
		}
		return nil
	})
	RegisterCommand("ivyRead", base(map[string]field{"resource": {kind: fEnum, required: true, enum: []string{"data", "activity", "guild", "job", "diff"}}, "jobId": job, "days": days}))
	RegisterCommand("ivyAction", base(map[string]field{"action": {kind: fEnum, required: true, enum: []string{"new", "start", "deny", "push", "drop", "more", "continue", "reland", "approve", "denyWrite", "fixerRetry", "fixerResolve", "fixerPush"}}, "jobId": job, "body": body}))
	RegisterOutputs("ivyRead", "ivyData")
	RegisterOutputs("ivyAction", "ivyResult")
	registerTier("ivyRead", func(map[string]any, TierFacts, bool) Tier { return tier0 })
	registerTier("ivyAction", func(map[string]any, TierFacts, bool) Tier { return tier2 })
}

// CheckIvyTarget 補上欄位之間的限制，未知 URL、方法或路徑不在協定裡。
func CheckIvyTarget(cmd map[string]any) bool {
	if CheckShape(cmd) != nil {
		return false
	}
	name, _ := cmd["cmd"].(string)
	job, _ := cmd["jobId"].(string)
	if name == "ivyRead" {
		r, _ := cmd["resource"].(string)
		return (r != "job" && r != "diff" && job == "") || (r == "job" || r == "diff") && ivyJobID.MatchString(job)
	}
	if name == "ivyAction" {
		a, _ := cmd["action"].(string)
		return a == "new" && job == "" || a != "new" && ivyJobID.MatchString(job)
	}
	return false
}
