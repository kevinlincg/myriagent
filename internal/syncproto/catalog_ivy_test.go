package syncproto

import (
	"strings"
	"testing"
)

func TestIvyCatalogBoundaries(t *testing.T) {
	dev := "d_0000000000000000000000TEST"
	read := map[string]any{"cmd": "ivyRead", "deviceId": dev, "resource": "data", "days": float64(1)}
	if !CheckIvyTarget(read) || EvaluateTier(read, TierFacts{}, false) != tier0 || !OutputAllowed("ivyRead", "ivyData") {
		t.Fatal("讀取型錄或層級不對")
	}
	for _, bad := range []any{float64(0), float64(31), float64(1.1), "1"} {
		read["days"] = bad
		if CheckIvyTarget(read) {
			t.Fatalf("不該接受天數%v", bad)
		}
	}
	read["days"] = float64(1)
	read["resource"] = "diff"
	if CheckIvyTarget(read) {
		t.Fatal("diff缺工作編號")
	}
	read["jobId"] = "deadbeef"
	if !CheckIvyTarget(read) {
		t.Fatal("有效diff被拒")
	}
	read["jobId"] = "../../etc"
	if CheckIvyTarget(read) {
		t.Fatal("路徑不能當工作編號")
	}
	read["jobId"] = "deadbeef"
	read["url"] = "http://evil/"
	if CheckShape(read) == nil {
		t.Fatal("不能接受任意網址")
	}
	action := map[string]any{"cmd": "ivyAction", "deviceId": dev, "action": "approve", "jobId": "deadbeef", "body": map[string]any{"commandDigest": strings.Repeat("a", 64)}}
	if !CheckIvyTarget(action) || EvaluateTier(action, TierFacts{}, false) != tier2 || !OutputAllowed("ivyAction", "ivyResult") {
		t.Fatal("操作型錄或層級不對")
	}
	action["body"] = []any{}
	if CheckShape(action) == nil {
		t.Fatal("body需為物件")
	}
	action["body"] = map[string]any{"text": strings.Repeat("a", 65537)}
	if CheckShape(action) == nil {
		t.Fatal("body過大")
	}
	delete(action, "body")
	action["action"] = "exec"
	if CheckShape(action) == nil {
		t.Fatal("任意操作不能執行")
	}
	if OutputAllowed("send", "ivyData") {
		t.Fatal("Ivy回應不能被一般指令偽造")
	}
}
